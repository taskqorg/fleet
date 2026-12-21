package main

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// memoReads runs fn on a request whose repeated identical reads of the statements in memoStatements are answered once.
// Only a read transaction qualifies: it holds one RepeatableRead snapshot, so a repeated statement with the same
// arguments cannot return a different result. Any other request runs fn unchanged. Eligibility over a question list
// loads the same task, delivery proof and settings once per question and per check; this reads each once.
func memoReads[T any](q *Request, fn func(*Request) (T, error)) (T, error) {
	if txWrites(q.tx) {
		return fn(q)
	}
	m := &memoTx{Tx: q.tx, hit: map[string]*memoResult{}, types: pgtype.NewMap()}
	if st, ok := txLockStates.Load(q.tx); ok {
		txLockStates.Store(m, st)
		defer txLockStates.Delete(m)
	}
	sub := *q
	sub.tx = m
	return fn(&sub)
}

// memoStatements: the pure reads eligibility repeats per question (measured in T-FLT-1190).
var memoStatements = []string{
	"-- name: TaskDeliveryProof ", "-- name: SystemSettingGet ", "-- name: TaskGet ", "-- name: TaskDeliveryForgeRefs ",
	"-- name: DefProjectAccess ", "-- name: DefRows ", "-- name: TaskQuestion ", "-- name: TaskAcceptanceExecution ",
	// The caller's identity reads each answer-authority check repeats per question (T-FLT-1199).
	"-- name: DefPerson ", "-- name: DefMembershipVersion ", "-- name: DefGrants ", "-- name: DefInitialMemberships ",
	"-- name: PersonGroupsForEmail ", "-- name: DefHeadTexts ",
	// The stall cards' pairs of identical checks (pending work, queued messages, the run and its problem).
	"-- name: TaskPendingWork ", "-- name: QueuedActiveMessages ", "-- name: ProblemIsOpen ", "-- name: ProblemGet ",
	"-- name: ExecutionByID ", "-- name: ExecutionActiveOfSession ",
}

type memoResult struct {
	fields []pgconn.FieldDescription
	rows   [][][]byte
}

type memoTx struct {
	pgx.Tx
	mu  sync.Mutex
	hit map[string]*memoResult
	// scope counts the scope changes this read made: a statement answered under another scope is another read.
	scope int
	// A pgtype.Map initializes lazily and is not safe to share, so each request owns one.
	types *pgtype.Map
}

func (t *memoTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "-- name: TxSetScope ") {
		t.mu.Lock()
		t.scope++
		t.mu.Unlock()
	}
	return t.Tx.Exec(ctx, sql, args...)
}

func (t *memoTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	key := ""
	for _, p := range memoStatements {
		if strings.HasPrefix(sql, p) {
			if b, err := json.Marshal(args); err == nil {
				t.mu.Lock()
				key = strconv.Itoa(t.scope) + sql + string(b)
				t.mu.Unlock()
			}
			break
		}
	}
	if key == "" {
		return t.Tx.Query(ctx, sql, args...)
	}
	t.mu.Lock()
	r := t.hit[key]
	t.mu.Unlock()
	if r == nil {
		rows, err := t.Tx.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		r = &memoResult{fields: slicesCloneFields(rows.FieldDescriptions())}
		for rows.Next() {
			row := make([][]byte, 0, len(r.fields))
			for _, v := range rows.RawValues() {
				if v == nil { // NULL stays nil; an empty value stays empty
					row = append(row, nil)
				} else {
					row = append(row, append([]byte{}, v...))
				}
			}
			r.rows = append(r.rows, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return &memoRows{res: &memoResult{}, err: err, pos: -1, types: t.types}, nil
		}
		t.mu.Lock()
		t.hit[key] = r
		t.mu.Unlock()
	}
	return &memoRows{res: r, pos: -1, types: t.types}, nil
}

func (t *memoTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	rows, err := t.Query(ctx, sql, args...)
	return &memoRow{rows: rows, err: err}
}

func slicesCloneFields(f []pgconn.FieldDescription) []pgconn.FieldDescription {
	return append([]pgconn.FieldDescription(nil), f...)
}

type memoRow struct {
	rows pgx.Rows
	err  error
}

// Scan reads the first row, as pgx.Row does; no row is pgx.ErrNoRows.
func (r *memoRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.rows.Close()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return pgx.ErrNoRows
	}
	return r.rows.Scan(dest...)
}

type memoRows struct {
	res    *memoResult
	pos    int
	err    error
	closed bool
	types  *pgtype.Map
}

func (r *memoRows) Close()                                       { r.closed = true }
func (r *memoRows) Err() error                                   { return r.err }
func (r *memoRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT") }
func (r *memoRows) FieldDescriptions() []pgconn.FieldDescription { return r.res.fields }
func (r *memoRows) Conn() *pgx.Conn                              { return nil }
func (r *memoRows) RawValues() [][]byte                          { return r.res.rows[r.pos] }

func (r *memoRows) Next() bool {
	if r.closed || r.pos+1 >= len(r.res.rows) {
		r.closed = true
		return false
	}
	r.pos++
	return true
}

func (r *memoRows) Scan(dest ...any) error {
	raw := r.res.rows[r.pos]
	if len(dest) != len(raw) {
		return pgx.ErrNoRows
	}
	for i, d := range dest {
		fd := r.res.fields[i]
		if err := r.types.Scan(fd.DataTypeOID, fd.Format, raw[i], d); err != nil {
			return err
		}
	}
	return nil
}

func (r *memoRows) Values() ([]any, error) {
	raw := r.res.rows[r.pos]
	out := make([]any, len(raw))
	for i, b := range raw {
		fd := r.res.fields[i]
		if b == nil {
			continue
		}
		t, ok := r.types.TypeForOID(fd.DataTypeOID)
		if !ok {
			out[i] = string(b)
			continue
		}
		v, err := t.Codec.DecodeValue(r.types, fd.DataTypeOID, fd.Format, b)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
