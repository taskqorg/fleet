package obs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// fakeClickHouse keeps the names of the inserted spans in order and drops a repeated token, as the span table does.
type fakeClickHouse struct {
	mu         sync.Mutex
	down       bool          // refuses with an HTTP 404 that says nothing about the rows
	loseAnswer bool          // stores the next insert and breaks the connection
	hang       chan struct{} // stores, then answers only when it closes
	tokens     map[string]bool
	names      []string
	inserts    int
	gap        uint64
}

func (f *fakeClickHouse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	refuse := func(status int, code string) {
		f.mu.Unlock()
		w.Header().Set("X-ClickHouse-Exception-Code", code)
		w.WriteHeader(status)
	}
	if f.down {
		refuse(404, "60") // UNKNOWN_TABLE
		return
	}
	q := r.URL.Query()
	if !strings.HasPrefix(q.Get("query"), "INSERT") {
		f.mu.Unlock()
		return
	}
	f.inserts++
	if bytes.Contains(body, []byte(`"name":"bad"`)) {
		refuse(400, "27")
		return
	}
	if token := q.Get("insert_deduplication_token"); q.Get("async_insert") == "0" && !f.tokens[token] {
		f.tokens[token] = true
		sc := bufio.NewScanner(bytes.NewReader(body))
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			_, name, _ := strings.Cut(sc.Text(), `"name":"`)
			name, _, _ = strings.Cut(name, `"`)
			if f.names = append(f.names, name); name == "telemetry.gap" {
				_, items, _ := strings.Cut(sc.Text(), `"items":`)
				fmt.Sscan(items, &f.gap)
			}
		}
	}
	lose, hang := f.loseAnswer, f.hang
	f.loseAnswer = false
	f.mu.Unlock()
	if hang != nil {
		<-hang
	}
	if lose {
		panic(http.ErrAbortHandler)
	}
}

func (f *fakeClickHouse) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeClickHouse) stored() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.names)
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not reached: " + what)
		}
	}
}

// hold lets inserts hang until the returned function runs.
func hold(t *testing.T, f *fakeClickHouse) func() {
	hang := make(chan struct{})
	f.set(func() { f.hang = hang })
	release := sync.OnceFunc(func() {
		f.set(func() { f.hang = nil })
		close(hang)
	})
	t.Cleanup(release)
	return release
}

func spanLines(names ...string) []byte {
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, `{"name":"%s","execution_id":"run-%s"}`+"\n", n, n)
	}
	return []byte(b.String())
}

// Own test O9: a span never makes the product wait, and once the store has it ClickHouse gets it once.
func TestSpanWriter(t *testing.T) {
	type events struct {
		sync.Mutex
		down int
		up   []int64
	}
	start := func(t *testing.T, path string, f *fakeClickHouse, change func(*Writer)) (*Writer, *events, func()) {
		srv := httptest.NewServer(f)
		t.Cleanup(srv.Close)
		e := &events{}
		w := &Writer{CH: &ClickHouse{URL: srv.URL}, Path: path, Every: 5 * time.Millisecond, Rows: 10, retry: 5 * time.Millisecond,
			OnDown: func() { e.Lock(); e.down++; e.Unlock() }, OnUp: func(lost int64) { e.Lock(); e.up = append(e.up, lost); e.Unlock() }}
		if change != nil {
			change(w)
		}
		ctx, cancel := context.WithCancel(context.Background())
		w.Run(ctx)
		stop := func() { cancel(); w.Wait(10 * time.Second) }
		t.Cleanup(stop)
		return w, e, stop
	}
	opened := func(t *testing.T, w *Writer) {
		until(t, "the store is open", func() bool { return w.store.Load() != nil })
	}
	file := func(t *testing.T) string { return filepath.Join(t.TempDir(), "telemetry", "spans.sqlite") }
	fake := func() *fakeClickHouse { return &fakeClickHouse{tokens: map[string]bool{}} }
	add := func(t *testing.T, w *Writer, key string, names ...string) {
		t.Helper()
		if err := w.AddBatch(key, len(names), spanLines(names...)); err != nil {
			t.Fatal(err)
		}
	}
	empty := func(w *Writer) func() bool {
		return func() bool { got, err := w.Waiting(); return err == nil && got.Rows == 0 }
	}

	t.Run("an error keeps the system's words and no others", func(t *testing.T) {
		var got string
		SetSink(func(s *Span) { got = s.ErrorClass + " " + s.Attrs["fleet.error"] })
		defer SetSink(nil)
		for want, fail := range map[string]func(){
			"internal signal: killed": func() { Command("sh", "-c", "kill -9 $$").Run() },
			"network connection refused": func() {
				_, s := Start(t.Context(), "call", KindClient)
				s.End(&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)})
			},
			"internal ": func() {
				_, s := Start(t.Context(), "read", KindInternal)
				s.End(errors.New("the words of a person"))
			},
		} {
			if fail(); got != want {
				t.Errorf("a failed span says %q, want %q", got, want)
			}
		}
	})

	t.Run("a full channel drops and never blocks", func(t *testing.T) {
		w := &Writer{ch: make(chan *Span, 1)}
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.Add(&Span{})
			w.Add(&Span{})
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Add blocked on a full queue")
		}
		if w.Dropped() != 1 {
			t.Fatalf("dropped %d spans, want 1", w.Dropped())
		}
	})

	t.Run("an outage loses and repeats nothing", func(t *testing.T) {
		f := fake()
		w, e, _ := start(t, file(t), f, nil)
		opened(t, w)
		add(t, w, "host:first", "first")
		until(t, "the first batch is sent", empty(w))
		f.set(func() { f.down = true })
		var want []string
		for i := range 300 {
			want = append(want, fmt.Sprintf("s%03d", i))
			if i%2 == 0 {
				add(t, w, fmt.Sprintf("host:%d", i), want[i])
			} else {
				w.Add(&Span{Name: want[i]})
				until(t, "the span is on disk", func() bool { got, _ := w.Waiting(); return got.Rows == int64(i+1) })
			}
		}
		until(t, "the outage is reported", func() bool { e.Lock(); defer e.Unlock(); return e.down == 1 })
		f.set(func() { f.down, f.loseAnswer = false, true })
		until(t, "everything is sent", empty(w))
		if got := f.stored()[1:]; !slices.Equal(got, want) {
			t.Fatalf("stored %d spans, want the %d in order once: %v", len(got), len(want), got)
		}
		until(t, "the end is reported", func() bool { e.Lock(); defer e.Unlock(); return slices.Equal(e.up, []int64{0, 0}) })
		if w.Dropped() != 0 {
			t.Fatalf("lost %d spans", w.Dropped())
		}
	})

	t.Run("a repeated host batch is stored once", func(t *testing.T) {
		f := fake()
		w, _, _ := start(t, file(t), f, nil)
		opened(t, w)
		add(t, w, "host:1", "a")
		until(t, "the batch is sent", empty(w))
		add(t, w, "host:1", "a")
		add(t, w, "host:2", "b")
		until(t, "the rest is sent", empty(w))
		if got := f.stored(); !slices.Equal(got, []string{"a", "b"}) {
			t.Fatalf("stored %v", got)
		}
	})

	t.Run("one bad row stops no other", func(t *testing.T) {
		f, path := fake(), file(t)
		w, e, stop := start(t, path, f, nil)
		opened(t, w)
		names := strings.Fields("a b c d e bad g h i j k")
		add(t, w, "host:1", names...)
		until(t, "the good rows are sent", empty(w))
		if got, want := f.stored(), slices.DeleteFunc(names, func(n string) bool { return n == "bad" }); !slices.Equal(got, want) {
			t.Fatalf("stored %v, want %v", got, want)
		}
		if l := w.Loss(); l.SetAside != 1 || l.Dropped() != 1 || e.down != 0 {
			t.Fatalf("loss %+v, %d outages", l, e.down)
		}
		stop()
		w, _, _ = start(t, path, f, nil)
		opened(t, w)
		if l := w.Loss(); l.SetAside != 1 || l.LastAt.IsZero() {
			t.Fatalf("after a restart: %+v", l)
		}
	})

	t.Run("a bound removes the oldest and records the gap", func(t *testing.T) {
		f, path := fake(), file(t)
		f.down = true
		const limit = 2 << 20
		w, _, _ := start(t, path, f, func(w *Writer) { w.maxBytes = limit })
		opened(t, w)
		pad := strings.Repeat("x", 5_000)
		for i := range 400 {
			add(t, w, fmt.Sprintf("host:%d", i), fmt.Sprintf("s%03d%s", i, pad))
		}
		// The newest rows can still be in the write-ahead log, which the size of the file does not show. An eviction after
		// the recovery would spare the group being sent and take newer rows.
		until(t, "the store and its file are under the bound", func() bool {
			used, _, err := w.store.Load().size()
			info, statErr := os.Stat(path)
			return err == nil && statErr == nil && max(used, info.Size()) <= limit
		})
		f.set(func() { f.down = false })
		until(t, "the gap is stored", func() bool { return slices.Contains(f.stored(), "telemetry.gap") && empty(w)() })
		got := f.stored()
		if lost := w.Loss().BoundDropped; lost == 0 || f.gap != uint64(lost) || len(got)-1 != 400-int(lost) || !strings.HasPrefix(got[len(got)-2], "s399") {
			t.Fatalf("lost %d, gap of %d, stored %d", lost, f.gap, len(got)-1)
		}
	})

	t.Run("a full disk costs only rows that cannot leave", func(t *testing.T) {
		f := fake()
		w, _, _ := start(t, file(t), f, func(w *Writer) { w.DiskLow = func() bool { return true } })
		opened(t, w)
		release := hold(t, f)
		add(t, w, "host:0", "a")
		until(t, "the insert hangs", func() bool { return len(f.stored()) == 1 })
		add(t, w, "host:1", "b")
		time.Sleep(50 * time.Millisecond) // ten checks of the disk with a row in the queue and no failure
		release()
		until(t, "the rows are sent", empty(w))
		if w.Dropped() != 0 {
			t.Fatal("removed rows that were on their way")
		}
		f.set(func() { f.down = true })
		add(t, w, "host:2", "c")
		until(t, "a group is saved", func() bool { saved, _ := w.store.Load().hasPart(); return saved })
		add(t, w, "host:3", "d", "e")
		until(t, "the rest is removed", func() bool { return w.Loss().BoundDropped == 2 })
	})

	t.Run("a stop during an insert repeats it unchanged", func(t *testing.T) {
		f, path := fake(), file(t)
		w, _, stop := start(t, path, f, nil)
		opened(t, w)
		release := hold(t, f)
		add(t, w, "host:1", "a", "b")
		until(t, "the insert hangs", func() bool { return len(f.stored()) == 2 })
		for range 200 { // twice the channel: a hanging insert does not hold up the way to the disk
			until(t, "the channel drains", func() bool { return len(w.ch) < cap(w.ch) })
			w.Add(&Span{Name: "own"})
		}
		until(t, "the spans are on disk", func() bool { got, _ := w.Waiting(); return got.Rows == 202 })
		second, _, stopSecond := start(t, path, fake(), nil)
		time.Sleep(50 * time.Millisecond)
		if err := second.AddBatch("host:2", 1, spanLines("c")); err == nil {
			t.Fatal("a second process took the store")
		}
		stopSecond()
		stop()
		release()
		next, _, _ := start(t, path, f, nil)
		until(t, "the rest is sent", empty(next))
		if got := f.stored(); len(got) != 202 || !slices.Equal(got[:3], []string{"a", "b", "own"}) || w.Dropped() != 0 {
			t.Fatalf("stored %d spans, lost %d", len(got), w.Dropped())
		}
	})

	t.Run("a purge leaves no row to send", func(t *testing.T) {
		s, err := openSpool(file(t))
		if err != nil {
			t.Fatal(err)
		}
		defer s.db.Close()
		w := &Writer{wake: make(chan struct{}, 1)}
		w.store.Store(s)
		add(t, w, "host:1", "a")
		add(t, w, "host:2", "b", "c")
		if err := w.Remove(t.Context(), []string{"run-a", "run-b"}); err != nil {
			t.Fatal(err)
		}
		p, err := s.next(10)
		if err != nil || p == nil || !bytes.Equal(p.body, spanLines("c")) {
			t.Fatalf("left %+v, %v; want c", p, err)
		}
		if err := w.Remove(t.Context(), []string{"run-c"}); !errors.Is(err, ErrSending) {
			t.Fatalf("with an unconfirmed group: %v", err)
		}
	})

	t.Run("a damaged group is reported", func(t *testing.T) {
		w, e, _ := start(t, file(t), fake(), nil)
		opened(t, w)
		if _, err := w.store.Load().db.Exec(`INSERT INTO part(id, until, skip, rows) VALUES('g', 0, 0, 'x')`); err != nil {
			t.Fatal(err)
		}
		add(t, w, "host:1", "a")
		until(t, "the failure is reported", func() bool { e.Lock(); defer e.Unlock(); return e.down == 1 })
	})

	t.Run("free space goes back before rows go", func(t *testing.T) {
		path := file(t)
		s, err := openSpool(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.db.Close()
		var sync int
		if err := s.db.QueryRow(`PRAGMA synchronous`).Scan(&sync); err != nil || sync != 2 {
			t.Fatalf("synchronous %d, %v; want 2, FULL", sync, err)
		}
		if _, err := s.add("", 1, bytes.Repeat([]byte("x"), 3*spoolVacuumStep*4096), 0, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`DELETE FROM batch`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.add("", 1, spanLines("a"), 0, 0); err != nil {
			t.Fatal(err)
		}
		_, before, _ := s.size()
		if err := s.release(); err != nil {
			t.Fatal(err)
		}
		if _, free, err := s.size(); err != nil || before-free != spoolVacuumStep {
			t.Fatalf("one step returned %d pages, %v; want %d", before-free, err, spoolVacuumStep)
		}
		w := &Writer{Every: time.Minute, maxBytes: spoolMaxBytes, down: true, DiskLow: func() bool {
			info, err := os.Stat(path)
			return err != nil || info.Size() > 1<<20
		}}
		w.store.Store(s)
		if err := w.enforce(); err != nil || w.DiskLow() || w.Loss().BoundDropped != 0 {
			t.Fatalf("lost %d rows, disk low %t, %v", w.Loss().BoundDropped, w.DiskLow(), err)
		}
	})

	t.Run("a store that takes no writes counts as behind", func(t *testing.T) {
		w, _, _ := start(t, file(t), fake(), nil)
		opened(t, w)
		db := w.store.Load().db
		if _, err := db.Exec(`PRAGMA max_page_count = 1`); err != nil { // the present size: a full disk
			t.Fatal(err)
		}
		before, big := time.Now(), bytes.Repeat([]byte("x"), 1_000_000)
		if err := w.AddBatch("host:1", 1, big); err == nil {
			t.Fatal("a full store took a batch")
		}
		if got, err := w.Waiting(); err != nil || got.Blocked == nil || got.Oldest.Before(before) {
			t.Fatalf("waiting %+v, %v", got, err)
		}
		if _, err := db.Exec(`PRAGMA max_page_count = 1000000`); err != nil {
			t.Fatal(err)
		}
		add(t, w, "host:1", "a")
		until(t, "the store is even again", func() bool { got, err := w.Waiting(); return err == nil && got.Oldest.IsZero() })
	})

	// Against a real server of the installed version: FLEET_TEST_CLICKHOUSE_URL names one with an empty database.
	t.Run("the installed version", func(t *testing.T) {
		ch := &ClickHouse{URL: os.Getenv("FLEET_TEST_CLICKHOUSE_URL")}
		if ch.URL == "" {
			t.Skip("no FLEET_TEST_CLICKHOUSE_URL")
		}
		ctx := t.Context()
		if err := ch.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		row := func(name, start string) string {
			return fmt.Sprintf(`{"trace_id":"%s","span_id":"%s","service":"coordinator","name":"%s","kind":"server","start":"%s","duration_ns":1,"outcome":"ok"}`+"\n", id(16), id(8), name, start)
		}
		now := time.Now().UTC()
		name := "test-" + id(8)
		// Two month partitions in one insert, repeated after other inserts and with other content.
		rows := row(name, now.Format(TimeFormat)) + row(name, now.AddDate(0, -1, 0).Format(TimeFormat))
		for i, body := range []string{rows, rows, row(name+"-other", now.Format(TimeFormat)), rows, row(name, now.Format(TimeFormat))} {
			token := name
			if i == 2 {
				token += "-other"
			}
			if err := ch.Insert(ctx, "span", []byte(body), token); err != nil {
				t.Fatal(err)
			}
		}
		var got []struct{ N int }
		if err := ch.Query(ctx, `SELECT count() AS N FROM span WHERE name = {n:String}`, map[string]string{"n": name}, &got); err != nil || got[0].N != 2 {
			t.Fatalf("%v rows, %v; want 2", got, err)
		}
		type reading struct {
			Month    uint32
			DiskFree *float64
			Duration uint64
		}
		replies, err := QueryObservedRows[reading](ctx, ch, `SELECT toYYYYMM(start) AS Month,
			if(start < {now:DateTime64(6)}, NULL, 0.) AS DiskFree, duration_ns AS Duration
			FROM span WHERE name = {n:String} ORDER BY start`,
			map[string]string{"n": name, "now": now.Format(TimeFormat)})
		if err != nil || len(replies) != 2 || replies[0].Month >= replies[1].Month ||
			replies[0].DiskFree != nil || replies[1].DiskFree == nil || *replies[1].DiskFree != 0 ||
			replies[0].Duration != 1 || replies[1].Duration != 1 {
			t.Fatalf("ordered JSONEachRow with null and zero: %+v, %v", replies, err)
		}
		good := row(name, now.Format(TimeFormat))
		for _, bad := range [][2]string{{`"kind":"server"`, `"kind":"none"`}, {now.Format(TimeFormat), "yesterday"}, {`"duration_ns":1`, `"duration_ns":-1`},
			{`"duration_ns":1`, `"duration_ns":"x"`}, {`"trace_id":"`, `"trace_id":"00`}, {`"duration_ns":1`, `"duration_ns":1,"items":1.5`}} {
			if err := ch.Insert(ctx, "span", []byte(good+strings.Replace(good, bad[0], bad[1], 1)), id(16)); !isRowError(err) {
				t.Errorf("%s: not a row error: %v", bad[1], err)
			}
		}
		if err := ch.Insert(ctx, "no_such_table", []byte(good), id(16)); err == nil || isRowError(err) {
			t.Errorf("a missing table: %v", err)
		}
	})
}
