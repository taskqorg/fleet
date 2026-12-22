package main

// T-FLT-1142 (FLT-114 A01): placement remainder of the superseded #2300 — bounded static refusals, portable home
// pressure, full refusal detail and excluded-host naming.

import (
	"testing"
)

func TestStaticPlacementRefusals(t *testing.T) {
	missing := &candidate{Host: "pds18-native", Cause: "host:pds18-native:path-missing", Skipped: "missing path"}
	mac := &candidate{Host: "owner-mac", Cause: "host:owner-mac:roots:repo", Skipped: "missing root"}
	for _, tc := range []struct {
		name       string
		candidates []*candidate
		want       bool
	}{
		{"all paths", []*candidate{missing, mac}, true},
		{"busy alternate", []*candidate{missing, {Host: "owner-mac", Cause: "host:owner-mac:overloaded", Skipped: "busy"}}, false},
		{"browser wait", []*candidate{missing, {Host: "owner-mac", Cause: "host:owner-mac:tool:browser", Skipped: "browser unavailable"}}, false},
		{"eligible alternative", []*candidate{missing, {Host: "owner-mac"}}, false},
		{"no host", nil, false},
		{"excluded host beside a static refusal", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "Project placement excludes owner-b"}, missing}, true},
		{"only excluded hosts", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "Project placement excludes owner-b"}}, false},
		{"excluded subscription beside a static refusal", []*candidate{{Host: "owner-b", Cause: "placement:only:subscription", Skipped: "Project placement excludes this subscription"}, missing}, true},
		{"zero-share kind keeps its share wait", []*candidate{{Host: "pds18-native", Cause: "host:pds18-native:path-missing", Skipped: "missing path", shareless: true}}, false},
		{"excluded zero-share route beside a static refusal", []*candidate{{Host: "owner-b", Cause: "placement:only:host", Skipped: "excluded", shareless: true}, missing}, true},
		{"start access", []*candidate{{Host: "old", Cause: "host:old:start-access", Skipped: "old lacks start-access-v1"}}, true},
		{"workspace key", []*candidate{{Host: "old", Cause: "host:old:workspace-version", Skipped: "old lacks workspace-key-v1"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := staticPlacementRefusals(tc.candidates); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
