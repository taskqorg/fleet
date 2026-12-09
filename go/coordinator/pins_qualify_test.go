package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fleet/harnessrelease"
)

// TestPinsHostVariants: one trial per changed CLI, host with a ready binding and configured model; unchanged CLIs,
// unready bindings, unknown platforms and models a login's probed list lacks run nothing; WSL (win32) runs the linux pin.
// A host and changed CLI left with no model is named, never dropped silently.
func TestPinsHostVariants(t *testing.T) {
	asset := func(d string) harnessrelease.Asset { return harnessrelease.Asset{Version: "1.0.0", SHA256: d} }
	current := pinsCandidate{"linux-amd64": {"codex": asset("a"), "claude": asset("c")}, "darwin-arm64": {"codex": asset("a")}}
	candidate := pinsCandidate{"linux-amd64": {"codex": asset("b"), "claude": asset("c")}, "darwin-arm64": {"codex": asset("b")}}
	binding := func(host, platform, readiness string) json.RawMessage {
		return jsonBytes(map[string]string{"hostId": host, "platform": platform, "readiness": readiness})
	}
	accounts := []accountRec{
		{ID: "x", Harness: "codex", accountPayload: accountPayload{Bindings: []json.RawMessage{binding("pds18", "linux", "ready"), binding("mac", "darwin", "ready"), binding("off", "linux", "needs-login")}}},
		{ID: "y", Harness: "codex", accountPayload: accountPayload{Bindings: []json.RawMessage{binding("pds18", "linux", "ready"), binding("win", "win32", "ready")}}},
		{ID: "w", Harness: "codex", accountPayload: accountPayload{Bindings: []json.RawMessage{[]byte(`{"hostId":"lim","platform":"linux","readiness":"ready","models":["m1"]}`)}}},
		{ID: "z", Harness: "claude", accountPayload: accountPayload{Bindings: []json.RawMessage{binding("pds18", "linux", "ready")}}},
		{ID: "n", Harness: "codex", accountPayload: accountPayload{Bindings: []json.RawMessage{[]byte(`{"hostId":"none","platform":"linux","readiness":"ready","models":["m9"]}`)}}},
		// pds18 also has a login that offers nothing configured: the other login's trials cover the host, so it is not named.
		{ID: "v", Harness: "codex", accountPayload: accountPayload{Bindings: []json.RawMessage{[]byte(`{"hostId":"pds18","platform":"linux","readiness":"ready","models":["m9"]}`)}}},
	}
	vs, dropped := pinsHostVariants(accounts, current, candidate, map[string][]string{"codex": {"m1", "m2"}, "claude": {"s"}})
	labels := []string{}
	for _, v := range vs {
		labels = append(labels, v.label())
	}
	want := []string{"lim codex m1", "mac codex m1", "mac codex m2", "pds18 codex m1", "pds18 codex m2", "win codex m1", "win codex m2"}
	if string(jsonBytes(labels)) != string(jsonBytes(want)) || vs[3].Account != "x" || vs[3].Asset.SHA256 != "b" {
		t.Fatalf("%v %+v", labels, vs)
	}
	if want := []string{"none codex (login n offers none of the configured models m1, m2)"}; !slices.Equal(pinsDropNames(dropped), want) {
		t.Fatalf("dropped %q, want %q", dropped, want)
	}
	if vs, dropped := pinsHostVariants(accounts[:3], current, candidate, map[string][]string{}); len(vs) != 0 ||
		!slices.Equal(pinsDropNames(dropped), []string{"lim codex (no configured model)", "mac codex (no configured model)", "pds18 codex (no configured model)", "win codex (no configured model)"}) {
		t.Fatalf("a CLI without configured models: %v %q", vs, dropped)
	} else if st := pinsUnrunnable(vs, dropped); st == nil || !st.Done || st.Passed ||
		!slices.Equal(st.Failures, []string{"no trial can run: " + strings.Join(pinsDropNames(dropped), ", ")}) {
		t.Fatalf("no trial left must fail visibly: %+v", st)
	}
	if pinsUnrunnable(vs, dropped) != nil || pinsUnrunnable(nil, nil) != nil {
		t.Fatal("a proposal whose changed CLIs all have trials, or with nothing changed, failed")
	}

	// Two changed CLIs, one with no trial on any host: the proposal fails naming that CLI, even though the other runs.
	both := pinsCandidate{"linux-amd64": {"codex": asset("b"), "claude": asset("d")}, "darwin-arm64": {"codex": asset("a")}}
	two := []accountRec{
		{ID: "x", Harness: "codex", accountPayload: accountPayload{Bindings: []json.RawMessage{binding("pds18", "linux", "ready")}}},
		{ID: "z", Harness: "claude", accountPayload: accountPayload{Bindings: []json.RawMessage{[]byte(`{"hostId":"pds18","platform":"linux","readiness":"ready","models":["other"]}`)}}},
	}
	vs2, dropped2 := pinsHostVariants(two, current, both, map[string][]string{"codex": {"m1"}, "claude": {"s"}})
	if len(vs2) != 1 || vs2[0].label() != "pds18 codex m1" {
		t.Fatalf("the trialable CLI lost its trial: %+v", vs2)
	}
	if st := pinsUnrunnable(vs2, dropped2); st == nil || !st.Done || st.Passed ||
		!slices.Equal(st.Failures, []string{"no trial can run: pds18 claude (login z offers none of the configured models s)"}) {
		t.Fatalf("a changed CLI with no trial anywhere must fail the proposal: %+v", st)
	}
}

// TestPinsTrialOutcome: done when every variant has a terminal trial; passed only when each succeeded and its check passed.
func TestPinsTrialOutcome(t *testing.T) {
	v := func(s string) *string { return &s }
	runs := []*labRun{{ID: "1", Variant: v("a"), State: "succeeded"}, {ID: "2", Variant: v("b"), State: "succeeded"}}
	pass := []labScore{{Form: "pass_fail", Value: json.RawMessage("true"), TrialIDs: []string{"1"}}, {Form: "pass_fail", Value: json.RawMessage("true"), TrialIDs: []string{"2"}}}
	if st := pinsTrialOutcome([]string{"a", "b"}, runs, pass); !st.Done || !st.Passed {
		t.Fatalf("%+v", st)
	}
	if st := pinsTrialOutcome([]string{"a", "b", "c"}, runs, pass); st.Done || st.Passed {
		t.Fatalf("missing trial: %+v", st)
	}
	if st := pinsTrialOutcome([]string{"a", "b"}, runs, pass[:1]); !st.Done || st.Passed || len(st.Failures) != 1 {
		t.Fatalf("failed check: %+v", st)
	}
	runs[0].State = "failed"
	if st := pinsTrialOutcome([]string{"a", "b"}, runs, pass); !st.Done || st.Passed {
		t.Fatalf("failed run: %+v", st)
	}
}

// TestPinsLiveVariants: trials go to hosts that polled lately, whatever their update state. An older executor makes
// the qualification wait while its update is on its way. A held or offline host is skipped only when another host of
// its target runs the same CLI and model; otherwise the qualification waits.
func TestPinsLiveVariants(t *testing.T) {
	linux := func(host string) pinsVariant {
		return pinsVariant{Host: host, Harness: "codex", Model: "m", Target: "linux-amd64"}
	}
	mac := pinsVariant{Host: "mac", Harness: "codex", Model: "m", Target: "darwin-arm64"}
	vs := []pinsVariant{linux("pds18"), linux("win"), mac}
	hosts := map[string]pinsHost{"pds18": {version: "1.261125.227", live: true}, "win": {version: "1.261125.230", live: true}, "mac": {version: "1.261125.230", live: true}}
	if got, skipped, ready := pinsLiveVariants(vs, hosts, "1.261125.227"); !ready || len(got) != 3 || len(skipped) != 0 {
		t.Fatalf("%v %v %v", got, skipped, ready)
	}
	hosts["pds18"] = pinsHost{version: "1.261125.155", live: true}
	if _, _, ready := pinsLiveVariants(vs, hosts, "1.261125.227"); ready {
		t.Fatal("an updating older executor would run its own CLI")
	}
	hosts["pds18"] = pinsHost{version: "1.261125.155", live: true, stuck: true}
	if got, skipped, ready := pinsLiveVariants(vs, hosts, "1.261125.227"); !ready || len(got) != 2 || len(skipped) != 1 {
		t.Fatalf("held linux host covered by another linux host: %v %v %v", got, skipped, ready)
	}
	delete(hosts, "mac") // offline: the only darwin host
	if _, _, ready := pinsLiveVariants(vs, hosts, "1.261125.227"); ready {
		t.Fatal("darwin went unqualified")
	}
}

// TestPinsCandidateOf: the pins read raw (keyed) and as the keyless contents object with base64 both parse; an empty
// file is an error, never an empty candidate that would run no trial.
func TestPinsCandidateOf(t *testing.T) {
	raw := `{"enabled":true,"targets":{"linux-amd64":{"codex":{"version":"0.172.0","url":"https://github.com/openai/codex/releases/download/rust-v0.172.0/c.tar.gz","sha256":"` + strings.Repeat("a", 64) + `","entry":"bin/codex"}}}}`
	for name, b := range map[string]string{
		"raw":      raw,
		"contents": `{"encoding":"base64","content":"` + base64.StdEncoding.EncodeToString([]byte(raw))[:40] + `\n` + base64.StdEncoding.EncodeToString([]byte(raw))[40:] + `"}`,
	} {
		c, err := pinsCandidateOf([]byte(b), "x")
		if err != nil || c["linux-amd64"]["codex"].Version != "0.172.0" {
			t.Fatalf("%s: %v %v", name, c, err)
		}
	}
	if _, err := pinsCandidateOf([]byte(`{"targets":{}}`), "x"); err == nil {
		t.Fatal("empty pins parsed")
	}
}

// TestPinsNoTrialNoPass: an experiment without trials is never done and never passed.
func TestPinsNoTrialNoPass(t *testing.T) {
	if st := pinsTrialOutcome(nil, nil, nil); st.Done || st.Passed {
		t.Fatalf("%+v", st)
	}
}

// TestPinsReview: a CLI proposal may change only config/harness-pins.json.
func TestPinsReview(t *testing.T) {
	if f := pinsReview([]pinsFile{{"config/harness-pins.json", "modified"}}, "cli"); len(f) != 0 {
		t.Fatal(f)
	}
	for name, files := range map[string][]pinsFile{
		"extra file": {{"config/harness-pins.json", "modified"}, {"go/x.go", "added"}},
		"other kind": {{"config/tool-pins.json", "modified"}},
		"removed":    {{"config/harness-pins.json", "removed"}},
		"empty":      nil,
	} {
		if f := pinsReview(files, "cli"); len(f) == 0 {
			t.Errorf("%s: no finding", name)
		}
	}
}

// TestPinsQualifyExampleCheck: the example's check passes on the real answer (the shell's own rev of the string and an
// execution id) and fails on a wrong one, so a trial fails only for its CLI, never for the check.
func TestPinsQualifyExampleCheck(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "config", "lab", "examples", pinsQualifyExample+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var ex struct {
		Version int64 `json:"version"`
		Checks  []struct {
			Run string `json:"run"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(b, &ex); err != nil || len(ex.Checks) != 1 || ex.Version != pinsQualifyVersion {
		t.Fatalf("%v %+v", err, ex)
	}
	rev, err := osexec.Command("sh", "-c", "printf %s fleet-qualify | rev").Output()
	if err != nil {
		t.Skip("no rev here: ", err)
	}
	for answer, pass := range map[string]bool{string(rev): true, "yfilauq-steelf": false} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "qualify.json"), jsonBytes(map[string]string{"reversed": answer, "executionId": "4b57a3be-64d0-424c"}), 0o644)
		cmd := osexec.Command("sh", "-c", ex.Checks[0].Run)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); (err == nil) != pass {
			t.Fatalf("answer %q: pass=%v want %v: %s", answer, err == nil, pass, out)
		}
	}
}
