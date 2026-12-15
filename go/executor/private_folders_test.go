package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPrivateFoldersCoverOwnerFolders(t *testing.T) {
	got := privateFoldersFor("/Users/o")
	for _, want := range []string{"/Users/o/Desktop", "/Users/o/Documents", "/Users/o/Downloads", "/Users/o/Pictures",
		"/Users/o/Music", "/Users/o/Movies", "/Users/o/Library/Photos", "/Volumes"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %s in %q", want, got)
		}
	}
}

func TestGitignoreEscapeEveryMetacharacter(t *testing.T) {
	for in, want := range map[string]string{
		`/Users/a[b]`: `/Users/a\[b\]`, `/Users/a*`: `/Users/a\*`, `/Users/a?`: `/Users/a\?`, `/Users/a\b`: `/Users/a\\b`,
		`/Users/a!b`: `/Users/a\!b`, `/Users/a#b`: `/Users/a\#b`, `/Users/plain`: `/Users/plain`,
		` /Users/x `: `\ /Users/x\ `, `/Users/a b`: `/Users/a b`, `/Users/[*?\!#]`: `/Users/\[\*\?\\\!\#\]`,
	} {
		if got := gitignoreEscape(in); got != want {
			t.Errorf("gitignoreEscape(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClaudePrivateSettingsDenyReadAndEdit(t *testing.T) {
	var s struct {
		Permissions struct{ Deny []string } `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(claudePrivateSettings(privateFoldersFor("/Users/o[1]#"))), &s); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`Read(//Users/o\[1\]\#/Documents/**)`, `Edit(//Users/o\[1\]\#/Desktop/**)`, `Read(//Volumes/**)`} {
		if !slices.Contains(s.Permissions.Deny, want) {
			t.Errorf("missing %s in %q", want, s.Permissions.Deny)
		}
	}
}

func TestPrivateDenyReachesEverySandboxProfile(t *testing.T) {
	folders := []string{"/Users/o/Documents", `/Users/o/a"b`}
	deny := privateDenyProfile(folders)
	if !strings.Contains(deny, `(deny file* (subpath "/Users/o/Documents"))`) || !strings.Contains(deny, `a\"b`) {
		t.Errorf("deny profile %q", deny)
	}
	sh := darwinShellProfileDeny([]string{"/w"}, nil, nil, nil, true, folders)
	if !strings.HasSuffix(sh, deny) { // last rule wins: nothing allows the folders after the deny
		t.Errorf("shell profile does not end with the deny: %q", sh)
	}
	if got := darwinShellProfileDeny(nil, nil, nil, nil, false, nil); strings.Contains(got, "deny file*") {
		t.Errorf("no folders, still a deny: %q", got)
	}
}

func TestCodexPrivateConfigNonePerFolder(t *testing.T) {
	got := codexPrivateConfig([]string{"/Users/o/Documents"})
	want := []string{"-c", `default_permissions="fleet-private"`, "-c", `permissions.fleet-private.filesystem."/Users/o/Documents"="none"`}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	if codexPrivateConfig(nil) != nil {
		t.Error("config without folders")
	}
}

func TestWorkerRulesForbidHomeWideSearchForEveryHarness(t *testing.T) {
	for _, h := range []string{"claude", "codex", "antigravity"} {
		runtime, _ := prepareInstructions(h, M{"agentConfig": M{"instructions": "base"}}, "", attemptContext{}, nil)
		text := profileInstructions(runtime["agentConfig"])
		for _, want := range []string{"find /", "find ~", "directly", "missing"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s instructions lack %q", h, want)
			}
		}
	}
}

func TestPrivateShellScriptWrapsBashAndSkipsOwnMCP(t *testing.T) {
	got := privateShellScript("/d/it's.sb", "/bin/fleet-exec")
	for _, want := range []string{`*/bin/fleet-exec mcp *) exec /bin/bash -c "$*"`, `exec /usr/bin/sandbox-exec -f '/d/it'\''s.sb' /bin/bash -c "$*"`} {
		if !strings.Contains(got, want) {
			t.Errorf("script lacks %s:\n%s", want, got)
		}
	}
}

func TestCodexPrivateFoldersReplaceLegacySelectors(t *testing.T) {
	old := codexPrivate
	codexPrivate = func() []string { return []string{"/Users/o/Documents"} }
	defer func() { codexPrivate = old }()
	for name, profile := range map[string]string{
		"write":    `{"model":"m","text":"t"}`,
		"roots":    `{"model":"m","writableRoots":["/c"],"text":"t"}`,
		"readonly": `{"model":"m","readOnly":true,"text":"t"}`,
		"full":     `{"model":"m","agentConfig":{"settings":{"sandbox":false}},"text":"t"}`,
	} {
		s := &codexSession{root: "/w", profile: j(profile), nextID: 100}
		r, _, _, _ := s.Receive(j(`{"id":1,"result":{}}`))
		if jAt(r[1], "params", "sandbox") != nil {
			t.Errorf("%s: thread start still sends the sandbox selector", name)
		}
		if jAt(r[1], "params", "config", "sandbox_mode") == nil || jAt(r[1], "params", "config", "default_permissions") != "fleet-private" ||
			jAt(r[1], "params", "config", "permissions", "fleet-private", "filesystem", "/Users/o/Documents") != "none" {
			t.Errorf("%s: thread config lacks mode or profile: %v", name, r[1])
		}
		if jAt(s.turnRequest(), "params", "sandboxPolicy") != nil {
			t.Errorf("%s: turn still sends sandboxPolicy", name)
		}
	}
}

func TestHostPathsUnderListsHomesAndVisibleChildren(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"home/u/proj", "home/u/.cache", "home/u/Documents", "home/v"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h := filepath.Join(root, "home")
	got := hostPathsUnder([]string{h, filepath.Join(root, "missing")}, []string{filepath.Join(h, "u", "Documents")})
	want := []string{filepath.Join(h, "u"), filepath.Join(h, "u", "proj"), filepath.Join(h, "v")}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
