package obs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// spool keeps spans on disk until ClickHouse has them (docs/designs/fleet-telemetry.md#store-on-the-coordinators-disk). One
// process holds the file: the exclusive locking mode keeps SQLite's lock for as long as the connection is open. The
// program that opens it links the "sqlite" driver.
type spool struct{ db *sql.DB }

const (
	spoolMaxBytes   = 10_000_000_000      // at this size the oldest waiting rows go
	spoolKeyKeep    = 90 * 24 * time.Hour // the TTL of the span table: an older repeat expires there anyway
	spoolEvictStep  = 100                 // batches one eviction transaction removes
	spoolVacuumStep = 2000                // free pages one vacuum step returns to the disk
	spoolAsideKeep  = 100                 // set-aside rows kept for diagnosis
)

// batch: JSONEachRow lines in arrival order. part: a saved group, the lines [skip, skip+rows) of the batches up to seq
// until; the batches go when no part is left. host_key: the host batches already taken. aside: rows ClickHouse refused.
// tally: spans lost by cause (until: the last time), and under gap the evicted interval that has no gap span yet.
const spoolSchema = `
CREATE TABLE IF NOT EXISTS batch(seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, rows INTEGER NOT NULL, bytes INTEGER NOT NULL, body BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS batch_waiting ON batch(at, rows, bytes);
CREATE TABLE IF NOT EXISTS part(id TEXT PRIMARY KEY, until INTEGER NOT NULL, skip INTEGER NOT NULL, rows INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS host_key(id TEXT NOT NULL UNIQUE, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aside(seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, error TEXT NOT NULL, body BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS tally(name TEXT PRIMARY KEY, n INTEGER NOT NULL, since INTEGER NOT NULL, until INTEGER NOT NULL);`

const (
	lostQueue = "queue" // the memory channel was full
	lostBound = "bound" // removed at a bound
	lostAside = "aside" // refused by ClickHouse as a row
	spoolGap  = "gap"
)

// unsaved: the batches no part covers.
const unsaved = `seq > (SELECT coalesce(max(until), 0) FROM part)`

func openSpool(path string) (*spool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=auto_vacuum(INCREMENTAL)&_pragma=locking_mode(EXCLUSIVE)"+
		"&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(spoolSchema); err != nil {
		db.Close()
		return nil, err
	}
	return &spool{db}, nil
}

func (s *spool) tx(f func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func addTally(tx *sql.Tx, name string, n, since, until int64) error {
	if n == 0 {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO tally(name, n, since, until) VALUES(?, ?, ?, ?)
	ON CONFLICT(name) DO UPDATE SET n = n + excluded.n, since = min(since, excluded.since), until = max(until, excluded.until)`, name, n, since, until)
	return err
}

// add stores one batch; a key already taken stores nothing. queueLost are the channel's drops since the last add.
func (s *spool) add(key string, rows int64, body []byte, queueLost, queueLostAt int64) (seq int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		now := time.Now().UnixMilli()
		if key != "" {
			r, err := tx.Exec(`INSERT OR IGNORE INTO host_key(id, at) VALUES(?, ?)`, key, now)
			if err != nil {
				return err
			}
			if n, err := r.RowsAffected(); err != nil || n == 0 {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM host_key WHERE rowid IN (SELECT rowid FROM host_key ORDER BY rowid LIMIT 10) AND at < ?`,
				now-spoolKeyKeep.Milliseconds()); err != nil {
				return err
			}
		}
		if err := addTally(tx, lostQueue, queueLost, queueLostAt, queueLostAt); err != nil {
			return err
		}
		r, err := tx.Exec(`INSERT INTO batch(at, rows, bytes, body) VALUES(?, ?, ?, ?)`, now, rows, len(body), body)
		if err == nil {
			seq, err = r.LastInsertId()
		}
		return err
	})
	return seq, err
}

// part is a group of rows with the id it is inserted under, saved before its first send.
type part struct {
	id                string
	until, skip, rows int64
	body              []byte
}

// next is the saved part to send again, else a new one of the oldest waiting batches, up to limit rows; nil: none waits.
func (s *spool) next(limit int64) (*part, error) {
	p := &part{}
	saved := func() error {
		// The parts of a split group share its id as prefix, so the id order is the row order.
		return s.db.QueryRow(`SELECT id, until, skip, rows FROM part ORDER BY id LIMIT 1`).Scan(&p.id, &p.until, &p.skip, &p.rows)
	}
	err := saved()
	if errors.Is(err, sql.ErrNoRows) {
		err = s.tx(func(tx *sql.Tx) error {
			rs, err := tx.Query(`SELECT seq, rows FROM batch ORDER BY seq`)
			if err != nil {
				return err
			}
			defer rs.Close()
			for rs.Next() {
				var seq, rows int64
				if err := rs.Scan(&seq, &rows); err != nil {
					return err
				}
				if p.rows > 0 && p.rows+rows > limit {
					break
				}
				p.until, p.rows = seq, p.rows+rows
			}
			if err := errors.Join(rs.Err(), rs.Close()); err != nil || p.rows == 0 {
				return err
			}
			p.id = id(16)
			_, err = tx.Exec(`INSERT INTO part(id, until, skip, rows) VALUES(?, ?, 0, ?)`, p.id, p.until, p.rows)
			return err
		})
	}
	if err != nil || p.rows == 0 {
		return nil, err
	}
	rs, err := s.db.Query(`SELECT body FROM batch WHERE seq <= ? ORDER BY seq`, p.until)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	var all []byte
	for rs.Next() {
		var b []byte
		if err := rs.Scan(&b); err != nil {
			return nil, err
		}
		all = append(all, b...)
	}
	skipLines := func(b []byte, n int64) []byte {
		for ; n > 0; n-- {
			b = b[bytes.IndexByte(b, '\n')+1:]
		}
		return b
	}
	p.body = skipLines(all, p.skip)
	p.body = p.body[:len(p.body)-len(skipLines(p.body, p.rows))]
	return p, rs.Err()
}

// finish removes a settled part, and its batches with the last one.
func finish(tx *sql.Tx, p *part) error {
	if _, err := tx.Exec(`DELETE FROM part WHERE id = ?`, p.id); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM batch WHERE seq <= ? AND NOT EXISTS (SELECT 1 FROM part)`, p.until)
	return err
}

// sent settles a stored part. An eviction before it becomes one telemetry.gap span in the same transaction.
func (s *spool) sent(p *part) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := finish(tx, p); err != nil {
			return err
		}
		var n, since, until int64
		err := tx.QueryRow(`DELETE FROM tally WHERE name = ? RETURNING n, since, until`, spoolGap).Scan(&n, &since, &until)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		items := uint64(n)
		js, _ := json.Marshal(&Span{TraceID: id(16), SpanID: id(8), Service: Service, HostID: HostID, Version: Version, Name: "telemetry.gap",
			Kind: KindCheck, Start: time.UnixMilli(since).UTC().Format(TimeFormat), DurationNs: uint64(until-since) * 1e6, Outcome: OK,
			Actor: "fleet", Items: &items})
		_, err = tx.Exec(`INSERT INTO batch(at, rows, bytes, body) VALUES(?, 1, ?, ?)`, time.Now().UnixMilli(), len(js)+1, append(js, '\n'))
		return err
	})
}

// refused settles a part ClickHouse refused for its data: two saved halves, or the one bad row set aside.
func (s *spool) refused(p *part, cause error) error {
	return s.tx(func(tx *sql.Tx) error {
		if p.rows > 1 {
			half := p.rows / 2
			_, err := tx.Exec(`INSERT INTO part(id, until, skip, rows) VALUES(?, ?, ?, ?), (?, ?, ?, ?)`,
				p.id+"0", p.until, p.skip, half, p.id+"1", p.until, p.skip+half, p.rows-half)
			if err != nil {
				return err
			}
			return finish(tx, p)
		}
		now := time.Now().UnixMilli()
		if _, err := tx.Exec(`INSERT INTO aside(at, error, body) VALUES(?, ?, ?)`, now, cause.Error(), p.body); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM aside WHERE seq <= (SELECT max(seq) FROM aside) - ?`, spoolAsideKeep); err != nil {
			return err
		}
		if err := addTally(tx, lostAside, 1, now, now); err != nil {
			return err
		}
		return finish(tx, p)
	})
}

// evict removes the oldest waiting batches in one small step and returns their space to the disk.
func (s *spool) evict() (lost int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		var last, since, until sql.NullInt64
		if err := tx.QueryRow(`SELECT max(seq), min(at), max(at), coalesce(sum(rows), 0) FROM (
			SELECT seq, at, rows FROM batch WHERE `+unsaved+` ORDER BY seq LIMIT ?)`, spoolEvictStep).Scan(&last, &since, &until, &lost); err != nil || lost == 0 {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM batch WHERE seq <= ? AND `+unsaved, last); err != nil {
			return err
		}
		if err := addTally(tx, spoolGap, lost, since.Int64, until.Int64); err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		return addTally(tx, lostBound, lost, now, now)
	})
	if err != nil || lost == 0 {
		return 0, err
	}
	return lost, s.release()
}

// release returns a limited number of free pages to the disk: hosts and the writer wait for the file meanwhile.
func (s *spool) release() error {
	if _, err := s.db.Exec("PRAGMA incremental_vacuum(" + strconv.Itoa(spoolVacuumStep) + ")"); err != nil {
		return err
	}
	_, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// size is the space the rows take, and the number of free pages the file still holds.
func (s *spool) size() (used, free int64, err error) {
	var pages, size int64
	err = s.db.QueryRow(`SELECT page_count, freelist_count, page_size FROM pragma_page_count, pragma_freelist_count, pragma_page_size`).Scan(&pages, &free, &size)
	return (pages - free) * size, free, err
}

// remove deletes the rows of executions from the batches and the set-aside rows. The caller sees to it that no part exists.
func (s *spool) remove(ctx context.Context, executions map[string]bool) error {
	keep := func(body []byte) (out []byte, rows int64) {
		for line := range bytes.Lines(body) {
			var x struct {
				E string `json:"execution_id"`
			}
			if bytes.Contains(line, []byte(`"execution_id":"`)) && json.Unmarshal(line, &x) == nil && executions[x.E] {
				continue
			}
			out, rows = append(out, line...), rows+1
		}
		return out, rows
	}
	for _, t := range []struct{ read, write, drop string }{
		{`SELECT seq, body FROM batch WHERE seq > ? ORDER BY seq LIMIT 1`,
			`UPDATE batch SET body = ?, bytes = ?, rows = ? WHERE seq = ?`, `DELETE FROM batch WHERE seq = ?`},
		{`SELECT seq, body FROM aside WHERE seq > ? ORDER BY seq LIMIT 1`, "", `DELETE FROM aside WHERE seq = ?`},
	} {
		// One batch at a time: the writer and the hosts use the file in between.
		for seq := int64(0); ; {
			if err := ctx.Err(); err != nil {
				return err
			}
			var body []byte
			if err := s.db.QueryRow(t.read, seq).Scan(&seq, &body); errors.Is(err, sql.ErrNoRows) {
				break
			} else if err != nil {
				return err
			}
			rest, rows := keep(body)
			var err error
			switch {
			case len(rest) == len(body):
				continue
			case rows == 0:
				_, err = s.db.Exec(t.drop, seq)
			default:
				_, err = s.db.Exec(t.write, rest, len(rest), rows, seq)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *spool) hasPart() (saved bool, err error) {
	err = s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM part)`).Scan(&saved)
	return saved, err
}

// Waiting is what the store holds for ClickHouse. Oldest is when its oldest batch reached the store or, if that is
// earlier, since when the store takes no writes; Blocked says why it takes none.
type Waiting struct {
	Rows, Bytes int64
	Oldest      time.Time
	Blocked     error
}

func (s *spool) waiting() (w Waiting, err error) {
	var at sql.NullInt64
	err = s.db.QueryRow(`SELECT coalesce(sum(rows), 0), coalesce(sum(bytes), 0), min(at) FROM batch`).Scan(&w.Rows, &w.Bytes, &at)
	if at.Valid {
		w.Oldest = time.UnixMilli(at.Int64)
	}
	return w, err
}

// lost reads the counts by cause, with the time of the last loss.
func (s *spool) lost() (n map[string]int64, last map[string]int64, err error) {
	n, last = map[string]int64{}, map[string]int64{}
	rs, err := s.db.Query(`SELECT name, n, until FROM tally`)
	if err != nil {
		return nil, nil, err
	}
	defer rs.Close()
	for rs.Next() {
		var name string
		var count, until int64
		if err := rs.Scan(&name, &count, &until); err != nil {
			return nil, nil, err
		}
		n[name], last[name] = count, until
	}
	return n, last, rs.Err()
}
