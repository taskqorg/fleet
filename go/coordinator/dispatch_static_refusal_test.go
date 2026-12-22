package main

import (
	"strings"
	"testing"
)

// Replay of T-FLT-1139's route decisions: owner-mac was overloaded while pds18-native and windows refused the
// work with path-missing (the brief named a file that only owner-mac has).
func TestHostRefusalDetailNamesEveryHost(t *testing.T) {
	missing := func(host string) *candidate {
		return &candidate{Host: host, Skipped: "The task names /x, which " + host + " does not have", Cause: "host:" + host + ":path-missing"}
	}
	cs := []*candidate{
		{Host: "owner-mac", Skipped: "owner-mac is overloaded", Cause: "host:owner-mac:overloaded"},
		missing("pds18-native"), missing("windows"),
	}
	detail := hostRefusalDetail(cs, cs[0].Skipped)
	for _, want := range []string{"owner-mac: owner-mac is overloaded", "pds18-native: The task names /x", "windows: The task names /x"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("the stall detail omits %q: %q", want, detail)
		}
	}
	if staticRefusal(cs) {
		t.Fatal("a run with an overloaded host is a transient wait, not a static refusal")
	}
}

func TestStaticRefusalIgnoresExcludedRoutesAndAvoidance(t *testing.T) {
	missing := &candidate{Host: "a", Skipped: "no file", Cause: "host:a:path-missing"}
	excluded := &candidate{Host: "b", Skipped: "excluded", Cause: "placement:only:host"}
	workspace := &candidate{Host: "c", Skipped: "lacks workspace-key-v1", Cause: "host:c:workspace-version"}
	avoided := &candidate{Host: "d", Skipped: "avoided", Cause: "host:d:avoided"}
	if !staticRefusal([]*candidate{missing, excluded}) || !staticRefusal([]*candidate{workspace}) {
		t.Fatal("excluded routes must not hide a static refusal, and workspace-version is static")
	}
	if !staticRefusal([]*candidate{avoided, missing}) {
		t.Fatal("an avoided host must not keep a statically refused run waiting")
	}
	harness := &candidate{Host: "e", Skipped: "codex is not allowed on host e", Cause: "placement:e:codex"}
	review := &candidate{Host: "f", Skipped: "no review harness", Cause: "host:f:review-harness"}
	if !staticRefusal([]*candidate{harness, missing}) {
		t.Fatalf("a host harness policy exclusion must not count as an eligible route (%v)", harness.Cause)
	}
	if !staticRefusal([]*candidate{review}) {
		t.Fatalf("a lost review harness is a static refusal (%v)", review.Cause)
	}
	holder := &candidate{Host: "g", Skipped: "login belongs to another director", Cause: "host:g:holder"}
	if !staticRefusal([]*candidate{holder, missing}) {
		t.Fatalf("an eligibility refusal must not count as an eligible route (%v)", holder.Cause)
	}
	if staticRefusal([]*candidate{excluded}) || staticRefusal([]*candidate{avoided}) {
		t.Fatal("no eligible route, or a retry avoiding its only host, is not a static refusal")
	}
}

func TestStaticRefusal(t *testing.T) {
	missing := &candidate{Host: "a", Skipped: "no file", Cause: "host:a:path-missing"}
	roots := &candidate{Host: "b", Skipped: "outside roots", Cause: "host:b:roots:x"}
	busy := &candidate{Host: "d", Skipped: "busy", Cause: "host:d:overloaded"}
	free := &candidate{Host: "e"}
	for name, tc := range map[string]struct {
		cs   []*candidate
		want bool
	}{
		"none":              {nil, false},
		"path-missing only": {[]*candidate{missing, missing}, true},
		"path and roots":    {[]*candidate{missing, roots}, true},
		"transient mixed":   {[]*candidate{missing, busy}, false},
		"a free candidate":  {[]*candidate{missing, free}, false},
	} {
		if got := staticRefusal(tc.cs); got != tc.want {
			t.Errorf("%s: staticRefusal = %v, want %v", name, got, tc.want)
		}
	}
	cs := []*candidate{missing, roots}
	limit := staticRefusalLimit.Milliseconds()
	if staticRefusalExpired(cs, 1000, 1000+limit-1) || !staticRefusalExpired(cs, 1000, 1000+limit) || staticRefusalExpired(cs, 0, 10*limit) {
		t.Fatal("a statically refused run must end as blocked exactly at the bounded time")
	}
	if staticRefusalExpired([]*candidate{missing, busy}, 0, 10*limit) {
		t.Fatal("a transient refusal must keep waiting however long")
	}
}
