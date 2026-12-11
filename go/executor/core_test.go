package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"
)

type seen struct {
	mu   sync.Mutex
	rows []string
}

func TestStoreProbeCacheEvidence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable) // any HTTP reply still counts as reachable
	}))
	t.Cleanup(srv.Close)
	e := executor{storeCfg: &storeFile{Id: "fixture", LocalEndpoint: &srv.URL}}
	var probes []*obs.Span
	obs.SetSink(func(s *obs.Span) { probes = append(probes, s) })
	t.Cleanup(func() { obs.SetSink(nil) })

	first, firstTrace := e.stores()
	cached, cachedTrace := e.stores()
	if !first[0].Reachable || !cached[0].Reachable || len(probes) != 1 || firstTrace != cachedTrace || firstTrace != probes[0].TraceID {
		t.Fatal("cache did not reuse a single positive probe and its trace")
	}
	if probes[0].Attrs["fleet.store_probe_result"] != "http_reply" || probes[0].Attrs["fleet.store_key"] != obs.StoreKey("fixture") {
		t.Fatalf("unexpected positive probe: %v", probes[0].Attrs)
	}
	unreachable := "http://127.0.0.1:0/"
	e.storeCfg.LocalEndpoint = &unreachable
	e.storeAt = time.Now().Add(-time.Minute)
	negative, negativeTrace := e.stores()
	if negative[0].Reachable || len(probes) != 2 || negativeTrace == firstTrace || negativeTrace != probes[1].TraceID ||
		probes[1].Attrs["fleet.store_probe_result"] != "transport_error" {
		t.Fatal("cache refresh did not retain a distinct negative probe")
	}
	wire, err := json.Marshal(probes)
	if err != nil || strings.Contains(string(wire), unreachable) || strings.Contains(string(wire), srv.URL) {
		t.Fatal("probe serialized an endpoint or could not be encoded")
	}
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

// Repeated native session IDs must not split consecutive events into separate outbox requests.
func TestNativeSessionReceiptOnlyOnObservationChange(t *testing.T) {
	e, _ := scriptExecutor(t)
	lines := make(chan string, 4)
	for _, native := range []string{"known", "known", "learned", "learned"} {
		lines <- enc(M{"type": "system", "session_id": native})
	}
	l := &live{command: typedCommand(M{"id": "c", "sessionId": "s", "executionId": "x", "kind": "start",
		"payload": M{"harness": "claude"}}), native: "known", lines: lines}
	if _, err := e.tickOne("x", l); err != nil {
		t.Fatal(err)
	}
	rows, err := e.db.Query("SELECT route,body FROM outbox ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var receipts []string
	events := 0
	for rows.Next() {
		var route, body string
		if err := rows.Scan(&route, &body); err != nil {
			t.Fatal(err)
		}
		switch route {
		case "/api/hosts/receipts":
			receipts = append(receipts, jStr(decM(body), "nativeSessionId"))
		case "/api/hosts/events":
			events++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if events != 4 || enc(receipts) != `["known","learned"]` || l.native != "learned" {
		t.Fatalf("events=%d, native receipts=%v, final native=%q", events, receipts, l.native)
	}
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

// Requirement: Claude runs only where the placement setting matches the platform; native ids are safe argv. Risk: Claude
// started on an unplaced host (PDS18), or an id read as a flag.
func TestPlacementAndNativeID(t *testing.T) {
	for _, c := range []struct{ set, os, rel, want, err string }{
		{"", "darwin", "", "", "claude-placement-unset"}, {"mac", "darwin", "", "mac", ""}, {"mac", "linux", "", "", "claude-placement-platform-mismatch"},
		{"windows-wsl", "linux", "5.15.0-microsoft-standard-WSL2", "windows-wsl", ""}, {"windows-wsl", "linux", "6.1.0", "", "claude-placement-platform-mismatch"}, {"x", "linux", "", "", "claude-placement-invalid"},
	} {
		got, err := claudePlacement(c.set, c.os, c.rel)
		if got != c.want || (err == nil) != (c.err == "") || err != nil && err.Error() != c.err {
			t.Fatal(c, got, err)
		}
	}
	for n, ok := range map[string]bool{"abc-123": true, "": false, "-x": false, "a b": false, "a;b": false} {
		if safeNativeID(n) != ok {
			t.Fatal(n)
		}
	}
}

// Requirement: the store key file formats on the hosts all read. Risk: the store never registers.
func TestStoreKeyFormats(t *testing.T) {
	d := t.TempDir()
	for name, text := range map[string]string{"a": `{"accessKeyId":"GK1","secretAccessKey":"s1"}`, "b": "export AWS_ACCESS_KEY_ID=GK1\nAWS_SECRET_ACCESS_KEY='s1'\n", "c": "GK1\ns1\n",
		"d": "==== ACCESS KEY INFORMATION ====\nKey ID:              GK1\nKey name:            fleet-coordinator\nSecret key:          s1\n"} {
		os.WriteFile(filepath.Join(d, name), []byte(text), 0o600)
		if id, s, ok := readKey(filepath.Join(d, name)); !ok || id != "GK1" || s != "s1" {
			t.Fatal(name, id, s)
		}
	}
}

// Requirement: the store registration and report are the host-protocol types, with the key and the configured capacity
// (W4). Risk: a renamed store field reaches the coordinator as a missing key.
func TestStoreSenderTyped(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "key"), []byte(`{"accessKeyId":"GK1","secretAccessKey":"s1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg *storeFile
	if err := json.Unmarshal([]byte(enc(M{"id": "st1", "zone": "z", "bucket": "b", "keyFile": filepath.Join(d, "key"), "capacityBytes": json.Number("1000")})), &cfg); err != nil {
		t.Fatal(err)
	}
	r := storeRegistration(cfg, "h1")
	if r == nil || r.HostId != "h1" || r.Store.Id != "st1" || enc(r.Store.AccessKeyId) != `"GK1"` || enc(r.Store.CapacityBytes) != "1000" || enc(r.Store.Zone) != `"z"` {
		t.Fatalf("%+v", r)
	}
	var back contract.StoresRequest
	dec := json.NewDecoder(strings.NewReader(enc(r)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&back); err != nil {
		t.Fatal(err)
	}
	if rep, _ := storeReport(cfg); len(rep) != 1 || rep[0].Id != "st1" || rep[0].Reachable || enc(rep[0].CapacityBytes) != "1000" {
		t.Fatalf("%+v", rep)
	}
	// An empty project-roots list is sent, so the coordinator clears the host's roots.
	if b := enc(contract.PollRequest{ProjectRoots: []string{}}); !strings.Contains(b, `"projectRoots":[]`) {
		t.Fatal(b)
	}
}

// Requirement: the journal schema has one source (journal.sql) applied by user_version, once per section, also when
// several processes open one journal (C20). Risk: a new column is a silent no-op on an existing journal, or a section
// runs twice and fails startup.
func TestJournalVersioned(t *testing.T) {
	// An existing pre-version journal (user_version 0, tables present): the first section applies over it.
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	old, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec("CREATE TABLE outbox(route TEXT NOT NULL,body TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	old.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db, err := openJournal(path)
			if err == nil {
				db.Close()
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v, tables int
	db.QueryRow("PRAGMA user_version").Scan(&v)
	if want := strings.Count(journalSQL, "\n-- version "); v != want {
		t.Fatalf("user_version %d, want %d", v, want)
	}
	db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('commands','sessions','delegation_requests','outbox','outbox_failed','transfers')").Scan(&tables)
	if tables != 6 {
		t.Fatalf("%d of 6 journal tables", tables)
	}
}

// Requirement: readiness data is the host-protocol Readiness, a missing checkout a failed check with its reason (W4).
// Risk: a renamed check field reaches the coordinator as a missing key and a broken host looks ready.
func TestReadinessTyped(t *testing.T) {
	e := &executor{host: "h1"}
	r := e.readiness(M{"projectId": "fixture", "project": M{"environments": []any{M{"hostId": "h1", "checkoutPath": filepath.Join(t.TempDir(), "absent")}}}}, "")
	if r.Ok || r.HostId != "h1" || len(r.Checks) == 0 || r.Checks[0].Check != "checkout" || enc(r.Checks[0].Reason) != `"checkout-missing"` {
		t.Fatal(enc(r))
	}
	// The wire names the coordinator reads.
	if b := enc(r.Checks[0]); b != `{"check":"checkout","reason":"checkout-missing","status":"failed","target":"`+r.Checks[0].Target+`"}` {
		t.Fatal(b)
	}
	if b := enc(contract.CheckoutResult{CheckoutPath: "/c", Status: contract.CheckoutStatusSynced}); b != `{"checkoutPath":"/c","status":"synced"}` {
		t.Fatal(b)
	}
}
