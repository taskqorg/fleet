package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/harnessrelease"
)

// Requirement: an automatic update of an agent CLI or tool merges only as one changed pin file, after a passed trial on
// every host, on a Fleet proposal branch. Risk: runs on all hosts fail, or code that nobody reviewed reaches main.
func TestPinProposal(t *testing.T) {
	const pinFile = "config/harness-pins.json"
	for _, c := range []struct {
		name  string
		files []pinsFile
		ok    bool
	}{
		{"its pin file", []pinsFile{{pinFile, "modified"}}, true},
		{"another file beside it", []pinsFile{{pinFile, "modified"}, {"go/x.go", "added"}}, false},
		{"another kind's pin file", []pinsFile{{"config/tool-pins.json", "modified"}}, false},
		{"pin file removed", []pinsFile{{pinFile, "removed"}}, false},
		{"no change", nil, false},
	} {
		if findings := pinsReview(c.files, "cli"); (len(findings) == 0) != c.ok {
			t.Errorf("%s: findings %v, want ok %v", c.name, findings, c.ok)
		}
	}

	// Another managed pnpm downloads the pinned one first, which an executor's check of its pnpm store may not do.
	manifest, err := os.ReadFile("../../package.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"linux-amd64", "darwin-arm64"} {
		tools, err := harnessrelease.Tools.Read("../..", target)
		if err != nil {
			t.Fatal(err)
		}
		if want := `"packageManager": "pnpm@` + tools["pnpm"].Version + `"`; !strings.Contains(string(manifest), want) {
			t.Errorf("%s: package.json lacks %s: move pnpm in config/tool-pins.json with it", target, want)
		}
	}

	run := func(id, state string) *labRun { return &labRun{ID: id, Variant: ptr(id), State: state} }
	score := func(id, value string) labScore {
		return labScore{Form: "pass_fail", Value: json.RawMessage(value), TrialIDs: []string{id}}
	}
	faulted := func(id string, attempt int64) *labRun {
		r := run(id, "failed")
		r.Cell, r.Fault = &labCell{Variant: id, Attempt: attempt}, "did not start: no host"
		return r
	}
	const here, there = "h1 antigravity m", "h2 antigravity m"
	notAllowed := run(here, "failed")
	notAllowed.NotAllowed = "antigravity is not allowed on h1, owner's host setting"
	for _, c := range []struct {
		name         string
		variants     []string
		runs         []*labRun
		scores       []labScore
		done, passed bool
	}{
		{"every host passed", []string{"a", "b"}, []*labRun{run("a", "succeeded"), run("b", "succeeded")}, []labScore{score("a", "true"), score("b", "true")}, true, true},
		{"a host without a trial", []string{"a", "b"}, []*labRun{run("a", "succeeded")}, []labScore{score("a", "true")}, false, false},
		{"a check failed", []string{"a"}, []*labRun{run("a", "succeeded")}, []labScore{score("a", "false")}, true, false},
		{"no check", []string{"a"}, []*labRun{run("a", "succeeded")}, nil, true, false},
		{"the run failed", []string{"a"}, []*labRun{run("a", "failed")}, []labScore{score("a", "true")}, true, false},
		{"the first failure decides", []string{"a", "b"}, []*labRun{run("a", "failed"), run("b", "preparing")}, nil, true, false},
		{"a fault runs again", []string{"a"}, []*labRun{faulted("a", 0)}, nil, false, false},
		{"a cancelled trial stays unchecked", []string{"a"}, []*labRun{{Variant: ptr("a"), State: "cancelled", Fault: "stopped"}}, nil, true, false},
		{"the last attempt faulted", []string{"a"}, []*labRun{faulted("a", pinsTrialAttempts-1)}, nil, true, false},
		{"no trial at all", nil, nil, nil, false, false},
		{"a host that does not allow the CLI", []string{here, there}, []*labRun{notAllowed, run(there, "succeeded")}, []labScore{score(there, "true")}, true, true},
		{"another host still tries the CLI", []string{here, there}, []*labRun{notAllowed, run(there, "preparing")}, nil, false, false},
		{"no other host tries the CLI", []string{here, "h1 codex m"}, []*labRun{notAllowed, run("h1 codex m", "succeeded")}, []labScore{score("h1 codex m", "true")}, true, false},
	} {
		if st := pinsTrialOutcome(c.variants, c.runs, c.scores); st.Done != c.done || st.Passed != c.passed {
			t.Errorf("%s: %+v, want done %v, passed %v", c.name, st, c.done, c.passed)
		} else if len(c.runs) > 0 && c.runs[0] == notAllowed && (st.Trials != 1 || !strings.Contains(st.Skipped, notAllowed.NotAllowed)) {
			t.Errorf("%s: %+v does not name the host left out", c.name, st)
		}
	}

	// A host that can start no run of a CLI is left out by name, and only while another host proves the same CLI and model
	// on its platform; a probe that just began to measure leaves nobody out.
	now, writes := time.Now(), json.RawMessage(`{"settings":{"mode":"accept-edits","sandbox":true}}`)
	k := &dispatchContext{caps: map[string][]string{"works": {string(contract.CapabilityAntigravitySandboxWriteV1)}},
		sandboxRefused: map[string]bool{"failed": true}, sandboxProbeSince: map[string]int64{
			"works": 1, "never": now.Add(-pinsTrialStart).UnixMilli(), "measuring": now.Add(-time.Minute).UnixMilli()}}
	for host, want := range map[string]bool{"works": false, "failed": true, "never": true, "measuring": false, "quota used up": false} {
		if why := pinsCannotStart(k, host, "antigravity", writes, now); (why != "") != want {
			t.Errorf("%s: %q, want left out %v", host, why, want)
		}
	}
	trial := func(host, harness string) pinsVariant {
		return pinsVariant{Host: host, Harness: harness, Model: "m", Target: "linux-amd64"}
	}
	hosts := map[string]pinsHost{"h1": {version: "1.1.1", live: true}, "h2": {version: "1.1.1", live: true}}
	blocked := map[string]string{"h1 antigravity": "no run can start there"}
	out, skipped, ready := pinsLiveVariants([]pinsVariant{trial("h1", "antigravity"), trial("h1", "codex"), trial("h2", "antigravity")}, hosts, blocked, "1.1.1")
	if !ready || len(out) != 2 || strings.Join(skipped, ", ") != "h1 antigravity (no run can start there)" {
		t.Errorf("a blocked host holds the others or is not named: %v, %v, ready %v", out, skipped, ready)
	}
	if _, _, ready := pinsLiveVariants([]pinsVariant{trial("h1", "antigravity"), trial("h2", "codex")}, hosts, blocked, "1.1.1"); ready {
		t.Error("a CLI that no host of the platform can run is qualified")
	}

	// Only what a trial proves refuses its CLI; an unknown text never does (#2627, first review).
	const staging = "preparation failed: executor error before the harness started: harness candidate codex 1.2.3: "
	for _, c := range []struct {
		problem string
		refused bool
	}{
		{staging + "harness-checksum: got a, expected b", true},
		{staging + `harness-version: codex --version: <nil> "codex 1.2.2"`, true},
		{staging + `harness-version: codex --version: exit status 1 "missing library"`, true},
		{staging + `harness-version: codex --version: signal: killed ""`, false},
		{staging + "harness-archive: executable bin/codex is missing", true},
		{staging + "harness-archive: write /var/lib/fleet/codex: no space left on device", false},
		{staging + "connection reset", false},
		{"harness exited 2: For more information, try '--help'.", true},
		{"harness exited 1: error: unknown option '--strict-mcp-config'", true},
		{"harness protocol failed: native protocol request failed: -32602", true},
		{"harness protocol failed: native protocol request failed: -32603", false},
		{"harness exited 137", false},
		{"harness exited 1", false},
		{"unknown:abandoned", false},
		{"turn.failed: other: workspace routing discovery timed out", false},
		{"turn.failed: serverOverloaded: try again later", false},
		{"turn.failed: internalServerError: unknown option", false},
		{"turn.failed: responseStreamDisconnected: stream closed", false},
		{"harness result error: API Error: 529 Overloaded", false},
		{"harness result error: API Error: 500 Internal server error", false},
		{"harness result error: Unable to connect to API (ENOTFOUND)", false},
		{"harness result error: You've hit your limit · resets 3pm", false},
		{"harness result error: Credit balance is too low", false},
		{"harness exited 2: panic at quota.go:17", false},
		{"a text that nobody has seen before", false},
	} {
		refusal, fault := pinsRunEnd(db.PinsTrialAgentsRow{State: "failed", Started: true, Problem: c.problem})
		if (refusal != "") != c.refused || (fault == "") != c.refused {
			t.Errorf("%q: refusal %q, fault %q, want refused %v", c.problem, refusal, fault, c.refused)
		}
	}
	if refusal, fault := pinsRunEnd(db.PinsTrialAgentsRow{State: "succeeded", Started: true}); refusal != "" || fault == "" {
		t.Errorf("a trial that Fleet did not finish refuses the CLI: %q", refusal)
	}

	var calls []string
	old := pinsGatewayCall
	pinsGatewayCall = func(_ context.Context, _ *App, tool string, args any) contract.CallLine {
		calls = append(calls, tool+" "+string(jsonBytes(args)))
		return contract.CallLine{Outcome: contract.CallOutcomeOk}
	}
	t.Cleanup(func() { pinsGatewayCall = old })
	pr := func(repo, head, base string) ghPull {
		p := ghPull{URL: "u", NodeID: "n", Head: ghPullHead{Ref: head, SHA: strings.Repeat("a", 40)}, Base: ghPullHead{Ref: base}}
		p.Head.Repo.FullName = repo
		return p
	}
	for _, p := range []ghPull{pr(githubPublicRepo, "feature", "main"), pr(githubPublicRepo, "automation/cli-pins/x", "main"),
		pr(githubPublicRepo, "automation/cli-pins", "release"), pr("someone/fleet", "automation/cli-pins", "main")} {
		if err := pinsPublish(t.Context(), nil, p, "success", "ok", ""); err == nil || len(calls) != 0 {
			t.Errorf("%s %s to %s: a passing status was written: %v", p.Head.Repo.FullName, p.Head.Ref, p.Base.Ref, calls)
		}
	}
	proposal := pr(githubPublicRepo, "automation/cli-pins", "main")
	for body, want := range map[string]string{
		"<!-- fleet-pins-qualification:no-runner 2 macOS -->":                                     "",
		"Offline qualification is running\n\n<!-- fleet-pins-qualification:no-runner 3 macOS -->": "no macOS runner in 3 daily runs",
		pinsFailed + "\n" + pinsSummary + "\n- cli/codex broke":                                   "cli/codex broke",
	} {
		proposal.Body = body
		if got := pinsProblems([]ghPull{proposal}, nil); (len(got) == 1) != (want != "") || want != "" && !strings.Contains(got[0].Text, want) {
			t.Errorf("body %q: %+v, want a line with %q", body, got, want)
		}
	}
	tool := pr(githubPublicRepo, "automation/tool-pins", "main")
	tool.Body = pinsPassed
	for hours, want := range map[time.Duration]int{23: 0, 25: 1} {
		tool.CreatedAt = time.Now().Add(-hours * time.Hour).Format(time.RFC3339)
		if got := pinsProblems([]ghPull{tool}, nil); len(got) != want {
			t.Errorf("a tool proposal that passed offline, open for %d hours: %+v, want %d lines", hours, got, want)
		}
	}
	for body, stays := range map[string]bool{pinsPassed: false, "Offline qualification is running": true} {
		tool.Body = body
		if _, unverified := pinsHostPass(t.Context(), nil, []ghPull{tool}); unverified[pinsProblemCause("tool", tool.Number)] != stays {
			t.Errorf("tool body %q: %v, want an open line to stay: %v", body, unverified, stays)
		}
	}
	if err := pinsPublish(t.Context(), nil, proposal, "failure", "failed", ""); err != nil || len(calls) != 1 || !strings.Contains(calls[0], `"state":"failure"`) {
		t.Errorf("failed trial: %v %v", err, calls)
	}
	calls = nil
	if err := pinsPublish(t.Context(), nil, proposal, "success", "ok", ""); err != nil || len(calls) != 2 || !strings.Contains(calls[1], `"context":"code-review"`) {
		t.Errorf("passed trial: %v %v", err, calls)
	}
}
