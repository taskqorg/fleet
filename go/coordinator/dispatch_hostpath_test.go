package main

import "testing"

func TestHostPathPlacement(t *testing.T) {
	for _, c := range []struct {
		name, text, host string
		shipped, refused bool
	}{
		{"linux path on mac", "compare with /home/fleet-agent/cbz-admin-parity-reference", "darwin", false, true},
		{"linux path on linux", "compare with /home/fleet-agent/cbz-admin-parity-reference", "linux", false, false},
		{"linux path on windows", "see `/home/fleet-agent/x`", "win32", false, true},
		{"shipped inputs", "compare with /home/fleet-agent/x/y", "darwin", true, false},
		{"mac path on linux", "open /Users/alex/Documents/a.txt.", "linux", false, true},
		{"windows path on mac", `use C:\data\ref`, "darwin", false, true},
		{"root path", "(/root/x)", "darwin", false, true},
		{"no path", "fix the bug in go/executor", "darwin", false, false},
		{"url is no path", "https://example.com/home/x/y", "darwin", false, false},
		{"relative path", "see docs/home/x", "darwin", false, false},
	} {
		if got := hostPathRefused(c.text, c.shipped, c.host); got != c.refused {
			t.Errorf("%s: refused=%v, want %v", c.name, got, c.refused)
		}
	}
}
