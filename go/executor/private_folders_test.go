package main

import (
	"encoding/json"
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
