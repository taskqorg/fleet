package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"fleet/contract"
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
}

// The artifact tool supplies the native command and execution itself. A file
// in the worktree can serve as evidence even though it is outside run-tmp.
func TestArtifactSaveBlockedDiagnostic(t *testing.T) {
	db := artifactJournal(t)
	work := t.TempDir()
	noErr(t, os.WriteFile(filepath.Join(work, "diagnostic.txt"), []byte("sandbox denied write"), 0600))
	ctx := M{"hostId": "h", "executionId": "this-run", "commandId": "this-command",
		"workdir": work, "tempDir": t.TempDir(), "spool": t.TempDir()}
	args := M{"path": "diagnostic.txt", "role": contract.BlockedDiagnosticRole}
	r, err := artifactCall(ctx, "artifact_save", args, dbExec{db})
	noErr(t, err)
	if refused(r) {
		t.Fatalf("refused: %v", r)
	}
	var role, executionID, commandID string
	var previews, required bool
	noErr(t, db.QueryRow(`SELECT json_extract(body,'$.role'), json_extract(body,'$.executionId'), json_extract(body,'$.commandId'),
  json_extract(body,'$.previews'), json_extract(body,'$.required') FROM transfers WHERE kind='upload'`).
		Scan(&role, &executionID, &commandID, &previews, &required))
	if role != contract.BlockedDiagnosticRole || executionID != "this-run" || commandID != "this-command" || previews || required {
		t.Fatalf("unexpected diagnostic transfer: %s %s %s previews=%t required=%t", role, executionID, commandID, previews, required)
	}
	args["execution_id"] = "another-run"
	_, err = artifactCall(ctx, "artifact_save", args, dbExec{db})
	if err == nil || err.Error() != "Invalid artifact tool arguments" {
		t.Fatalf("artifact_save with a caller-selected execution returned %v", err)
	}
}

// A transfer queued by a native process can run after that process has
// exited, even when the executor has not journaled or sent the close yet.
func TestBlockedDiagnosticFirstReserveAfterNativeExit(t *testing.T) {
	db := artifactJournal(t)
	cmd := exec.Command("sh", "-c", "read line || true")
	stdin, err := cmd.StdinPipe()
	noErr(t, err)
	noErr(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	pid := cmd.Process.Pid
	ident, err := identity(pid)
	noErr(t, err)
	_, err = db.Exec(`INSERT INTO commands (id, body) VALUES ('this-command', '{}')`)
	noErr(t, err)
	_, err = db.Exec(`INSERT INTO launches (execution, command, session, grp) VALUES ('this-run', 'this-command', 'session', ?)`, pid)
	noErr(t, err)
	_, err = db.Exec(`INSERT INTO owned (execution, pid, identity) VALUES ('this-run', ?, ?)`, pid, ident)
	noErr(t, err)
	if f := checkDiagnosticLaunch(db, "this-run", "this-command"); f != nil {
		t.Fatalf("live native run was refused: %+v", f)
	}

	noErr(t, stdin.Close())
	noErr(t, cmd.Wait())
	path := filepath.Join(t.TempDir(), "diagnostic.txt")
	noErr(t, os.WriteFile(path, []byte("sandbox blocked the edit"), 0600))
	body := transferJob{Path: path, ExecutionId: "this-run", CommandID: new("this-command"), Role: contract.BlockedDiagnosticRole}
	for _, tc := range []struct {
		name     string
		reserved bool
	}{
		{"new reservation refused", false},
		{"admitted reservation recovered after a lost reply", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request contract.ArtifactReserveRequest
				if r.URL.Path != contract.RouteArtifactsReserve.Path ||
					json.NewDecoder(r.Body).Decode(&request) != nil ||
					str0(request.ArtifactId) != "diagnostic" || request.ExistingOnly == nil || !*request.ExistingOnly {
					t.Error("post-exit request must look up the existing reservation by ID")
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				if !tc.reserved {
					http.Error(w, "no admitted reservation", http.StatusNotFound)
					return
				}
				io.WriteString(w, `{"artifactId":"diagnostic","state":"stored"}`)
			}))
			defer server.Close()
			job := body
			out, f := runUpload(newTransferClient(server.URL, "test", "host", nil), db, "diagnostic", &job)
			if tc.reserved {
				if f != nil || jAt(out, "state") != "stored" {
					t.Fatalf("existing reservation was lost: %v, %+v", out, f)
				}
			} else if f == nil || !f.refused {
				t.Fatalf("first reservation after native exit: %+v", f)
			}
		})
	}
}

// Risk: artifact_list without arguments returns every artifact of the project in one reply (Lab trial 2026-11-17:
// ~220k characters, over the harness's tool-output limit); the project needs scope "project" and pages by cursor.
func TestArtifactListDefaultsToOwnExecution(t *testing.T) {
	db := artifactJournal(t)
	ctx := M{"hostId": "h", "executionId": "own", "workdir": t.TempDir()}
	for _, c := range []struct {
		args   M
		filter string
	}{
		{M{}, `{"cursor":null,"executionId":"own","mediaType":null,"taskId":null}`},
		{M{"scope": "execution"}, `{"cursor":null,"executionId":"own","mediaType":null,"taskId":null}`},
		{M{"execution_id": "", "scope": ""}, `{"cursor":null,"executionId":"own","mediaType":null,"taskId":null}`}, // empty is absent
		{M{"scope": "project", "task_id": ""}, `{"cursor":null,"executionId":null,"mediaType":null,"taskId":""}`},
		{M{"scope": "project", "cursor": "17"}, `{"cursor":"17","executionId":null,"mediaType":null,"taskId":null}`},
		{M{"task_id": "t"}, `{"cursor":null,"executionId":null,"mediaType":null,"taskId":"t"}`},
		{M{"execution_id": "other", "media_type": "text/plain"}, `{"cursor":null,"executionId":"other","mediaType":"text/plain","taskId":null}`},
	} {
		if r, err := artifactCall(ctx, "artifact_list", c.args, dbExec{db}); err != nil || refused(r) {
			t.Fatalf("%v: %v %v", c.args, r, err)
		}
		var body string
		noErr(t, db.QueryRow("SELECT body FROM transfers WHERE kind='list' ORDER BY rowid DESC LIMIT 1").Scan(&body))
		b, _ := dec(body)
		if got := enc(jAt(b, "filter")); got != c.filter {
			t.Fatalf("%v: filter %s, want %s", c.args, got, c.filter)
		}
	}
	for _, c := range []struct {
		args M
		word string
	}{{M{"scope": "everything"}, "scope"}, {M{"scope": "project", "execution_id": "x"}, "scope"}, {M{"scope": "execution", "task_id": "t"}, "scope"}, {M{"cursor": true}, "cursor"}, {M{"task_id": true}, "task_id"}} {
		if r, _ := artifactCall(ctx, "artifact_list", c.args, dbExec{db}); !refused(r) || !strings.Contains(enc(r), c.word) {
			t.Fatalf("%v: an unknown scope, one beside a filter, or a value that is not text is refused: %v", c.args, r)
		}
	}
	var schema any
	for _, tool := range mcpTools(ctx)["tools"].([]any) {
		if jAt(tool, "name") == "artifact_list" {
			schema = tool
		}
	}
	if d := jStr(jAt(schema, "description")); !strings.Contains(d, "this execution") || !strings.Contains(d, `scope="project"`) || !strings.Contains(d, "nextCursor") {
		t.Fatalf("the description names the default, the project scope and paging: %q", d)
	}
}

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Inline reports must queue the original text from a session without a writable worktree.
func TestArtifactSaveInlineText(t *testing.T) {
	db := artifactJournal(t)
	ctx := M{"hostId": "h", "executionId": "review", "spool": t.TempDir(), "workdir": t.TempDir()}
	const report = "## Verdict\n\nPass — geprüft.\n"
	inline := M{"text": report, "name": "review.md", "media_type": "text/markdown", "required": true}
	reply, err := delegationCall("artifact_save", inline, ctx, db)
	noErr(t, err)
	if refused(reply) {
		t.Fatalf("inline report refused: %v", reply)
	}
	var path, name, media, execution string
	noErr(t, db.QueryRow(`SELECT json_extract(body,'$.path'), json_extract(body,'$.name'),
		json_extract(body,'$.mediaType'), json_extract(body,'$.executionId') FROM transfers WHERE kind='upload'`).
		Scan(&path, &name, &media, &execution))
	body, err := os.ReadFile(path)
	noErr(t, err)
	if string(body) != report || name != "review.md" || media != "text/markdown; charset=utf-8" || execution != "review" {
		t.Fatalf("unexpected transfer: %q %q %q %q", body, name, media, execution)
	}
	var declared int
	noErr(t, db.QueryRow("SELECT count(*) FROM outbox WHERE json_extract(body,'$.name')='review.md'").Scan(&declared))
	if declared != 1 {
		t.Fatalf("expected one required declaration, got %d", declared)
	}
	for _, args := range []M{
		{},
		{"text": report, "name": "review.md"},
		{"text": report, "media_type": "text/markdown"},
		{"text": report, "path": "review.md", "name": "review.md", "media_type": "text/markdown"},
		{"text": false, "name": "review.md", "media_type": "text/markdown"},
	} {
		reply, err := delegationCall("artifact_save", args, ctx, db)
		noErr(t, err)
		if !refused(reply) {
			t.Fatalf("invalid inline save accepted: %v", args)
		}
	}
}
