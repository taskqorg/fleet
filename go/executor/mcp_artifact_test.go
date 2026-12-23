package main

import (
	"database/sql"
	"fleet/contract"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// answerTransfers plays the transfer lane: every queued transfer gets reply until the test ends.
func answerTransfers(t *testing.T, db *sql.DB, reply string) {
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop); <-done }) // before the journal closes: cleanups run last first
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				db.Exec("UPDATE transfers SET state='done',response=? WHERE response IS NULL", reply)
				wakeAll(db)
			}
		}
	}()
}

// wakeAll signals every waiting FIFO of the journal, as the executor does for the reply it writes (wake.go).
func wakeAll(db *sql.DB) {
	paths, _ := filepath.Glob(filepath.Join(journalDir(db), "wake", "*"))
	for _, p := range paths {
		if f, err := os.OpenFile(p, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Write([]byte{1})
			f.Close()
		}
	}
}

func artifactJournal(t *testing.T) *sql.DB {
	db, err := openJournal(filepath.Join(t.TempDir(), "journal.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	answerTransfers(t, db, `{"artifactId":"a","state":"done"}`)
	return db
}

func refused(r any) bool { return jAt(r, "isError") == true }

// A refused required file that no later save of the run supplied is declared and reported before the run's receipt.
// Risk: Fleet accepts the task without the file (41 refused required saves in the 30 days to 2026-12-22).
func refusedRequiredFileIsReported(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	write(t, filepath.Join(work, "output", "report.md"), "report")
	db := artifactJournal(t)
	ctx := M{"hostId": "h", "executionId": "r", "workdir": work, "spool": filepath.Join(base, "spool")}
	for _, c := range []struct {
		args M
		ok   bool
	}{
		{M{"text": "notes", "media_type": "text/plain", "required": true}, false}, // names nothing: the next required save settles it
		{M{"path": "gone.txt", "name": "Notes", "required": true}, false},
		{M{"text": "notes", "name": "Notes", "media_type": "text/plain", "required": true}, true},
		{M{"path": "gone.md", "name": "optional"}, false},
		{M{"path": "/tmp/absent.md", "name": "output/report.md", "required": true}, false},
		{M{"path": "output/report.md"}, true},                // the file, but not marked required
		{M{"path": "fr/report.md", "required": true}, false}, // another folder's file of that name does not settle it
		{M{"path": "../shots/a.png", "required": true}, false},
		{M{"path": "output/report.md", "required": true}, true},
		{M{"path": "output/report.md", "name": "Extra", "required": true, "mediaType": "text/plain"}, false},
	} {
		r, err := artifactCall(ctx, "artifact_save", c.args, dbExec{db})
		noErr(t, err)
		if refused(r) == c.ok {
			t.Fatalf("%v: want ok=%v, got %v", c.args, c.ok, r)
		}
	}
	noErr(t, func() error { _, err := db.Exec("DELETE FROM outbox"); return err }())
	e := &executor{db: db, host: "h"}
	noErr(t, e.inTx(func() error { // a personal script ends inside a transaction
		return e.finishClosed(typedCommand(M{"id": "c", "executionId": "r"}), "completed", "", &workerExit{Seq: 1}, contract.ProcessClosed{})
	}))
	var sent string
	noErr(t, db.QueryRow(`SELECT group_concat(route||' '||coalesce(json_extract(body,'$.name'),''),'; ') FROM (SELECT * FROM outbox ORDER BY rowid)`).Scan(&sent))
	declare, failed := contract.RouteArtifactsDeclare.Path, contract.RouteArtifactsFailed.Path
	if want := declare + " output/report.md; " + declare + " fr/report.md; " + declare + " shots/a.png; " + declare + " Extra; " + failed + " fr/report.md; " + failed + " shots/a.png; " + failed + " Extra; " +
		contract.RouteReceipts.Path + " "; sent != want {
		t.Fatalf("the ending run sent %q, want %q", sent, want)
	}
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
