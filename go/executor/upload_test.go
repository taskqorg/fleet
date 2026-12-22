package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"fleet/contract"
)

// Requirement: typed artifact reply failures retain resumable transfers and never emit terminal receipts.
// Risk: a malformed success body advances an upload or retires accepted output work.
func TestTypedReserveMismatchRetainsTransfer(t *testing.T) {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	path := filepath.Join(t.TempDir(), "output.txt")
	if err := os.WriteFile(path, []byte("retained output"), 0600); err != nil {
		t.Fatal(err)
	}
	body := M{"path": path, "name": "output.txt", "executionId": "x", "command": M{"id": "command", "executionId": "x"}}
	if err := enqueue(db, "upload", "upload", body); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hosts/artifacts/reserve" {
			t.Error("advanced past malformed reserve")
		}
		fmt.Fprint(w, `{"artifactId":"upload","state":9}`)
	}))
	defer server.Close()
	value, f := runJob(newTransferClient(server.URL, "fixture", "host", nil), db, "upload", "upload", readJob(enc(body)))
	if f == nil || !f.retry {
		t.Fatal("invalid typed reply did not retain retry")
	}
	if err := (dbExec{db}).tx(func(x execer) error { return settleJob(x, "host", "upload", "upload", readJob(enc(body)), 0, value, f) }); err != nil {
		t.Fatal(err)
	}
	var state string
	db.QueryRow("SELECT state FROM transfers WHERE id='upload'").Scan(&state)
	if state != "queued" || count(db, "outbox") != 0 {
		t.Fatal("decode failure retired work or emitted terminal receipt")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("accepted output bytes removed")
	}
}

// Requirement: FLT-6 unrecoverable upload failures (missing local file or exhausted recovery) record the exact
// terminal cause and terminate the transfers job so the host update queue (fleet-update) is released.
// Risk: failed or unrecoverable uploads remain queued/running in transfers and deadlock update drain indefinitely.
func TestUploadTerminalFailureReleasesUpdateQueue(t *testing.T) {
	t.Run("missing_local_file_terminates_and_records_failure", func(t *testing.T) {
		e, _ := scriptExecutor(t)

		missing := filepath.Join(t.TempDir(), "missing.json")
		body := M{"path": missing, "spool": true, "name": "result.json", "mediaType": "application/json", "executionId": "ex-missing"}
		if err := enqueue(e.db, "job-missing", "upload", body); err != nil {
			t.Fatal(err)
		}

		v, f := runJob(newTransferClient("http://127.0.0.1:0", "tok", "h1", nil), e.db, "job-missing", "upload", readJob(enc(body)))
		if f == nil || f.retry {
			t.Fatalf("expected terminal non-retryable failure for missing file, got: %+v", f)
		}
		if err := (dbExec{e.db}).tx(func(x execer) error {
			return settleJob(x, "h1", "job-missing", "upload", readJob(enc(body)), 0, v, f)
		}); err != nil {
			t.Fatal(err)
		}
		var state, resp string
		if err := e.db.QueryRow("SELECT state,response FROM transfers WHERE id='job-missing'").Scan(&state, &resp); err != nil {
			t.Fatal(err)
		}
		if state != "failed" || !strings.Contains(resp, "no such file") && !strings.Contains(resp, "cannot find") {
			t.Fatalf("unexpected state=%s resp=%s", state, resp)
		}
		var route, outBody string
		if err := e.db.QueryRow("SELECT route,body FROM outbox LIMIT 1").Scan(&route, &outBody); err != nil {
			t.Fatal(err)
		}
		if route != "/api/hosts/artifacts/failed" || !strings.Contains(outBody, f.msg) {
			t.Fatalf("unexpected outbox route=%s body=%s", route, outBody)
		}
	})

	t.Run("exhausted_recovery_terminates_and_records_failure", func(t *testing.T) {
		e, _ := scriptExecutor(t)

		path := filepath.Join(t.TempDir(), "result.json")
		if err := os.WriteFile(path, []byte(`{"ok":true}`), 0600); err != nil {
			t.Fatal(err)
		}
		body := M{"path": path, "spool": true, "name": "result.json", "mediaType": "application/json", "executionId": "ex-exhausted"}
		if err := enqueue(e.db, "job-exhausted", "upload", body); err != nil {
			t.Fatal(err)
		}

		var reserves atomic.Int32
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/hosts/artifacts/reserve":
				n := reserves.Add(1)
				fmt.Fprintf(w, `{"artifactId":"art-%d","state":"pending","storeId":"s1","partSize":33554432}`, n)
			case "/api/hosts/artifacts/parts":
				fmt.Fprintf(w, `{"storeId":"s1","parts":[{"partNumber":1,"url":"%s/s3/missing"}]}`, server.URL)
			case "/s3/missing":
				io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `<Error><Code>NoSuchUpload</Code><Message>Upload not found</Message></Error>`)
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
		}))
		defer server.Close()

		v, f := runJob(newTransferClient(server.URL, "tok", "h1", nil), e.db, "job-exhausted", "upload", readJob(enc(body)))
		if f == nil || f.retry {
			t.Fatalf("expected terminal failure after bounded recovery, got: %+v", f)
		}
		if !strings.Contains(f.msg, "Upload not found") {
			t.Fatalf("terminal cause lost exact error: %s", f.msg)
		}
		if reserves.Load() != maxUploadRecoveries+1 {
			t.Fatalf("expected %d bounded reserve attempts, got %d", maxUploadRecoveries+1, reserves.Load())
		}
		var freshBody string
		e.db.QueryRow("SELECT body FROM transfers WHERE id='job-exhausted'").Scan(&freshBody)
		if err := (dbExec{e.db}).tx(func(x execer) error {
			return settleJob(x, "h1", "job-exhausted", "upload", readJob(freshBody), 0, v, f)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("local file copy prematurely removed: %v", err)
		}
	})
}

// Requirement: a refused reservation (409 purged) fails the transfer at once and reports artifacts/failed with the
// execution, the name and the coordinator's message; risk: the step waits a day for an upload that never starts
// (2026-11-26, DAM page images).
func TestRefusedReserveReportsExecutionAndName(t *testing.T) {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	path := filepath.Join(t.TempDir(), "page.jpg")
	if err := os.WriteFile(path, []byte("page"), 0600); err != nil {
		t.Fatal(err)
	}
	body := M{"path": path, "name": "pages/p1.jpg", "executionId": "ex-1"}
	if err := enqueue(db, "up-1", "upload", body); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(409)
		fmt.Fprint(w, `{"statusCode":409,"error":"Conflict","message":"Content was purged"}`)
	}))
	defer server.Close()
	v, f := runJob(newTransferClient(server.URL, "fixture", "host", nil), db, "up-1", "upload", readJob(enc(body)))
	if f == nil || f.retry || !f.refused || f.msg != "409 Content was purged" {
		t.Fatalf("refusal %+v", f)
	}
	if err := (dbExec{db}).tx(func(x execer) error { return settleJob(x, "host", "up-1", "upload", readJob(enc(body)), 0, v, f) }); err != nil {
		t.Fatal(err)
	}
	var route, out string
	if err := db.QueryRow("SELECT route,body FROM outbox LIMIT 1").Scan(&route, &out); err != nil {
		t.Fatal(err)
	}
	var req struct {
		ExecutionId, Name string
		Refused           bool
	}
	json.Unmarshal([]byte(out), &req)
	if route != "/api/hosts/artifacts/failed" || req.ExecutionId != "ex-1" || req.Name != "pages/p1.jpg" || !req.Refused {
		t.Fatalf("report %s %s", route, out)
	}
}

// A retry may see different local bytes after the original artifact is stored.
// Only the store's reservation can identify the verified copy.
func TestUploadRetentionProofUsesReservedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	if err := os.WriteFile(path, []byte("changed after reservation"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for _, tc := range []struct {
		name         string
		includeProof bool
	}{
		{"original reservation", true}, {"legacy reservation", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != contract.RouteArtifactsReserve.Path {
					t.Errorf("unexpected artifact route: %s", r.URL.Path)
					w.WriteHeader(404)
					return
				}
				reply := M{"artifactId": "already-stored", "state": "stored"}
				if tc.includeProof {
					reply["sha256"], reply["size"] = retainedFixtureDigest, 2
				}
				fmt.Fprint(w, enc(reply))
			}))
			defer server.Close()
			body := transferJob{Path: path, Name: "result.json", ExecutionId: "run"}
			id := newUUID()
			if err := enqueue(db, id, "upload", body); err != nil {
				t.Fatal(err)
			}
			got, f := runUpload(newTransferClient(server.URL, "invented", "fixture", nil), db, id, &body)
			if f != nil {
				t.Fatalf("upload retry: %+v", f)
			}
			if enc(got) != enc(M{"artifactId": "already-stored", "state": "stored"}) {
				t.Fatalf("upload response changed: %v", got)
			}
			var raw string
			if err := db.QueryRow("SELECT body FROM transfers WHERE id=?", id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			reserved := readJob(raw)
			if tc.includeProof {
				if reserved.Digest != retainedFixtureDigest || reserved.Size == nil || *reserved.Size != 2 {
					t.Fatal("journal retained the wrong bytes")
				}
			} else if reserved.Digest != "" || reserved.Size != nil {
				t.Fatal("legacy reply presented a local digest as stored")
			}
		})
	}
}
