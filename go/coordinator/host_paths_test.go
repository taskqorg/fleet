package main

import (
	"slices"
	"testing"
)

func TestTaskNamedPathsSeparators(t *testing.T) {
	for _, sep := range []string{" ", "\t", "\n", "\r\n", "\r", "\v", "\f", "\u1680", "\u202f", "\u205f", "\u0085", "\u00a0", "\u2003", "\u2028", "\u2029", "\u3000"} {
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
