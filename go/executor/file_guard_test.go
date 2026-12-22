package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"fleet/contract"
)

func write(t *testing.T, path string, data string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func guardRefused(t *testing.T, path, base, why string) {
	t.Helper()
	f, _, err := openForUpload(path, base)
	if err == nil {
		f.Close()
		t.Fatalf("%s: opened %s", why, path)
	}
	if _, ok := err.(guardError); !ok {
		t.Fatalf("%s: %v", why, err)
	}
}

// Requirement: §9 path guard (owner decision OD2 = B): an upload opens one regular file with a single link, outside
// every credential store in code, inside FLEET_FILES_ROOTS when set; links are resolved first and checked by device
// and inode. Risk: a prompt-injected agent attaches ~/.ssh/id_ed25519, a harness login or Fleet's own token file to an
// issue through a symlink, a hard link or a relative path.
func TestGuardRefuses(t *testing.T) {
	home, work, outside := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	claudeDir, codexDir := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("CODEX_HOME", codexDir)
	t.Setenv("FLEET_TOKEN_FILE", write(t, filepath.Join(outside, "owner-token"), "tok"))
	t.Setenv("FLEET_CF_ACCESS_FILE", write(t, filepath.Join(outside, "access.env"), "CF_ACCESS_CLIENT_SECRET=s"))
	gitConnections := filepath.Join(outside, "forge-keys")
	t.Setenv("FLEET_CONNECTIONS_DIR", gitConnections)
	gitKey := write(t, filepath.Join(gitConnections, "repo", "id_ed25519"), "invented key")
	guardRefused(t, gitKey, work, gitConnections)
	t.Setenv("FLEET_FILES_ROOTS", "")
	runs := filepath.Join(outside, "runs")
	runFilePath = write(t, filepath.Join(runs, "exec-1.env"), "FLEET_RUN_TOKEN=x")
	t.Cleanup(func() { runFilePath = "" })
	other := write(t, filepath.Join(runs, "exec-2.env"), "FLEET_RUN_TOKEN=y")

	ok := write(t, filepath.Join(work, "shot.png"), "png")
	f, info, err := openForUpload("shot.png", work)
	if err != nil || info.Size() != 3 {
		t.Fatalf("a plain file in the work folder: %v", err)
	}
	f.Close()

	for _, p := range []string{
		filepath.Join(home, ".ssh/id_ed25519"), filepath.Join(home, ".aws/credentials"), filepath.Join(home, ".gnupg/private-keys-v1.d/k.key"),
		filepath.Join(home, ".netrc"), filepath.Join(home, ".config/ufobe-agents/site-access.env"), filepath.Join(home, ".config/gh/hosts.yml"), filepath.Join(home, ".config/fleet/tokens/mac-claude"),
		filepath.Join(home, ".hermes/.env"), filepath.Join(home, "Library/Keychains/login.keychain-db"),
		filepath.Join(home, ".claude/.credentials.json"), filepath.Join(home, ".codex/auth.json"),
		filepath.Join(claudeDir, ".credentials.json"), filepath.Join(codexDir, "auth.json"),
	} {
		write(t, p, "secret")
		guardRefused(t, p, work, p)
	}
	// A symlink in a credential directory is still a credential, even if its target is elsewhere.
	displaced := write(t, filepath.Join(outside, "displaced"), "secret")
	sshLink := filepath.Join(home, ".ssh", "id_external")
	if err := os.Symlink(displaced, sshLink); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(work, "alias")
	if err := os.Symlink(sshLink, alias); err != nil {
		t.Fatal(err)
	}
	guardRefused(t, alias, work, filepath.Join(home, ".ssh"))
	for _, p := range []string{os.Getenv("FLEET_TOKEN_FILE"), os.Getenv("FLEET_CF_ACCESS_FILE"), runFilePath, other} {
		guardRefused(t, p, work, p)
	}
	// In a run HOME is the harness's home: the run file names the executor user's home and the executor's own stores
	// (data folder with the journal, host secret). The default data folder and the gateway's state are covered too.
	userHome, data := t.TempDir(), t.TempDir()
	t.Setenv("FLEET_USER_HOME", userHome)
	t.Setenv("FLEET_RUN_DENY", enc([]any{data, filepath.Join(outside, "host-secret")}))
	dataDefault := ".local/state/fleet/executor/journal.sqlite"
	if runtime.GOOS == "darwin" {
		dataDefault = "Library/Application Support/Fleet/executor/journal.sqlite"
	}
	for _, p := range []string{filepath.Join(userHome, ".ssh/id_ed25519"), filepath.Join(userHome, ".config/ufobe-agents/site-access.env"), filepath.Join(userHome, ".config/fleet/host-secret"),
		filepath.Join(data, "journal.sqlite"), write(t, filepath.Join(outside, "host-secret"), "s"),
		filepath.Join(home, dataDefault), filepath.Join(home, ".local/share/fleet/gateway/state/spool/d.jsonl")} {
		write(t, p, "secret")
		guardRefused(t, p, work, p)
	}
	// Reached through a symlink in the work folder, a symlinked folder, or a relative path.
	os.Symlink(filepath.Join(home, ".ssh/id_ed25519"), filepath.Join(work, "innocent.png"))
	guardRefused(t, "innocent.png", work, "symlink to a key")
	os.Symlink(filepath.Join(home, ".ssh"), filepath.Join(work, "keys"))
	guardRefused(t, "keys/id_ed25519", work, "symlinked folder")
	rel, _ := filepath.Rel(work, filepath.Join(home, ".netrc"))
	guardRefused(t, rel, work, "relative path")
	// A hard link to a credential, a FIFO, a directory.
	os.Link(filepath.Join(home, ".codex/auth.json"), filepath.Join(work, "auth-copy.json"))
	guardRefused(t, "auth-copy.json", work, "hard link")
	syscall.Mkfifo(filepath.Join(work, "pipe"), 0o600)
	guardRefused(t, "pipe", work, "FIFO")
	guardRefused(t, outside, work, "directory")
	guardRefused(t, "missing.png", work, "missing")
	// A file swapped for a symlink between resolving and opening.
	guardBeforeOpen = func() { os.Remove(ok); os.Symlink(filepath.Join(home, ".ssh/id_ed25519"), ok) }
	guardRefused(t, "shot.png", work, "swapped for a symlink")
	// Sessions and worktrees inside the executor's data folder stay uploadable; its stores do not.
	if runtime.GOOS == "darwin" {
		shot := write(t, filepath.Join(home, "Library/Application Support/Fleet/executor/sessions/s1/worktree/out.png"), "png")
		if f, _, err := openForUpload(shot, work); err != nil {
			t.Fatalf("a worktree file in the data folder: %v", err)
		} else {
			f.Close()
		}
	}
	// A folder that may be entered but not listed (mode 0311) still lets its readable file through.
	hidden := write(t, filepath.Join(work, "searchonly", "s.png"), "s")
	os.Chmod(filepath.Dir(hidden), 0o311)
	t.Cleanup(func() { os.Chmod(filepath.Dir(hidden), 0o700) })
	if f, _, err := openForUpload(hidden, work); err != nil {
		t.Fatalf("a file under a search-only folder: %v", err)
	} else {
		f.Close()
	}
	// A root of / holds every path.
	t.Setenv("FLEET_FILES_ROOTS", "/")
	if f, _, err := openForUpload(write(t, filepath.Join(work, "plain.png"), "p"), work); err != nil {
		t.Fatalf("root /: %v", err)
	} else {
		f.Close()
	}
	t.Setenv("FLEET_FILES_ROOTS", "")
	// A folder on the path swapped for a symlink to the key folder: the walk opens each folder without following links.
	decoy := write(t, filepath.Join(work, "sub", "id_ed25519"), "decoy")
	guardBeforeOpen = func() {
		os.RemoveAll(filepath.Dir(decoy))
		os.Symlink(filepath.Join(home, ".ssh"), filepath.Dir(decoy))
	}
	guardRefused(t, "sub/id_ed25519", work, "folder swapped for a symlink")
	guardBeforeOpen = func() {}
	// Code mode: a bridged upload reads only inside the sandbox's read roots.
	allowed := filepath.Join(work, "allowed")
	write(t, filepath.Join(allowed, "a.txt"), "a")
	uploadRoots = pinUploadRoots([]string{allowed})
	t.Cleanup(func() { uploadRoots = nil })
	write(t, filepath.Join(work, "elsewhere.txt"), "e")
	guardRefused(t, "elsewhere.txt", work, "outside the code read roots")
	if f, _, err := openForUpload("allowed/a.txt", work); err != nil {
		t.Fatalf("inside the code read roots: %v", err)
	} else {
		f.Close()
	}
	if err := os.Rename(allowed, allowed+"-moved"); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(allowed, "a.txt"), "replacement")
	guardRefused(t, "allowed/a.txt", work, "replacement code read root")
	uploadRoots = nil
	// Roots: a link inside a root to a file outside it, and .. that leaves the root.
	t.Setenv("FLEET_FILES_ROOTS", work)
	write(t, filepath.Join(outside, "notes.txt"), "n")
	os.Symlink(filepath.Join(outside, "notes.txt"), filepath.Join(work, "notes.txt"))
	guardRefused(t, "notes.txt", work, "symlink out of the root")
	guardRefused(t, "../"+filepath.Base(outside)+"/notes.txt", work, ".. out of the root")
	write(t, filepath.Join(work, "in.txt"), "i")
	if f, _, err := openForUpload("in.txt", work); err != nil {
		t.Fatalf("inside the root: %v", err)
	} else {
		f.Close()
	}
}

// fileGateway is a fake gateway for the file modes: it counts requests, checks an upload's raw body against its
// headers and answers a download with body.
type fileGateway struct {
	*httptest.Server
	requests atomic.Int64
	upload   atomic.Pointer[observedUpload]
}

type observedUpload struct {
	args map[string]any
	sha  string
}

func newFileGateway(t *testing.T, body []byte) *fileGateway {
	g := &fileGateway{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.requests.Add(1)
		w.Header().Set("X-Fleet-Call-Id", "c1")
		switch r.URL.Path {
		case "/v1/call/youtrack/attachment_add":
			b, _ := io.ReadAll(r.Body)
			sum := sha256.Sum256(b)
			raw, _ := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Fleet-Args"))
			observation := &observedUpload{sha: hex.EncodeToString(sum[:])}
			json.Unmarshal(raw, &observation.args)
			g.upload.Store(observation)
			if r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("X-Fleet-Sha256") != observation.sha || r.ContentLength != int64(len(b)) {
				w.WriteHeader(400)
				return
			}
			io.WriteString(w, `[{"id":"85-7","name":"shot.png","size":3,"mimeType":"image/png"}]`)
		case "/v1/call/youtrack/attachment_get":
			meta, _ := json.Marshal(map[string]any{"name": "screen.png", "mediaType": "image/png", "bytes": len(body)})
			w.Header().Set("X-Fleet-File", base64.RawURLEncoding.EncodeToString(meta))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Write(body)
		default:
			io.WriteString(w, `{"ok":true}`)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

var fileSpec = M{"name": "youtrack", "instructions": "i", "tools": []any{
	M{"name": "issue_get", "description": "d", "inputSchema": M{"type": "object"}, "idempotent": true},
	M{"name": "attachment_add", "description": "d", "inputSchema": M{"type": "object", "required": []any{"issue", "path"}}, "idempotent": false, "file": "upload"},
	M{"name": "attachment_get", "description": "d", "inputSchema": M{"type": "object", "required": []any{"issue", "attachment"}}, "idempotent": true, "file": "download"},
}}

// Requirement: §9 client tripwire: a file holding the caller's own bearer (also split across a read boundary) or the
// Access secret is refused before any request. Risk: an agent uploads its own token or the machine's Access secret.
func TestClientTripwire(t *testing.T) {
	gw := newFileGateway(t, nil)
	work := t.TempDir()
	t.Setenv("FLEET_WORK_DIR", work)
	t.Setenv("FLEET_RUN_TOKEN", "invented-run-token-0123456789")
	access := write(t, filepath.Join(t.TempDir(), "access.env"), "CF_ACCESS_CLIENT_ID=id\nCF_ACCESS_CLIENT_SECRET=invented-access-secret\n")
	t.Setenv("FLEET_CF_ACCESS_FILE", access)
	tool := fileSpec["tools"].([]any)[1]
	split := strings.Repeat("a", 256<<10-5) + "invented-run-token-0123456789" + strings.Repeat("b", 100)
	write(t, filepath.Join(work, "split.log"), split)
	write(t, filepath.Join(work, "access.txt"), "x invented-access-secret y")
	write(t, filepath.Join(work, "invented-access-secret.txt"), "clean")
	write(t, filepath.Join(work, "clean.txt"), "clean")
	for url, files := range map[string][]string{gw.URL: {"split.log", "access.txt", "invented-access-secret.txt"}, "https://" + gw.Listener.Addr().String(): {"split.log", "access.txt"}} {
		t.Setenv("FLEET_GATEWAY_URL", url)
		for _, f := range files {
			l := connectionCall("youtrack", tool, M{"issue": "TGT-1", "path": f})
			if l.Outcome != contract.CallOutcomeError || *l.ErrorCode != "secret-in-file" {
				t.Fatalf("%s %s: %s", url, f, enc(l))
			}
		}
	}
	if gw.requests.Load() != 0 {
		t.Fatal("a refused file reached the gateway")
	}
	t.Setenv("FLEET_GATEWAY_URL", gw.URL)
	if l := connectionCall("youtrack", tool, M{"issue": "TGT-1", "path": "clean.txt"}); l.Outcome != contract.CallOutcomeOk || gw.requests.Load() != 1 {
		t.Fatalf("clean file: %s", enc(l))
	}

}

// Requirement: §9 path guard in a run: the run file anchors the denylist on the executor user's home, the executor's
// stores and every registry account's login folders, and carries the executor's FLEET_FILES_ROOTS. Risk: an agent whose
// HOME is the harness home attaches another account's Claude or Codex login, or the journal with every run token.
func TestUploadDenyLines(t *testing.T) {
	dir := t.TempDir()
	native, credential := filepath.Join(dir, "b-native"), filepath.Join(dir, "b-home")
	registry := write(t, filepath.Join(dir, "accounts.json"), enc(M{"b": M{"harness": "claude", "home": filepath.Join(dir, "b"), "nativeHome": native, "credentialHome": credential}}))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	t.Setenv("FLEET_CODEX_HOME", filepath.Join(dir, "codex"))
	t.Setenv("FLEET_FILES_ROOTS", "/srv/share")
	lines := uploadDenyLines(filepath.Join(dir, "data"))
	for _, want := range []string{native, filepath.Join(credential, ".claude/.credentials.json"), filepath.Join(dir, "data", "journal.sqlite"),
		filepath.Join(dir, "data", "runs"), filepath.Join(dir, "codex"), registry, "FLEET_FILES_ROOTS=/srv/share\n", "FLEET_USER_HOME="} {
		if !strings.Contains(lines, want) {
			t.Fatalf("%s missing from %s", want, lines)
		}
	}
	if strings.Contains(lines, `"`+filepath.Join(dir, "data")+`"`) {
		t.Fatal("the whole data folder (sessions and worktrees) is denied")
	}
}
