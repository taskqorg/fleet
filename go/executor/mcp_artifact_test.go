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

// Risk: an agent that names a file of its working area by its absolute path is refused (Lab trial 2026-11-17:
// /Users/Shared/fleet/.../worktree/output/report.md), or one reached through a linked spelling of the root is; while a
// path outside the area, or through a link inside it, must stay refused.
func TestArtifactSaveAbsolutePath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir()) // macOS: /var is a link to /private/var
	noErr(t, err)
	real := filepath.Join(base, "real")
	work := filepath.Join(real, "work")
	noErr(t, os.MkdirAll(filepath.Join(work, "output"), 0o755))
	noErr(t, os.WriteFile(filepath.Join(work, "output", "report.md"), []byte("report"), 0o644))
	noErr(t, os.WriteFile(filepath.Join(base, "secret.txt"), []byte("secret"), 0o644))
	noErr(t, os.Symlink(base, filepath.Join(work, "out")))   // a link inside the area that points outside it
	noErr(t, os.Symlink(real, filepath.Join(base, "alias"))) // the working area's root reached through a link
	linkedWork := filepath.Join(base, "alias", "work")
	db := artifactJournal(t)
	for _, c := range []struct {
		workdir, path string
		ok            bool
	}{
		{work, "output/report.md", true},
		{work, filepath.Join(work, "output", "report.md"), true},
		{work, work + "/./output//report.md", true},
		{work, "/output/report.md", true},                                                // not through the working area: below it, as before
		{work + "/../work", filepath.Join(work, "output", "report.md"), true},            // a configured root that is not clean
		{linkedWork, filepath.Join(linkedWork, "output", "report.md"), true},             // as configured
		{linkedWork, filepath.Join(work, "output", "report.md"), true},                   // resolved
		{work, filepath.Join(linkedWork, "output", "report.md"), true},                   // configured resolved, named through the link
		{work, filepath.Join(work, "out", "real", "work", "output", "report.md"), false}, // through a link below the root
		{work, filepath.Join(base, "secret.txt"), false},
		{work, filepath.Join(work, "out", "secret.txt"), false},
		{work, work + "/../secret.txt", false},
		{work, work + "/output/../output/report.md", false},
		{work, work, false},
		{work, work + "x/output/report.md", false},
	} {
		ctx := M{"hostId": "h", "executionId": "e", "workdir": c.workdir, "spool": filepath.Join(base, "spool")}
		r, err := artifactCall(ctx, "artifact_save", M{"path": c.path}, dbExec{db})
		if err != nil {
			t.Fatalf("%s in %s: %v", c.path, c.workdir, err)
		}
		if refused(r) == c.ok {
			t.Fatalf("%s in %s: want ok=%v, got %v", c.path, c.workdir, c.ok, r)
		}
	}
	var name string
	noErr(t, db.QueryRow("SELECT json_extract(body,'$.name') FROM transfers WHERE kind='upload' ORDER BY rowid DESC LIMIT 1").Scan(&name))
	if name != "output/report.md" {
		t.Fatalf("an absolute path saves under its name in the working area, got %q", name)
	}
	// The run's temporary directory: a file the agent made there is saved under its name below it (HAL0 2026-11-25:
	// two refusals and a copy into the worktree before the save worked).
	tmp := filepath.Join(base, "run-tmp", "e")
	noErr(t, os.MkdirAll(tmp, 0o755))
	noErr(t, os.WriteFile(filepath.Join(tmp, "square.png"), []byte("png"), 0o644))
	noErr(t, os.Symlink(base, filepath.Join(tmp, "up")))
	for _, c := range []struct {
		path string
		ok   bool
	}{{filepath.Join(tmp, "square.png"), true}, {filepath.Join(tmp, "up", "secret.txt"), false}, {tmp + "/../../secret.txt", false}} {
		ctx := M{"hostId": "h", "executionId": "e", "workdir": work, "tempDir": tmp, "spool": filepath.Join(base, "spool")}
		r, err := artifactCall(ctx, "artifact_save", M{"path": c.path}, dbExec{db})
		noErr(t, err)
		if refused(r) == c.ok {
			t.Fatalf("%s: want ok=%v, got %v", c.path, c.ok, r)
		}
	}
	noErr(t, db.QueryRow("SELECT json_extract(body,'$.name') FROM transfers WHERE kind='upload' ORDER BY rowid DESC LIMIT 1").Scan(&name))
	if name != "square.png" {
		t.Fatalf("a temporary file saves under its name below the directory, got %q", name)
	}
	// The run's input folder: a file a connection downloaded there (files_get) is saved without a copy into the worktree.
	in := filepath.Join(base, "input")
	noErr(t, os.MkdirAll(filepath.Join(in, "dam-files"), 0o755))
	noErr(t, os.WriteFile(filepath.Join(in, "dam-files", "doc.jpg"), []byte("jpg"), 0o644))
	noErr(t, os.Symlink(base, filepath.Join(in, "up")))
	for _, c := range []struct {
		path string
		ok   bool
	}{{filepath.Join(in, "dam-files", "doc.jpg"), true}, {filepath.Join(in, "up", "secret.txt"), false}, {in + "/../secret.txt", false}} {
		ctx := M{"hostId": "h", "executionId": "e", "workdir": work, "tempDir": tmp, "inputDir": in, "spool": filepath.Join(base, "spool")}
		r, err := artifactCall(ctx, "artifact_save", M{"path": c.path}, dbExec{db})
		noErr(t, err)
		if refused(r) == c.ok {
			t.Fatalf("%s: want ok=%v, got %v", c.path, c.ok, r)
		}
	}
	noErr(t, db.QueryRow("SELECT json_extract(body,'$.name') FROM transfers WHERE kind='upload' ORDER BY rowid DESC LIMIT 1").Scan(&name))
	if name != "dam-files/doc.jpg" {
		t.Fatalf("an input file saves under its name below the input folder, got %q", name)
	}
	// A refused required file that no later save of the run supplied is declared and reported before the run's receipt.
	// Risk: Fleet accepts the task without the file (41 refused required saves in the 30 days to 2026-12-22).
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
		return e.finishClosed(typedCommand(M{"id": "c", "executionId": "r"}), "completed", "", 1, contract.ProcessClosed{}, "")
	}))
	var sent string
	noErr(t, db.QueryRow(`SELECT group_concat(route||' '||coalesce(json_extract(body,'$.name'),''),'; ') FROM (SELECT * FROM outbox ORDER BY rowid)`).Scan(&sent))
	declare, failed := contract.RouteArtifactsDeclare.Path, contract.RouteArtifactsFailed.Path
	if want := declare + " output/report.md; " + declare + " fr/report.md; " + declare + " shots/a.png; " + declare + " Extra; " + failed + " fr/report.md; " + failed + " shots/a.png; " + failed + " Extra; " +
		contract.RouteReceipts.Path + " "; sent != want {
		t.Fatalf("the ending run sent %q, want %q", sent, want)
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
