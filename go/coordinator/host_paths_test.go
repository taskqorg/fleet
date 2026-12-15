package main

import (
	"slices"
	"testing"
)

func TestTaskNamedPathsSeparators(t *testing.T) {
	for _, sep := range []string{" ", "\t", "\n", "\r\n", "\r", "\v", "\f", "\u1680", "\u202f", "\u205f", "\u0085", "\u00a0", "\u2003", "\u2028", "\u2029", "\u3000",
		"\u200b", "\u200c", "\u200d", "\u2060", "\ufeff", "\u180e", "\u2009"} {
		got := taskNamedPaths("see /home/a/b" + sep + "and" + sep + "/Users/x/y." + sep + `C:\data\f.csv,` + sep + "D:/z;")
		want := []string{"/home/a/b", "/Users/x/y", `C:\data\f.csv`, "D:/z"}
		if !slices.Equal(got, want) {
			t.Errorf("separator %q: got %q, want %q", sep, got, want)
		}
	}
}

func TestTaskNamedPathsWrappedAndIgnored(t *testing.T) {
	got := taskNamedPaths("`/root/x`, (/root) \"/home/u/f\"! /homework /tmp/a /Usersx C: relative/home/a")
	want := []string{"/root/x", "/root", "/home/u/f"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHostPathSkipPlatformPairsBothOrders(t *testing.T) {
	named := map[string]string{"linux": "/home/u/a", "darwin": "/Users/u/a", "win32": `C:\a`}
	for pa, a := range named {
		for pb, b := range named {
			for _, order := range [][]string{{a, b}, {b, a}} {
				paths := taskNamedPaths(order[0] + " " + order[1])
				for host := range named {
					_, skipped := hostPathSkip(paths, nil, host, nil)
					want := host != pa || host != pb
					if skipped != want {
						t.Errorf("%q on %s: skipped=%v, want %v", paths, host, skipped, want)
					}
				}
			}
		}
	}
}

func TestHostPathSkipAttachments(t *testing.T) {
	paths := taskNamedPaths("read /home/u/data.csv")
	if _, bad := hostPathSkip(paths, []string{"other.png"}, "darwin", nil); !bad {
		t.Error("an unrelated attachment waived the path")
	}
	if _, bad := hostPathSkip(paths, []string{"data.csv"}, "darwin", nil); bad {
		t.Error("the shipped file did not waive the path")
	}
	if _, bad := hostPathSkip(paths, nil, "", nil); !bad {
		t.Error("an unknown platform was placed")
	}
}

func TestHostPathSkipOneAttachmentWaivesOnePath(t *testing.T) {
	paths := taskNamedPaths("/home/a/r.csv /home/b/r.csv")
	if _, bad := hostPathSkip(paths, []string{"r.csv"}, "darwin", nil); !bad {
		t.Error("one attachment waived two paths")
	}
	if _, bad := hostPathSkip(paths, []string{"r.csv", "r.csv"}, "darwin", nil); bad {
		t.Error("two attachments did not waive two paths")
	}
}

func TestHostPathSkipObservedPaths(t *testing.T) {
	paths := taskNamedPaths("open /home/fleet-agent/cbz-admin-parity-reference/sub/x.txt")
	onlyHere := []string{"/home/fleet-agent", "/home/fleet-agent/cbz-admin-parity-reference"}
	other := []string{"/home/fleet-agent", "/home/fleet-agent/else"}
	if _, bad := hostPathSkip(paths, nil, "linux", onlyHere); bad {
		t.Error("the host that has the folder was skipped")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", other); !bad {
		t.Error("a Linux host without the folder was placed")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", nil); bad {
		t.Error("a host with no observation is unknown and must pass")
	}
	if _, bad := hostPathSkip(paths, []string{"x.txt"}, "linux", other); bad {
		t.Error("the shipped file did not waive the missing path")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/", "/home/fleet-agent/*"}); bad {
		t.Error("a home whose children were unreadable refused a child")
	}
	if _, bad := hostPathSkip(taskNamedPaths("/home/u/.config/s.json"), nil, "linux", []string{"/", "/home/u", "/home/u/.config"}); bad {
		t.Error("a hidden child that exists was refused")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/", "/home/*"}); bad {
		t.Error("an unreadable /home refused a path below it")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/"}); !bad {
		t.Error("an empty observation admitted a path it did not list")
	}
	if _, bad := hostPathSkip(taskNamedPaths("/root/a/b"), nil, "linux", []string{"/root", "/root/a"}); bad {
		t.Error("/root/a is present")
	}
}

// Requirement: the tokenizer finds a named path in every form a task text writes it (T-FLT-1088, security review).
func TestTaskNamedPathsForms(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"see “/Users/o/a b/report.csv” now", "/Users/o/a b/report.csv"},
		{"see „/home/u/x“", "/home/u/x"},
		{"see ‘/home/u/x’", "/home/u/x"},
		{"voir «/Users/o/Mes docs/f.txt»", "/Users/o/Mes docs/f.txt"},
		{"voir « /Users/o/f.txt »", "/Users/o/f.txt"},
		{"見て「/Users/o/写真/a.png」", "/Users/o/写真/a.png"},
		{"[report](/Users/o/r.md)", "/Users/o/r.md"},
		{"[/Users/o/r.md](https://example.test/r)", "/Users/o/r.md"},
		{"path=/home/u/data.csv", "/home/u/data.csv"},
		{"--input=/root/in.json,", "/root/in.json"},
		{"open file:///Users/o/a%20b/c.txt.", "/Users/o/a b/c.txt"},
		{"open FILE://localhost/home/u/x?raw=1", "/home/u/x"},
		{"open file:///C:/data/x.csv", "C:/data/x.csv"},
		{"after\u200b/home/u/zw", "/home/u/zw"},
		{"after\u00a0/home/u/nbsp", "/home/u/nbsp"},
		{"ends /home/u/x…", "/home/u/x"},
		{"ends /Users/o/y。", "/Users/o/y"},
		{"ends /Users/o/y、next", "/Users/o/y"},
		{"\"/Users/o/With Space/f\"", "/Users/o/With Space/f"},
		{"'/home/u/it is'", "/home/u/it is"},
		{"`C:\\Program Files\\x`", `C:\Program Files\x`},
		{"(/root)", "/root"},
		{"open /users/o/r.csv", "/users/o/r.csv"},
		{"open /USERS/o/r.csv", "/USERS/o/r.csv"},
		{"keeps /home/u/a_b-c/~#%@", "/home/u/a_b-c/~#%@"},
	} {
		if got := taskNamedPaths(tc.text); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%q: got %q, want %q", tc.text, got, tc.want)
		}
	}
	for _, text := range []string{"/rooted /homework /Users", "relative/home/a", "https://example.test/home/u", "x/Users/o", "notfile:///home/u"} {
		if got := taskNamedPaths(text); len(got) != 0 {
			t.Errorf("%q: got %q, want none", text, got)
		}
	}
	// An unclosed quote falls back to the separator.
	if got := taskNamedPaths("“/home/u/a b"); !slices.Equal(got, []string{"/home/u/a"}) {
		t.Errorf("unclosed quote: %q", got)
	}
}

func TestHostPathSkipUsersAnyCase(t *testing.T) {
	paths := taskNamedPaths("read /users/O/proj/x and /USERS/o/proj/y")
	if len(paths) != 2 {
		t.Fatalf("paths %q", paths)
	}
	if _, bad := hostPathSkip(paths, nil, "darwin", []string{"/", "/Users/o", "/Users/o/proj"}); bad {
		t.Error("a macOS host with the folder refused a lowercase /users path")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", nil); !bad {
		t.Error("a lowercase /users path was placed on Linux")
	}
	if _, bad := hostPathSkip(taskNamedPaths("/home/U/x"), nil, "linux", []string{"/", "/home/u", "/home/u/x"}); !bad {
		t.Error("Linux paths matched in another case")
	}
}
