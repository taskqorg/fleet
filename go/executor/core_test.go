package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type seen struct {
	mu   sync.Mutex
	rows []string
}

// serve answers each request with answer(path, body) -> status (a 3xx carries an Access login Location).
func serve(t *testing.T, answer func(path string, body M) int) (string, *seen) {
	s := &seen{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := decM(string(b))
		s.mu.Lock()
		s.rows = append(s.rows, r.URL.Path+" "+jStr(body, "executionId"))
		s.mu.Unlock()
		st := answer(r.URL.Path, body)
		if st >= 300 && st < 400 {
			w.Header().Set("Location", "https://login.example/cdn-cgi/access/login?token=x")
		}
		w.WriteHeader(st)
		w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, s
}

func journal(t *testing.T) *sql.DB {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func count(db *sql.DB, table string) (n int) {
	db.QueryRow("SELECT count(*) FROM " + table).Scan(&n)
	return
}

// Requirement: a 4xx row is set aside and reported, never blocking the rows behind it. Risk: one poisoned receipt stops
// every later receipt of the host.
func TestRejectedRowIsSetAsideAndDoesNotBlock(t *testing.T) {
	url, s := serve(t, func(_ string, b M) int {
		if jStr(b, "commandId") == "bad" {
			return 400
		}
		return 200
	})
	db := journal(t)
	queue(db, "/api/hosts/receipts", M{"commandId": "bad", "executionId": "e1"})
	queue(db, "/api/hosts/receipts", M{"commandId": "good", "executionId": "e1"})
	for i := 0; i < 2; i++ {
		if err := flush(db, url, "t", "mac"); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.rows) != 3 || s.rows[2] != "/api/hosts/events e1" || count(db, "outbox") != 0 || count(db, "outbox_failed") != 1 {
		t.Fatalf("rows %v outbox %d failed %d", s.rows, count(db, "outbox"), count(db, "outbox_failed"))
	}
}

// Requirement: 401 (host token) keeps the row queued, and old 401 rows return to the queue. Risk: a token rotation drops
// receipts and leaves executions running forever.
func TestUnauthorizedRowStaysQueued(t *testing.T) {
	url, _ := serve(t, func(string, M) int { return 401 })
	db := journal(t)
	db.Exec("INSERT INTO outbox_failed(route,body,status,reason,failed_at) VALUES('/api/hosts/receipts','{}',401,'x',0),('/api/hosts/events','{}',400,'x',0)")
	requeueUnauthorized(db)
	if count(db, "outbox") != 1 || count(db, "outbox_failed") != 1 {
		t.Fatal("only the 401 row is requeued")
	}
	db.Exec("DELETE FROM outbox")
	queue(db, "/api/hosts/tokens-test", M{"commandId": "c1", "executionId": "e1"})
	flush(db, url, "t", "mac")
	if count(db, "outbox") != 1 || count(db, "outbox_failed") != 1 {
		t.Fatal("401 row was not kept")
	}
}

// Requirement: an edge redirect holds its route and its execution only; order holds within each. Risk: one route behind
// an Access login blocks every execution, or a receipt overtakes its own declaration.
func TestRedirectHoldsOnlyItsRouteAndExecution(t *testing.T) {
	edgeOK("/api/hosts/artifacts/declare")
	url, s := serve(t, func(p string, _ M) int {
		if p == "/api/hosts/artifacts/declare" {
			return 302
		}
		return 200
	})
	db := journal(t)
	queue(db, "/api/hosts/artifacts/declare", M{"name": "a", "executionId": "e1"})
	queue(db, "/api/hosts/artifacts/declare", M{"name": "b", "executionId": "e2"})
	queue(db, "/api/hosts/receipts", M{"commandId": "c3", "executionId": "e3"})
	queue(db, "/api/hosts/receipts", M{"commandId": "c1", "executionId": "e1"})
	queue(db, "/api/hosts/receipts", M{"commandId": "c4", "executionId": "e4"})
	queue(db, "/api/hosts/events", M{"executionId": "e3", "events": []any{M{"id": "1"}}})
	if err := flush(db, url, "t", "mac"); err != nil {
		t.Fatal(err)
	}
	// Executions are delivered concurrently: e1's and e2's declarations are asked together, or one waits for the
	// other's edge answer; order holds within each execution, and e1's receipt never overtakes its declaration.
	byExecution := map[string][]string{}
	for _, r := range s.rows {
		route, execution, _ := strings.Cut(r, " ")
		byExecution[execution] = append(byExecution[execution], route)
	}
	want := map[string][]string{"e3": {"/api/hosts/receipts", "/api/hosts/events"}, "e4": {"/api/hosts/receipts"}}
	for _, x := range []string{"e1", "e2"} {
		if len(byExecution[x]) == 1 && byExecution[x][0] == "/api/hosts/artifacts/declare" {
			want[x] = byExecution[x]
		}
	}
	if len(want) == 2 {
		t.Fatalf("got %v: no declaration was asked", s.rows)
	}
	if enc(byExecution) != enc(want) || count(db, "outbox") != 3 || count(db, "outbox_failed") != 0 {
		t.Fatalf("got %v, left %d", s.rows, count(db, "outbox"))
	}
	holdMu.Lock()
	attempts := holds["/api/hosts/artifacts/declare"].attempts
	holdMu.Unlock()
	if attempts != 0 {
		t.Fatalf("edge attempts %d: answers asked together count as one attempt", attempts)
	}
	// The edge holds its route: the next pass does not ask it again within the backoff.
	sent := len(s.rows)
	if err := flush(db, url, "t", "mac"); err != nil || len(s.rows) != sent {
		t.Fatalf("err=%v rows %v: the held route was asked again", err, s.rows[sent:])
	}
	for _, p := range edgeProblems("") {
		if p.Route == "/api/hosts/artifacts/declare" && (p.Location == nil || *p.Location != "https://login.example/cdn-cgi/access/login") {
			t.Fatalf("location keeps its query: %v", p)
		}
	}
}

// Requirement: one status table; 401 is an edge condition for the coordinator only. Risk: a store 401 retried forever.
func TestOneStatusTable(t *testing.T) {
	for _, c := range []struct {
		s           int
		coord, stor class
	}{{200, classOK, classOK}, {302, classEdge, classEdge}, {401, classEdge, classReject}, {404, classReject, classReject}, {429, classRetry, classRetry}, {503, classRetry, classRetry}} {
		if statusClass(c.s, true) != c.coord || statusClass(c.s, false) != c.stor {
			t.Fatal(c.s)
		}
	}
}

// A host's existing journal must open under the new release, also when several processes open it at once, and keep its
// queued rows. A queued row's ID is never used again, so a late answer cannot remove or fail a newer receipt.
func journalUpgradeKeepsRows(t *testing.T) {
	sections, err := journalSections()
	noErr(t, err)
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	old, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	noErr(t, err)
	for _, section := range sections[:11] {
		_, err := old.Exec(section)
		noErr(t, err)
	}
	_, err = old.Exec(`PRAGMA user_version=11;
		INSERT INTO outbox(rowid,route,body,attempts,last_error) VALUES(3,'/a','{"n":3}',2,'cut'),(7,'/b','{"n":7}',0,NULL)`)
	noErr(t, err)
	noErr(t, old.Close())
	errs := make(chan error, 4)
	for range cap(errs) {
		go func() {
			db, err := openJournal(path)
			if err == nil {
				err = db.Close()
			}
			errs <- err
		}()
	}
	for range cap(errs) {
		noErr(t, <-errs)
	}
	db, err := openJournal(path)
	noErr(t, err)
	defer db.Close()
	var rows string
	noErr(t, db.QueryRow(`SELECT group_concat(rowid||route||body||attempts||coalesce(last_error,'')||(enqueued_at>0),' ') FROM (SELECT rowid,* FROM outbox ORDER BY rowid)`).Scan(&rows))
	if want := `3/a{"n":3}2cut1 7/b{"n":7}01`; rows != want {
		t.Fatalf("queued rows %q, want %q", rows, want)
	}
	_, err = db.Exec("DELETE FROM outbox")
	noErr(t, err)
	var id, queued int64
	noErr(t, db.QueryRow("INSERT INTO outbox(route,body) VALUES('/c','{}') RETURNING rowid").Scan(&id))
	noErr(t, db.QueryRow("SELECT enqueued_at FROM outbox").Scan(&queued))
	if id != 8 || queued == 0 {
		t.Fatalf("new row: id %d, want 8 (never a used one), enqueued at %d", id, queued)
	}
}
