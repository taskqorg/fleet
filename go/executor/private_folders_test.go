package main

import (
	"strings"
	"testing"
)

func TestTCCDenyProfile(t *testing.T) {
	rules := tccDenyRules(tccFolders("/Users/owner"))
	for _, d := range []string{"Desktop", "Documents", "Downloads", "Pictures", "Music", "Movies", "Library/Photos", "Library/Mobile Documents"} {
		if !strings.Contains(rules, `(deny file-read* file-write* (subpath "/Users/owner/`+d+`"))`) {
			t.Errorf("no deny for %s: %s", d, rules)
		}
	}
	if !strings.Contains(rules, `(subpath "/Volumes")`) {
		t.Error("network volumes are not denied")
	}
	// the code shell profile ends with the denies, so no earlier allow wins
	t.Setenv("HOME", "/Users/owner")
	if p := darwinShellProfile(nil, nil, nil, nil, false); !strings.Contains(p, "/Users/owner/Documents") || !strings.HasSuffix(p, tccDenyRules(tccFolders(tccHomes()...))) {
		t.Error("shell profile lacks the TCC denies at its end")
	}
}

func TestHarnessSandboxArgv(t *testing.T) {
	t.Setenv("HOME", "/Users/owner")
	path, args := harnessSandboxArgv("darwin", "claude", "/bin/claude", []string{"claude", "-p"})
	if path != "/usr/bin/sandbox-exec" || args[1] != "-p" || !strings.Contains(args[2], "/Users/owner/Documents") ||
		args[3] != "/bin/claude" || args[4] != "-p" || !strings.HasPrefix(args[2], "(version 1)(allow default)") {
		t.Errorf("claude on mac: %s %q", path, args)
	}
	for _, c := range [][2]string{{"linux", "claude"}, {"darwin", "codex"}} {
		if p, a := harnessSandboxArgv(c[0], c[1], "/bin/x", []string{"x"}); p != "/bin/x" || len(a) != 1 {
			t.Errorf("%v must stay unwrapped", c)
		}
	}
}

func TestClaudeTCCDenies(t *testing.T) {
	got := strings.Join(claudeTCCDenies(tccFolders("/Users/owner")), ",")
	for _, w := range []string{"Read(//Users/owner/Documents/**)", "Edit(//Users/owner/Desktop/**)", "Read(//Volumes/**)"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %s in %s", w, got)
		}
	}
	if g := claudeTCCDenies([]string{"/Users/alex[work]/Documents"})[0]; g != `Read(//Users/alex\[work\]/Documents/**)` {
		t.Error(g)
	}
	if p := tccOnlyProfile(); !strings.HasPrefix(p, "(version 1)(allow default)(deny file-read*") {
		t.Error(p)
	}
}
