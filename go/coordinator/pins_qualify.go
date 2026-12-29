package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/harnessrelease"
)

// Host qualification of an agent CLI proposal (docs/designs/fleet-host-updates.md, step 4). When the proposal's head
// passed offline qualification, the coordinator runs the Lab experiment pins:cli:<sha>: for every host with a ready
// account of a changed CLI, one trial per configured model on the candidate CLI (pipeline pins-qualify, example
// pins-qualify-cli: one shell call, one Fleet MCP call, a structured result file the example's check reads). The
// trials are the compatibility facts. The first trial the CLI fails is the verdict, and the trials that have not
// started end. A fault of Fleet, a host or a subscription says nothing about the CLI: its trial runs again
// (pins_trials.go). pinsPublish posts qualify-hosts and, on a pass, code-review; until the proposal lands, one line on
// the coordinator's list says why it waits (pins_proposals.go).
const (
	pinsSkippedMark     = "; skipped: " // in the experiment's goal; the published result repeats it
	pinsQualifyPipeline = "pins-qualify"
	pinsQualifyExample  = "pins-qualify-cli"
	pinsQualifyVersion  = 2 // the example's version in config/lab/examples; a changed example raises it
)

// pinsCandidate: the proposal's pins of one target, read from its head.
type pinsCandidate map[string]map[string]harnessrelease.Asset

// pinsTargetOf: the pin target a host platform runs (WSL runs linux).
func pinsTargetOf(platform string) string {
	switch platform {
	case "linux", "win32":
		return "linux-amd64"
	case "darwin":
		return "darwin-arm64"
	}
	return ""
}

// pinsVariant: one trial of the experiment, before it is a Lab variant.
type pinsVariant struct {
	Host, Harness, Model string
	Target               string // the pin target the host runs (pinsTargetOf)
	Asset                harnessrelease.Asset
}

// coverage: what a trial proves for every host of its target.
func (v pinsVariant) coverage() string { return v.Target + " " + v.Harness + " " + v.Model }

func (v pinsVariant) label() string {
	return strings.Join([]string{v.Host, v.Harness, v.Model}, " ")
}

// pinsLabelled: the host, CLI and model that a variant's label names.
func pinsLabelled(label string) (v pinsVariant) {
	v.Host, label, _ = strings.Cut(label, " ")
	v.Harness, v.Model, _ = strings.Cut(label, " ")
	return v
}

// pinsHostVariants: the trials for a proposal: every changed CLI, on every host where a ready account binds it, once per
// configured model a login there offers; placement chooses the subscription when the trial starts. current is this
// release's pins per target; models the configured models per harness.
// dropped names each host and changed CLI left without a trial because no login there offers a configured model (or the
// CLI has none configured), or because the host does not allow the CLI (refused, by host and CLI: the reason), so the
// qualification says so instead of leaving the CLI out silently.
func pinsHostVariants(accounts []accountRec, current, candidate pinsCandidate, models map[string][]string, refused map[string]string) (out []pinsVariant, dropped []pinsDrop) {
	out = []pinsVariant{}
	seen := map[string]bool{}
	empty := map[string]pinsDrop{} // host and CLI without a trial
	for _, a := range accounts {
		for _, b := range a.bindings() {
			if b.HostID == nil || deref(b.Readiness) != "ready" {
				continue
			}
			target := pinsTargetOf(deref(b.Platform))
			next, ok := candidate[target][a.Harness]
			if target == "" || !ok || current[target][a.Harness].Digest() == next.Digest() {
				continue
			}
			key := *b.HostID + " " + a.Harness
			if why := refused[key]; why != "" {
				empty[key] = pinsDrop{Host: *b.HostID, Harness: a.Harness, Why: why}
				continue
			}
			kept := 0
			for _, m := range models[a.Harness] {
				// A login that does not offer the model cannot qualify the CLI with it; an unprobed list still tries.
				if b.modelRefusal(m) != "" {
					continue
				}
				kept++
				v := pinsVariant{Host: *b.HostID, Harness: a.Harness, Model: m, Target: target, Asset: next}
				if !seen[v.label()] {
					seen[v.label()] = true
					out = append(out, v)
				}
			}
			if kept == 0 {
				why := "no configured model"
				if len(models[a.Harness]) > 0 {
					why = "login " + a.ID + " offers none of the configured models " + strings.Join(models[a.Harness], ", ")
				}
				if _, ok := empty[key]; !ok {
					empty[key] = pinsDrop{Host: *b.HostID, Harness: a.Harness, Why: why}
				}
			}
		}
	}
	for _, d := range empty {
		if !slices.ContainsFunc(out, func(v pinsVariant) bool { return v.Host == d.Host && v.Harness == d.Harness }) {
			dropped = append(dropped, d)
		}
	}
	sort.Slice(dropped, func(i, j int) bool { return dropped[i].String() < dropped[j].String() })
	sort.Slice(out, func(i, j int) bool { return out[i].label() < out[j].label() })
	return out, dropped
}

// pinsDrop: a host and changed CLI left without a trial (pinsHostVariants), and why.
type pinsDrop struct{ Host, Harness, Why string }

func (d pinsDrop) String() string { return d.Host + " " + d.Harness + " (" + d.Why + ")" }

// pinsNotAllowed: why host runs no trial of harness: the owner's host setting does not allow it; "" when it does.
func pinsNotAllowed(q *Request, host, harness string) (string, error) {
	allowed, err := unscoped(q, func() (bool, error) { return harnessAllowed(q, host, harness) })
	if err != nil || allowed {
		return "", err
	}
	return harness + " is not allowed on " + host + ", owner's host setting", nil
}

// pinsDropNames: the drops as the experiment's goal and the qualify-hosts text name them.
func pinsDropNames(dropped []pinsDrop) []string {
	out := []string{}
	for _, d := range dropped {
		out = append(out, d.String())
	}
	return out
}

// pinsUnrunnable: the failed outcome of a proposal with a changed CLI that no trial on any host can qualify: every host
// of that CLI was dropped (pinsHostVariants). A visible failure, never a silent wait or a pass with the CLI untried.
// nil when every changed CLI has a trial somewhere, or nothing changed.
func pinsUnrunnable(variants []pinsVariant, dropped []pinsDrop) *pinsQualifyState {
	untried := []string{}
	for _, d := range dropped {
		if !slices.ContainsFunc(variants, func(v pinsVariant) bool { return v.Harness == d.Harness }) {
			untried = append(untried, d.String())
		}
	}
	if len(untried) == 0 {
		return nil
	}
	return &pinsQualifyState{Done: true, Failures: []string{"no trial can run: " + strings.Join(untried, ", ")}}
}

// pinsHost: a host as host qualification sees it: its running executor, whether it polled in the last hour, and
// whether its update is stuck (held, refused or failed) rather than on its way.
type pinsHost struct {
	version     string
	live, stuck bool
}

// pinsHostsOf: every host's executor version from its last observation, whatever its update state: a host in the middle
// of an update is still a host that must run the trials.
func pinsHostsOf(rows []db.DeliveryHostsSeenRow, now time.Time) map[string]pinsHost {
	out := map[string]pinsHost{}
	for _, o := range rows {
		u, _ := decodeUpdate(json.RawMessage(o.Update))
		stuck := u.State == contract.UpdateStateHeld || u.State == contract.UpdateStateRefused || u.State == contract.UpdateStateFailed
		out[o.ID] = pinsHost{version: o.Version, live: o.Version != "" && now.UnixMilli()-int64(o.LastSeenMs) <= 3600_000, stuck: stuck}
	}
	return out
}

// pinsCannotStart: why host can start no trial of harness, by the rule that places every run (sandboxBlocks); "" when it can,
// and while its probe has had no result for less time than a trial may wait to start: that trial still waits.
func pinsCannotStart(k *dispatchContext, host, harness string, profile json.RawMessage, now time.Time) string {
	since := k.sandboxProbeSince[host]
	switch {
	case !k.sandboxBlocks(host, harness, profile):
		return ""
	case k.sandboxRefused[host]:
		return "no run can start there"
	case since > 0 && now.UnixMilli()-since >= pinsTrialStart.Milliseconds():
		return "no run can start there since " + time.UnixMilli(since).UTC().Format("2 January 15:04") + " UTC"
	}
	return ""
}

// pinsCannotStartHosts: pinsCannotStart for every trial, by host and CLI.
func pinsCannotStartHosts(q *Request, variants []pinsVariant) (map[string]string, error) {
	k, err := unscoped(q, func() (*dispatchContext, error) { return loadDispatchContext(q, q.ctx()) })
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, v := range variants {
		profile, err := os.ReadFile(filepath.Join(profilesDir(), "pins-qualify-"+v.Harness+".json"))
		if err != nil {
			return nil, err
		}
		out[v.Host+" "+v.Harness] = pinsCannotStart(k, v.Host, v.Harness, profile, time.Now())
	}
	return out, nil
}

// pinsLiveVariants keeps the trials on hosts that polled in the last hour. A host whose executor is older than since
// ignores the candidate and would run its release's CLI, so its trial would qualify the current pin: while its update is
// on its way the qualification waits for it. An offline host, one whose update is held, refused or failed, or one that
// can start no run of the CLI (blocked, by host and CLI: the reason) is skipped by name, but only when another host of
// the same target runs the same CLI and model: the qualification counts per platform (docs/designs/fleet-host-updates.md,
// step 4), and no target with a ready account goes unqualified. A combination only a skipped host could run makes it wait.
func pinsLiveVariants(variants []pinsVariant, hosts map[string]pinsHost, blocked map[string]string, since string) (out []pinsVariant, skipped []string, ready bool) {
	out = []pinsVariant{}
	var left []pinsVariant
	for _, v := range variants {
		h := hosts[v.Host]
		why := blocked[v.Host+" "+v.Harness]
		switch {
		case why != "":
			why = v.Host + " " + v.Harness + " (" + why + ")"
		case !h.live:
			why = v.Host + " (offline)"
		case olderVersion(h.version, since) && !h.stuck:
			return nil, nil, false
		case olderVersion(h.version, since):
			why = v.Host + " (executor " + h.version + " cannot run a candidate; its update is held or refused)"
		default:
			out = append(out, v)
			continue
		}
		left = append(left, v)
		if !slices.Contains(skipped, why) {
			skipped = append(skipped, why)
		}
	}
	covered := map[string]bool{}
	for _, v := range out {
		covered[v.coverage()] = true
	}
	for _, v := range left {
		if !covered[v.coverage()] {
			return nil, nil, false
		}
	}
	return out, skipped, true
}

// pinsConfiguredModels: the model ids of config/harness-models.json per harness.
func pinsConfiguredModels() (map[string][]string, error) {
	b, err := os.ReadFile(filepath.Join(configDir(), "harness-models.json"))
	if err != nil {
		return nil, err
	}
	var all map[string][]contract.HarnessModel
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for h, ms := range all {
		for _, m := range ms {
			out[h] = append(out[h], m.Id)
		}
	}
	return out, nil
}

// pinsQualifyState: what host qualification of one head says now.
type pinsQualifyState struct {
	Done     bool
	Passed   bool
	Failures []string
	// Unchecked: trials without a verdict about the CLI, and why: what stopped them is not the CLI.
	Unchecked []string
	Trials    int
	Ok        int      // trials that succeeded and passed their check
	Unscored  []string // of Failures: trials that succeeded with no pass_fail score yet (pending while the experiment runs)
	Waiting   string   // the trial that has waited too long to start, and why
	Skipped   string   // hosts left out and why: from the experiment's goal (pinsLiveVariants), and those that stopped allowing a CLI
}

// text: why a head without a pass did not pass.
func (st *pinsQualifyState) text() string {
	if len(st.Failures) > 0 {
		return pinsList(st.Failures)
	}
	return "not checked, because " + pinsList(st.Unchecked)
}

// pinsList: the first three reasons in one text.
func pinsList(reasons []string) string {
	if n := len(reasons) - 3; n > 0 {
		reasons = append(slices.Clone(reasons[:3]), fmt.Sprintf("and %d more in the Lab experiment", n))
	}
	return strings.Join(reasons, "; ")
}

// pinsTrialOutcome: the verdict of the experiment's trials: done when every variant has a terminal trial, or at the first
// one the CLI failed; passed when each succeeded and its script check passed. A trial ended by a fault that is not the
// CLI's (labRun.Fault) is no verdict: it runs again, and after its last attempt it stays unchecked. An ended trial whose
// host does not allow its CLI (labRun.NotAllowed) does not count; a CLI that no other host tries fails (pinsUnrunnable).
func pinsTrialOutcome(variants []string, runs []*labRun, scores []labScore) pinsQualifyState {
	passed, scored := map[string]bool{}, map[string]bool{}
	for _, s := range scores {
		if s.Form != "pass_fail" {
			continue
		}
		for _, id := range s.TrialIDs {
			scored[id] = true
			if rawValue(s.Value) == true {
				passed[id] = true
			}
		}
	}
	last := map[string]*labRun{}
	for _, r := range runs {
		if r.Variant != nil {
			last[*r.Variant] = r
		}
	}
	st := pinsQualifyState{Done: len(variants) > 0, Passed: len(variants) > 0, Trials: len(variants)} // no trial is never a pass
	kept, dropped := []pinsVariant{}, []pinsDrop{}
	for _, v := range variants {
		r := last[v]
		of := pinsLabelled(v)
		if r != nil && r.NotAllowed != "" {
			st.Trials--
			if d := (pinsDrop{Host: of.Host, Harness: of.Harness, Why: r.NotAllowed}); !slices.Contains(dropped, d) {
				dropped = append(dropped, d)
			}
			continue
		}
		kept = append(kept, of)
		switch {
		case r == nil || !executionEnds(r.State):
			st.Done = false
		case r.Fault != "":
			st.Passed = false
			if pinsRunsAgain(r) {
				st.Done = false
			} else {
				st.Unchecked = append(st.Unchecked, v+": "+r.Fault)
			}
		case r.State != "succeeded":
			st.Passed = false
			st.Failures = append(st.Failures, v+": "+firstString(r.Refusal, "run "+r.State))
		case !passed[r.ID]:
			st.Passed = false
			st.Failures = append(st.Failures, v+": shell, Fleet tool or result check failed")
			if !scored[r.ID] {
				st.Unscored = append(st.Unscored, st.Failures[len(st.Failures)-1])
			}
		default:
			st.Ok++
		}
	}
	st.Skipped = strings.Join(pinsDropNames(dropped), ", ")
	if untried := pinsUnrunnable(kept, dropped); untried != nil {
		st.Passed = false
		st.Failures = append(st.Failures, untried.Failures...)
	}
	if len(st.Failures) > len(st.Unscored) {
		st.Done = true
		st.Failures = slices.DeleteFunc(st.Failures, func(f string) bool { return slices.Contains(st.Unscored, f) })
	}
	if !st.Done {
		st.Passed = false
	}
	return st
}

// pinsQualifyHead runs step 4 for one proposal head: starts the experiment when there is none, reads it otherwise.
// Answers nil while it starts, then its progress. Without a live host that can run a trial, it waits; when no login offers
// a configured model of some changed CLI on any host, it answers that failure at once (pinsUnrunnable).
func pinsQualifyHead(ctx context.Context, a *App, pr ghPull, candidate pinsCandidate) (*pinsQualifyState, error) {
	group := pinsGroup + pr.Head.SHA
	// Read the experiment of this head; a GLOBAL write only when it must be created.
	state, err := pinsHeadState(ctx, a, pr.Head.SHA)
	if err != nil || state != nil {
		return state, err
	}
	err = a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if err := pinsAsOwner(q); err != nil {
			return err
		}
		if st, ok, err := pinsExperimentProgress(q, group); err != nil || ok {
			state = &st
			return err
		}
		accounts, err := accountRecs(q)
		if err != nil {
			return err
		}
		refused := map[string]string{}
		for _, a := range accounts {
			for _, b := range a.bindings() {
				if b.HostID != nil {
					if refused[*b.HostID+" "+a.Harness], err = pinsNotAllowed(q, *b.HostID, a.Harness); err != nil {
						return err
					}
				}
			}
		}
		models, err := pinsConfiguredModels()
		if err != nil {
			return err
		}
		current := pinsCandidate{}
		for _, t := range []string{"linux-amd64", "darwin-arm64"} {
			current[t], _ = harnessrelease.Read(releaseDir(), t)
		}
		seen, err := deliveryHostsSeen(q)
		if err != nil {
			return err
		}
		all, dropped := pinsHostVariants(accounts, current, candidate, models, refused)
		blocked, err := pinsCannotStartHosts(q, all)
		if err != nil {
			return err
		}
		variants, skipped, ready := pinsLiveVariants(all, pinsHostsOf(seen, time.Now()), blocked, executorRelease())
		if state = pinsUnrunnable(all, dropped); state != nil {
			return nil
		}
		if !ready || len(variants) == 0 { // a host still runs an executor without candidate runs, or no host can run a trial now
			state = &pinsQualifyState{Waiting: pinsHostWait(pr.Head.SHA, time.Now())}
			return nil
		}
		skipped = append(pinsDropNames(dropped), skipped...)
		example, err := pinsQualifyExampleID(q)
		if err != nil {
			return err
		}
		req := pinsExperimentRequest(group, pr, example, variants, skipped)
		v, err := expCreate(q, &req, false)
		if err != nil {
			return err
		}
		return expLaunch(q, v.Id)
	})
	return state, err
}

// pinsExperimentProgress: the trials of the experiment of group so far, done when they all ended or the experiment
// stopped or failed; ok when it exists (Changes shows the counts while it runs).
func pinsExperimentProgress(q *Request, group string) (pinsQualifyState, bool, error) {
	exps, err := labExperimentsList(q, nil)
	if err != nil {
		return pinsQualifyState{}, false, err
	}
	for _, e := range exps.Experiments {
		if deref(e.LabGroup) != group || pinsReleased(deref(e.StopReason)) {
			continue
		}
		runs, err := pinsTrials(q, e.Id)
		if err != nil {
			return pinsQualifyState{}, true, err
		}
		scores, err := scoresCurrent(q, e.Id)
		if err != nil {
			return pinsQualifyState{}, true, err
		}
		labels := []string{}
		for _, v := range e.Variants {
			labels = append(labels, deref(v.Label))
		}
		st := pinsTrialOutcome(labels, runs, scores)
		if len(st.Failures) == len(st.Unscored) && len(st.Unscored) > 0 { // no trial failed, but a check has no result
			if e.State == "running" || e.State == "paused" {
				st.Done = false
			} else {
				st.Failures, st.Unchecked = nil, append(st.Unchecked, st.Unscored...)
			}
		}
		if e.State == "stopped" || e.State == "failed" {
			st.Done = true
			if !st.Passed && len(st.Failures)+len(st.Unchecked) == 0 {
				st.Unchecked = []string{"the qualification was stopped: " + firstString(deref(e.StopReason), "no reason recorded")}
			}
		}
		if !st.Done {
			if st.Waiting, err = pinsTrialWaits(q, e.Id, runs); err != nil {
				return pinsQualifyState{}, true, err
			}
		}
		if _, skipped, ok := strings.Cut(deref(e.Goal), pinsSkippedMark); ok {
			st.Skipped = strings.TrimSuffix(skipped+", "+st.Skipped, ", ")
		}
		return st, true, nil
	}
	return pinsQualifyState{}, false, nil
}

// pinsExperimentRequest: the Lab experiment of one proposal head.
func pinsExperimentRequest(group string, pr ghPull, example string, variants []pinsVariant, skipped []string) contract.LabExperimentCreateRequest {
	type overrides struct {
		Host      string `json:"host"`
		Profile   string `json:"profile"`
		Model     string `json:"model"`
		Candidate struct {
			Name  string               `json:"name"`
			Asset harnessrelease.Asset `json:"asset"`
		} `json:"candidate"`
	}
	type variant struct {
		Label     string    `json:"label"`
		Overrides overrides `json:"overrides"`
	}
	vs := []variant{}
	for _, v := range variants {
		o := overrides{Host: v.Host, Profile: "pins-qualify-" + v.Harness, Model: v.Model}
		o.Candidate.Name, o.Candidate.Asset = v.Harness, v.Asset
		vs = append(vs, variant{Label: v.label(), Overrides: o})
	}
	kind := "ab"
	if len(vs) == 1 {
		kind = "single"
	}
	goal := "Qualify the agent CLI proposal " + pr.URL + " on the hosts (head " + pr.Head.SHA[:12] + ")"
	if len(skipped) > 0 {
		goal += pinsSkippedMark + strings.Join(skipped, ", ")
	}
	hypothesis := "Every changed CLI runs every configured model on every host with a ready account: one shell call, one Fleet MCP call and the result file."
	project := ciProject
	return contract.LabExperimentCreateRequest{ProjectId: &project, PipelineId: ptr(pinsQualifyPipeline), Kind: &kind,
		Gate: ptr(true), Title: ptr(pinsTitle(variants, pr.Number)), Variants: jsonBytes(vs), Examples: jsonBytes([]string{example}),
		Evaluators: json.RawMessage(`[{"kind":"script","ref":"example.checks","form":"pass_fail"}]`),
		Goal:       &goal, Hypothesis: &hypothesis, LabGroup: jsonBytes(group)}
}

// pinsQualifyExampleID: the approved example artifact, imported from config/lab/examples once.
func pinsQualifyExampleID(q *Request) (string, error) {
	approved := contract.LabExampleState("approved")
	list, err := labExamplesList(q, &approved)
	if err != nil {
		return "", err
	}
	for _, e := range list.Examples {
		if e.Name == "examples/"+exampleRef(pinsQualifyExample, pinsQualifyVersion)+".json" {
			return e.ArtifactId, nil
		}
	}
	b, err := os.ReadFile(filepath.Join(configDir(), "lab", "examples", pinsQualifyExample+".json"))
	if err != nil {
		return "", err
	}
	yes, project := true, ciProject
	r, err := labExamplesAdd(q, &contract.LabExamplesAddRequest{ProjectId: &project, Examples: jsonBytes([]json.RawMessage{b}), Approved: &yes})
	if err != nil {
		return "", err
	}
	for _, e := range r.Examples {
		var id string
		if json.Unmarshal(e["artifactId"], &id) == nil && id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("pins qualification: example %s not imported", pinsQualifyExample)
}

// pinsHostPass: step 4 for the open CLI proposals whose head passed offline qualification and has no qualify-hosts yet.
// Returns the blocking reasons and the proposal causes (of every kind) whose recovery is still unverified.
func pinsHostPass(ctx context.Context, a *App, open []ghPull) (waits map[string]string, unverified map[string]bool) {
	waits = map[string]string{}
	unverified = map[string]bool{}
	for _, pr := range open {
		kind := pinsKind(pr.Head.Ref)
		if kind == "" || !strings.EqualFold(pr.Head.Repo.FullName, githubPublicRepo) {
			continue
		}
		cause := pinsProblemCause(kind, pr.Number)
		if kind != "cli" { // while a rebuilt proposal is qualified again its body has no result: an open line stays
			if !strings.Contains(pr.Body, pinsResult) {
				unverified[cause] = true
			}
			continue
		}
		unverified[cause] = true
		if pinsWritable(pr) != nil {
			continue
		}
		statuses, err := pinsStatuses(ctx, a, pr.Head.SHA)
		if err != nil || statuses["qualify-offline"] != "success" {
			continue
		}
		if s := statuses["qualify-hosts"]; s == "success" {
			delete(unverified, cause)
			continue
		} else if s == "failure" || s == "error" { // a result is posted; its experiment still says why
			waits[pr.Head.SHA] = "the host qualification did not pass (see qualify-hosts on the pull request)"
			st, err := pinsHeadState(ctx, a, pr.Head.SHA)
			if err != nil || st == nil && s == "failure" {
				continue
			}
			if st != nil && !st.Done {
				waits[pr.Head.SHA] = firstString(st.Waiting, "its check runs again on the hosts")
				continue
			}
			if st != nil && !st.Passed {
				waits[pr.Head.SHA] = pinsVerdictText(st)
			}
			// "error" is no verdict: a trial that ran again and gave one is posted below, and a head without an
			// experiment (pinsReleased) gets a new one.
			if s == "failure" || st != nil && !st.Passed && len(st.Failures) == 0 {
				continue
			}
			delete(waits, pr.Head.SHA)
		}
		candidate, err := pinsCandidateAt(ctx, a, pr.Head.SHA)
		if err != nil {
			log.Printf("pins qualification %s: candidate: %v", pr.URL, err)
			continue
		}
		// The review of the diff (its code-review status): the proposal changes only its kind's pin file; every pin in it
		// is from its vendor's origin with a well-formed digest (pinsCandidateAt). Findings fail it before any trial.
		files, err := pinsFiles(ctx, a, pr.Number)
		if err != nil {
			log.Printf("pins qualification %s: files: %v", pr.URL, err)
			continue
		}
		if findings := pinsReview(files, "cli"); len(findings) > 0 {
			waits[pr.Head.SHA] = "the review of its diff failed: " + strings.Join(findings, "; ")
			if err := pinsPublish(ctx, a, pr, "failure", "review: "+strings.Join(findings, "; "), pr.URL+"/files"); err != nil {
				waits[pr.Head.SHA] += "; could not record the result on the pull request: " + err.Error()
			}
			continue
		}
		st, err := pinsQualifyHead(ctx, a, pr, candidate)
		if err != nil {
			log.Printf("pins qualification %s: %v", pr.URL, err)
		}
		if err != nil || st == nil {
			continue
		}
		if !st.Done {
			if st.Waiting != "" {
				waits[pr.Head.SHA] = st.Waiting
			}
			continue
		}
		if st.Trials == 0 && len(st.Failures) == 0 {
			continue
		}
		state, desc := "success", fmt.Sprintf("%d trials passed on the hosts", st.Trials)
		if !st.Passed {
			// GitHub's "error" is a check that gave no verdict, "failure" one that did.
			state, desc = "error", st.text()
			if len(st.Failures) > 0 {
				state = "failure"
			}
			waits[pr.Head.SHA] = pinsVerdictText(st)
		}
		if st.Skipped != "" {
			desc += "; skipped " + st.Skipped
		}
		if err := pinsPublish(ctx, a, pr, state, desc, "https://fleet.ufobe.com/lab"); err != nil {
			waits[pr.Head.SHA] = strings.TrimPrefix(waits[pr.Head.SHA]+"; could not record the result on the pull request: "+err.Error(), "; ")
		}
	}
	return waits, unverified
}

// pinsVerdictText: a verdict that is no pass, as the coordinator's line names it.
func pinsVerdictText(st *pinsQualifyState) string {
	if len(st.Failures) > 0 {
		return "it failed on the hosts: " + st.text()
	}
	return "the hosts could not check it: " + pinsList(st.Unchecked)
}

// pinsHeadState: the experiment of a head as it stands; nil when there is none.
func pinsHeadState(ctx context.Context, a *App, sha string) (state *pinsQualifyState, err error) {
	err = a.store.Read(ctx, nil, func(q *Request) error {
		if err := pinsAsOwner(q); err != nil {
			return err
		}
		st, ok, err := pinsExperimentProgress(q, pinsGroup+sha)
		if ok {
			state = &st
		}
		return err
	})
	return state, err
}

// pinsAsOwner: the owner approved the procedure (2026-11-26); the experiment is requested and read in their name.
// Fleet starts and ends it, so the name is borrowed for the rest of the request.
func pinsAsOwner(q *Request) error {
	owner := q.peopleSnapshot().person(ownerEmail(q))
	if owner == nil {
		return fmt.Errorf("pins qualification: no owner")
	}
	borrowsPerson(q)
	q.person = owner
	return nil
}

// pinsFile: one changed file of a pull request.
type pinsFile struct {
	Filename string `json:"filename"`
	Status   string `json:"status"`
}

// pinsFiles: the files a pull request changes (keyless or keyed read of the public repository).
func pinsFiles(ctx context.Context, a *App, number int64) ([]pinsFile, error) {
	b, _, err := githubRead(ctx, a, ciProject, "pull_files", map[string]string{"owner": ciOwner, "repo": ciRepo, "number": fmt.Sprint(number)})
	if err != nil {
		return nil, err
	}
	var files []pinsFile
	return files, json.Unmarshal(b, &files)
}

// pinsReview: the findings of a proposal's diff: it may change exactly its kind's pin file, nothing else.
func pinsReview(files []pinsFile, kind string) []string {
	k, ok := harnessrelease.KindNamed(kind)
	if !ok {
		return []string{"unknown kind " + kind}
	}
	want := "config/" + k.File
	findings := []string{}
	for _, f := range files {
		if f.Filename != want || f.Status != "modified" {
			findings = append(findings, fmt.Sprintf("%s %s: a %s proposal changes only %s", f.Status, f.Filename, kind, want))
		}
	}
	if len(files) == 0 {
		findings = append(findings, "no change to "+want)
	}
	return findings
}

// pinsStatuses: the latest state per context of a commit (keyless or keyed read of the public repository).
func pinsStatuses(ctx context.Context, a *App, sha string) (map[string]string, error) {
	b, _, err := githubRead(ctx, a, ciProject, "commit_status", map[string]string{"owner": ciOwner, "repo": ciRepo, "ref": sha})
	if err != nil {
		return nil, err
	}
	var r struct {
		Statuses []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, s := range r.Statuses { // newest first
		if _, ok := out[s.Context]; !ok {
			out[s.Context] = s.State
		}
	}
	return out, nil
}

// pinsCandidateAt: the CLI pins at a commit of the public repository, every target validated as a candidate.
func pinsCandidateAt(ctx context.Context, a *App, sha string) (pinsCandidate, error) {
	b, _, err := githubRead(ctx, a, ciProject, "file_at", map[string]string{"owner": ciOwner, "repo": ciRepo, "path": "config/" + harnessrelease.CLIs.File, "ref": sha})
	if err != nil {
		return nil, err
	}
	return pinsCandidateOf(b, sha)
}

// pinsFileOf: the file in a file_at reply. The keyed read answers the raw file; the keyless one the contents object
// with the file in base64.
func pinsFileOf(b []byte) ([]byte, error) {
	var wrapped struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if json.Unmarshal(b, &wrapped) == nil && wrapped.Encoding == "base64" {
		return base64.StdEncoding.DecodeString(strings.ReplaceAll(wrapped.Content, "\n", ""))
	}
	return b, nil
}

// pinsCandidateOf: the CLI pins in a file_at reply, every target validated as a candidate.
func pinsCandidateOf(b []byte, sha string) (pinsCandidate, error) {
	b, err := pinsFileOf(b)
	if err != nil {
		return nil, err
	}
	var m struct {
		Targets pinsCandidate `json:"targets"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if len(m.Targets) == 0 {
		return nil, fmt.Errorf("no CLI pins at %s", sha)
	}
	out := pinsCandidate{}
	for target, assets := range m.Targets {
		out[target] = map[string]harnessrelease.Asset{}
		for name, asset := range assets {
			if !slices.Contains(harnessrelease.CLIs.Names, name) {
				return nil, fmt.Errorf("unknown CLI %s", name)
			}
			c, err := harnessrelease.CLIs.Candidate(name, asset)
			if err != nil {
				return nil, err
			}
			out[target][name] = c
		}
	}
	return out, nil
}

// pinsTitle: the experiment's human name, "antigravity 1.5.18 pin · PR #1175" (Lab shows it instead of its group).
func pinsTitle(variants []pinsVariant, pr int64) string {
	seen, names := map[string]bool{}, []string{}
	tools := map[string]bool{}
	for _, v := range variants {
		n := v.Harness + " " + v.Asset.Version
		tools[v.Harness] = true
		if !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	sort.Strings(names)
	noun := " pin"
	if len(tools) > 1 {
		noun = " pins"
	}
	t := strings.Join(names, ", ") + noun
	if pr > 0 {
		t += fmt.Sprintf(" · PR #%d", pr)
	}
	return t
}
