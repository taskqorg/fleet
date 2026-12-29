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

	// Where the CLI's write probe has had no result for a while, a trial goes on read-only, and only after a trial with
	// write access on another host of its platform.
	now := time.Now()
	for name, c := range map[string]struct {
		state  contract.ReadinessProbeState
		detail string
		ago    time.Duration
		caps   []string
		reads  bool
	}{
		"no result, still measuring":     {contract.ReadinessProbeStateNotMeasured, "no answer", time.Hour, nil, true},
		"no result after half an hour":   {contract.ReadinessProbeStateUnknown, "no answer", time.Hour, nil, true},
		"a probe that a restart began":   {contract.ReadinessProbeStateNotMeasured, "", time.Minute, nil, false},
		"a failed probe":                 {contract.ReadinessProbeStateFailed, "no write", time.Hour, nil, false},
		"a used-up quota":                {contract.ReadinessProbeStateUnknown, contract.AntigravityQuotaStop, time.Hour, nil, false},
		"a host where writing runs work": {contract.ReadinessProbeStatePassed, "", time.Hour, []string{string(contract.CapabilityAntigravitySandboxWriteV1)}, false},
	} {
		o := hostSeen{Capabilities: c.caps, AntigravitySandboxProbeCurrent: true,
			AntigravitySandboxProbe: &contract.AntigravitySandboxProbe{State: &c.state, Detail: &c.detail, Since: ptr(now.Add(-c.ago).UnixMilli())}}
		if got := pinsOnlyReads(o, "antigravity", now); got != c.reads || pinsOnlyReads(o, "codex", now) {
			t.Errorf("%s: read-only %v, want %v, and never for codex", name, got, c.reads)
		}
	}
	of := func(id, state, asset, access string) *labRun {
		r := run(id, state)
		r.run = &runRecord{Overrides: pipelineOverrides{Candidate: json.RawMessage(asset), Model: json.RawMessage(`"m"`), Access: access}}
		return r
	}
	waits := of("h1", "failed", "linux", "")
	for _, c := range []struct {
		other  *labRun
		proven bool
	}{
		{of("h2", "succeeded", "linux", ""), true},
		{of("h2", "running", "linux", ""), false},
		{of("h2", "succeeded", "darwin", ""), false},
		{of("h2", "succeeded", "linux", "read"), false},
	} {
		if got := pinsWriteProven(waits, map[string]*labRun{"h1": waits, "h2": c.other}); got != c.proven {
			t.Errorf("beside %s %+v: writing proven %v, want %v", c.other.State, c.other.run.Overrides, got, c.proven)
		}
	}
	reads := of("h1", "succeeded", "linux", "read")
	if st := pinsTrialOutcome([]string{"h1"}, []*labRun{reads}, []labScore{score("h1", "true")}); !st.Passed || len(st.ReadOnly) != 1 {
		t.Errorf("a read-only trial is not named: %+v", st)
	}
	var o pipelineOverrides
	if err := json.Unmarshal(jsonBytes(pinsReadOnly(&labVariant{Overrides: map[string]string{"host": "h1"}}).Overrides), &o); err != nil || o.Access != "read" || o.host() != "h1" || o.Prompt == nil {
		t.Errorf("a read-only variant: %+v, %v", o, err)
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
