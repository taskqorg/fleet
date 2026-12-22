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
	"strconv"
	"strings"
	"sync/atomic"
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

// Own test O4: a path or a link takes no read, write or removal out of its folder, and no login file is uploaded.
// A required file refused this way is reported.
func TestFilesStayInTheirFolder(t *testing.T) {
	t.Run("upload", uploadRefusesLogins)
	t.Run("artifact", artifactPathStaysInside)
	t.Run("refused artifact", refusedRequiredFileIsReported)
	t.Run("output", outputLinksAreNotCollected)
	t.Run("input", inputLinksAreNotFollowed)
	t.Run("code mode", codeFileStaysInWorktree)
	t.Run("connection", connectionNameIsNoPath)
	t.Run("own settings", personalAntigravitySettingsStay)
}

func uploadRefusesLogins(t *testing.T) {
	home, work, outside := t.TempDir(), t.TempDir(), t.TempDir()
	for name, value := range map[string]string{
		"HOME": home, "FLEET_USER_HOME": filepath.Join(outside, "user"), "FLEET_FILES_ROOTS": "",
		"FLEET_CONNECTIONS_DIR": filepath.Join(outside, "keys"), "FLEET_TOKEN_FILE": filepath.Join(outside, "owner-token"),
		"FLEET_CF_ACCESS_FILE": filepath.Join(outside, "access.env"), "CLAUDE_CONFIG_DIR": filepath.Join(outside, "claude"),
		"CODEX_HOME": filepath.Join(outside, "codex"), "FLEET_RUN_DENY": enc([]any{filepath.Join(outside, "data")}),
	} {
		t.Setenv(name, value)
	}
	runFilePath = filepath.Join(outside, "runs", "exec-1.env")
	t.Cleanup(func() { runFilePath = "" })
	for _, p := range []string{
		filepath.Join(home, ".ssh/id_ed25519"), filepath.Join(home, ".aws/credentials"), filepath.Join(home, ".netrc"),
		filepath.Join(home, ".config/ufobe-agents/site-access.env"), filepath.Join(home, ".config/gh/hosts.yml"),
		filepath.Join(home, ".claude/.credentials.json"), filepath.Join(home, ".codex/auth.json"),
		filepath.Join(outside, "user/.ssh/id_ed25519"), filepath.Join(outside, "keys/repo/id_ed25519"), filepath.Join(outside, "owner-token"),
		filepath.Join(outside, "access.env"), filepath.Join(outside, "claude/.credentials.json"), filepath.Join(outside, "codex/auth.json"),
		filepath.Join(outside, "data/journal.sqlite"), runFilePath, filepath.Join(outside, "runs/exec-2.env"),
	} {
		write(t, p, "secret")
		guardRefused(t, p, work, p)
	}
	key := filepath.Join(home, ".ssh/id_ed25519")
	noErr(t, os.Symlink(key, filepath.Join(work, "innocent.png")))
	guardRefused(t, "innocent.png", work, "link to a key")
	noErr(t, os.Symlink(filepath.Dir(key), filepath.Join(work, "keys")))
	guardRefused(t, "keys/id_ed25519", work, "linked folder")
	noErr(t, os.Link(filepath.Join(home, ".codex/auth.json"), filepath.Join(work, "copy.json")))
	guardRefused(t, "copy.json", work, "hard link")
	shot := write(t, filepath.Join(work, "shot.png"), "png")
	f, _, err := openForUpload("shot.png", work)
	if err != nil {
		t.Fatalf("a plain file in the work folder: %v", err)
	}
	f.Close()
	guardBeforeOpen = func() { os.Remove(shot); os.Symlink(key, shot) }
	t.Cleanup(func() { guardBeforeOpen = func() {} })
	guardRefused(t, "shot.png", work, "swapped for a link")
	guardBeforeOpen = func() {}
	t.Setenv("FLEET_FILES_ROOTS", work)
	guardRefused(t, write(t, filepath.Join(outside, "notes.txt"), "n"), work, "outside the granted folders")

	// The login folders of the other accounts of the host come from the account registry.
	native, credential := filepath.Join(outside, "b-native"), filepath.Join(outside, "b-home")
	t.Setenv("FLEET_NATIVE_ACCOUNTS", write(t, filepath.Join(outside, "accounts.json"),
		enc(M{"b": M{"harness": "claude", "home": filepath.Join(outside, "b"), "nativeHome": native, "credentialHome": credential}})))
	lines := uploadDenyLines(filepath.Join(outside, "data"))
	for _, want := range []string{native, filepath.Join(credential, ".claude/.credentials.json"), filepath.Join(outside, "accounts.json")} {
		if !strings.Contains(lines, want) {
			t.Errorf("%s missing from %s", want, lines)
		}
	}
}

func artifactPathStaysInside(t *testing.T) {
	base, err := canon(t.TempDir())
	noErr(t, err)
	work, tmp, input := filepath.Join(base, "work"), filepath.Join(base, "tmp"), filepath.Join(base, "input")
	write(t, filepath.Join(base, "secret.txt"), "secret")
	for _, dir := range []string{work, tmp, input} {
		write(t, filepath.Join(dir, "report.md"), "report")
		noErr(t, os.Symlink(base, filepath.Join(dir, "up")))
	}
	db := artifactJournal(t)
	for path, ok := range map[string]bool{
		"report.md": true, filepath.Join(work, "report.md"): true, filepath.Join(tmp, "report.md"): true, filepath.Join(input, "report.md"): true,
		filepath.Join(base, "secret.txt"): false, work + "/../secret.txt": false, tmp + "/../secret.txt": false, input + "/../secret.txt": false,
		filepath.Join(work, "up", "secret.txt"): false, filepath.Join(tmp, "up", "secret.txt"): false, filepath.Join(input, "up", "secret.txt"): false,
		work + "x/report.md": false,
	} {
		r, err := artifactCall(M{"hostId": "h", "executionId": "e", "workdir": work, "tempDir": tmp, "inputDir": input,
			"spool": filepath.Join(base, "spool")}, "artifact_save", M{"path": path}, dbExec{db})
		if err != nil || refused(r) == ok {
			t.Errorf("%s: want ok=%v, got %v, %v", path, ok, r, err)
		}
	}
}

func outputLinksAreNotCollected(t *testing.T) {
	e, root := scriptExecutor(t)
	out, key := filepath.Join(root, "s", "output"), write(t, filepath.Join(root, "secret", "key"), "k")
	write(t, filepath.Join(out, "sub", "a.txt"), "a")
	noErr(t, os.Link(key, filepath.Join(out, "hard")))
	noErr(t, os.Symlink(filepath.Dir(key), filepath.Join(out, "dir")))
	noErr(t, os.Symlink(key, filepath.Join(out, "file")))
	var declared []string
	noErr(t, e.artifacts(filepath.Join(root, "s"), []string{"output"}, "x1", &declared))
	if strings.Join(declared, ",") != "sub/a.txt" || count(e.db, "transfers") != 1 {
		t.Fatalf("collected %v", declared)
	}
	noErr(t, os.Symlink(filepath.Dir(key), filepath.Join(root, "s", "linked")))
	if err := e.artifacts(filepath.Join(root, "s"), []string{"linked"}, "x2", &declared); err == nil {
		t.Fatal("a linked output folder was collected")
	}
}

func inputLinksAreNotFollowed(t *testing.T) {
	base := t.TempDir()
	input, outside := filepath.Join(base, "input"), filepath.Join(base, "outside")
	noErr(t, os.MkdirAll(input, 0o755))
	noErr(t, os.MkdirAll(outside, 0o755))
	noErr(t, os.Symlink(outside, filepath.Join(input, "sub")))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blob" {
			w.Write([]byte("artifact bytes"))
			return
		}
		w.Write([]byte(`{"url":"http://` + r.Host + `/blob"}`))
	}))
	defer server.Close()
	t.Setenv("FLEET_CF_ACCESS_FILE", filepath.Join(base, "none"))
	e := &executor{url: server.URL, token: "t", host: "h"}
	stage := func(rel string) error {
		return e.stageInputs(M{"inputs": []any{M{"artifactId": "a", "path": rel}}}, input, "e1")
	}
	for _, rel := range []string{"sub/f", "sub/deeper/f"} {
		if err := stage(rel); err == nil {
			t.Errorf("%s was staged through a link", rel)
		}
	}
	if left, _ := os.ReadDir(outside); len(left) > 0 {
		t.Fatalf("staging created %s outside the input folder", left[0].Name())
	}
	noErr(t, stage("in/f"))
}

// Code Mode writes files inside the executor, where the sandbox of the system does not apply.
func codeFileStaysInWorktree(t *testing.T) {
	_, work := installFixture(t)
	t.Setenv("FLEET_DATA_DIR", filepath.Join(work, "data"))
	noErr(t, ensureInstallPaths())
	outside := t.TempDir()
	config := write(t, filepath.Join(work, ".git", "config"), "[core]\n")
	noErr(t, os.Symlink(outside, filepath.Join(work, "out")))
	noErr(t, os.Symlink(filepath.Dir(config), filepath.Join(work, "g")))
	noErr(t, os.Link(config, filepath.Join(work, "hard")))
	for path, code := range map[string]string{
		"../x.txt": "outside-worktree", filepath.Join(outside, "y.txt"): "outside-worktree", "out/z.txt": "outside-worktree",
		".git/config": "outside-worktree", ".GIT/config": "outside-worktree", "g/config": "outside-worktree", "sub/.git/hooks/x": "outside-worktree",
		"data/update/update.json": "trusted-path", "data/x/../update/update.json": "trusted-path",
		"hard": "", "a/b.txt": "",
	} {
		for _, tool := range []string{"write", "edit"} {
			_, fail := codeFile(work, tool, M{"path": path, "text": "x", "old": "x", "new": "y"})
			if code == "" && fail != nil || code != "" && (fail == nil || !strings.Contains(enc(fail), code)) {
				t.Errorf("%s %s: %+v, want %q", tool, path, fail, code)
			}
		}
	}
	if b, _ := os.ReadFile(config); string(b) != "[core]\n" {
		t.Errorf("the Git configuration changed through a hard link: %q", b)
	}
}

func connectionNameIsNoPath(t *testing.T) {
	root := t.TempDir()
	dir, outside := filepath.Join(root, "conns"), write(t, filepath.Join(root, "outside"), "x")
	key := write(t, filepath.Join(dir, "k1", "id_ed25519"), "x")
	for _, bad := range []string{"", ".", "..", "../outside", "a/b"} {
		if removeConnection(dir, bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	if !isFile(key) || !removeConnection(dir, "k1") || isFile(key) || !isFile(outside) {
		t.Fatal("k1 not removed, or another file was")
	}
}

// A person's own servers and permissions stay in the settings of their Antigravity.
func personalAntigravitySettingsStay(t *testing.T) {
	servers := write(t, filepath.Join(t.TempDir(), "mcp_config.json"),
		`{"mcpServers":{"own":{"command":"/x/own"},"old":{"command":"/r/fleet-executor","args":["mcp","connection","old"]}},"other":1}`)
	if removed, err := antigravityServers(servers, "/r/fleet-executor", nil, []string{"fleet-postgres"}, io.Discard); err != nil || strings.Join(removed, ",") != "old" {
		t.Fatalf("removed %v: %v", removed, err)
	}
	b, err := os.ReadFile(servers)
	noErr(t, err)
	if doc := decM(string(b)); jStr(doc, "mcpServers", "own", "command") != "/x/own" || doc["other"] == nil {
		t.Errorf("servers: %s", b)
	}
	settings := write(t, filepath.Join(t.TempDir(), "settings.json"),
		`{"trustedWorkspaces":["/w"],"permissions":{"allow":["mcp(own/*)","mcp(old/*)"],"deny":["x"]}}`)
	noErr(t, antigravityAllow("antigravity", settings, []string{"fleet-postgres"}, []string{"old"}))
	b, err = os.ReadFile(settings)
	noErr(t, err)
	if got := enc(decM(string(b))); got != `{"permissions":{"allow":["mcp(own/*)","mcp(fleet-postgres/*)"],"deny":["x"]},"trustedWorkspaces":["/w"]}` {
		t.Errorf("settings: %s", got)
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
