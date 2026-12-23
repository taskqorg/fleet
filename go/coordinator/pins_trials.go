package main

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The life of a host qualification's trials (docs/designs/fleet-host-updates.md, step 4): which end is no verdict about
// the CLI, when such a trial runs again, and when the trials that have not started end.
const (
	pinsTrialAttempts = 3             // runs of one trial before it stays unchecked
	pinsTrialRetry    = time.Hour     // between two of them
	pinsTrialStart    = 6 * time.Hour // to start, before the wait counts as a fault: three attempts fit in the day between two proposals

	pinsTrialWaitStop = "pins-trial-not-started"
	pinsTrialEndStop  = "pins-qualification-ended"
)

// pinsTrial: a run of a host qualification.
func pinsTrial(e *dispatchExecution) bool {
	p, ok := profileOf(e.AgentConfig)
	return ok && deref(e.ExperimentID) != "" && strings.HasPrefix(p.ID, pinsQualifyPipeline+"-")
}

// pinsBadPayload: the host refused the proposed CLI itself while it staged it (fleet-update stage-candidate): its
// digest, archive or --version. Any other failure there (a download, a busy host) may pass.
var pinsBadPayload = regexp.MustCompile(`harness candidate .*harness-(manifest|checksum|archive|version)`)

// pinsQuotaRefusal: the provider's own words for a used-up quota or a rate limit, which reach a run as its turn's error.
var pinsQuotaRefusal = regexp.MustCompile(`(?i)\b(usage|session|weekly|monthly|hourly|rate|spend|spending|5-hour)[ _-]limit|quota|too many requests|resource_exhausted`)

// pinsRunFault: why the end of a trial's agent run says nothing about the CLI, "" when it does. A run that did not start
// never used the CLI, unless the CLI itself was refused. One that did is Fleet's or the provider's fault when Fleet lost
// or stopped it, or when the login or its quota refused it.
func pinsRunFault(a db.PinsTrialAgentsRow) string {
	why := firstString(a.Error, a.Problem, a.WaitDetail, "no reason recorded")
	switch {
	case a.State == "succeeded":
		return ""
	case pinsBadPayload.MatchString(a.Problem + " " + a.Error):
		return ""
	case !a.Started:
		return "did not start: " + why
	case a.State == "cancelled":
		return "stopped: " + why
	case accountAuthFailureCause(a.Problem) != "", pinsQuotaRefusal.MatchString(a.Problem + " " + a.Error):
		return why
	}
	if f := contract.PlainCause(a.Problem, ""); f != nil {
		switch f.Cause {
		case "abandoned", "interrupted", "stopped", "draining", "unreported", "unregistered", "key", "budget", "run-budget",
			"provider-limit", "provider-down", "host-login", "preparation",
			"process_closed_no_receipt", "process_closed_host_offline", "process_closed_host_missing":
			return why
		}
	}
	return ""
}

// pinsTrials: the trials of experiment id; those of a host qualification carry their fault (labRun.Fault).
func pinsTrials(q *Request, id string) ([]*labRun, error) {
	runs, err := expRuns(q, id)
	if err != nil {
		return nil, err
	}
	trials := expTrials(runs)
	if !slices.ContainsFunc(trials, func(t *labRun) bool { return t.run.PipelineID == pinsQualifyPipeline }) {
		return trials, nil
	}
	agents, err := q.db().PinsTrialAgents(q.ctx(), id)
	if err != nil {
		return nil, err
	}
	for _, t := range trials {
		if !t.terminal() || t.State == "succeeded" {
			continue
		}
		t.Fault = "did not start"
		for _, a := range agents {
			if a.RunID == t.ID {
				t.Fault = pinsRunFault(a)
				if a.Started && a.AutomaticStop == nativeInactivity && t.cell().Attempt+1 >= pinsTrialAttempts {
					t.Fault = "" // silent in every attempt: the CLI hangs
				}
			}
		}
	}
	return trials, nil
}

// pinsRunsAgain: a trial's fault leaves it another attempt. A trial that a person cancelled stays unchecked.
func pinsRunsAgain(t *labRun) bool {
	return t.Fault != "" && t.State != "cancelled" && t.cell().Attempt+1 < pinsTrialAttempts
}

// pinsUnstarted: the agent runs of the live trials that no host has started.
func pinsUnstarted(q *Request, id string) ([]db.PinsTrialAgentsRow, error) {
	agents, err := q.db().PinsTrialAgents(q.ctx(), id)
	return slices.DeleteFunc(agents, func(a db.PinsTrialAgentsRow) bool { return a.State != "preparing" || a.Started }), err
}

// pinsTrialWaits: the first trial that has waited to start for as long as a Problem may stay without anyone, and why; ""
// when there is none. A trial between two attempts waits too.
func pinsTrialWaits(q *Request, id string, trials []*labRun) (string, error) {
	agents, err := pinsUnstarted(q, id)
	if err != nil {
		return "", err
	}
	label := func(run string) string {
		for _, t := range trials {
			if t.ID == run {
				return deref(t.Variant)
			}
		}
		return "a trial"
	}
	for _, a := range agents {
		if nowMs()-a.CreatedAt >= problemOwnerLimit.Milliseconds() {
			return "its check on " + label(a.RunID) + " cannot start: " + firstString(a.WaitDetail, "no host has taken it"), nil
		}
	}
	_, last := expLatest(trials)
	for _, t := range trials {
		if last[t.cell().key()] == t && pinsRunsAgain(t) {
			return "its check on " + deref(t.Variant) + " runs again after a fault that is not the CLI's: " + t.Fault, nil
		}
	}
	return "", nil
}

// pinsEndUnstarted cancels the trials of experiment id that no host has started; a running one finishes.
func pinsEndUnstarted(q *Request, id, reason string) error {
	agents, err := pinsUnstarted(q, id)
	if err != nil {
		return err
	}
	for _, a := range agents {
		if err := pinsCancelTrial(q, a.ID, pinsTrialEndStop, reason); err != nil {
			return err
		}
	}
	return nil
}

// pinsCancelTrial cancels an unstarted agent run: code on the run, the reason in its audit record.
func pinsCancelTrial(q *Request, id, code, reason string) error {
	if err := cancelUnhandedStart(q, id, code); err != nil {
		return err
	}
	// A start that a host already took is not cancelled here.
	if run, err := executionMaybe(q, id); err != nil || run == nil || run.State != "cancelled" {
		return err
	}
	return audit(q, "execution:"+id, "pins-qualify", nil, code, auditExtra{ProjectID: ptr(ciProject), Reason: reason})
}

// pinsEnd ends the experiment id without its unstarted trials; the reason stays on both records. The caller holds GLOBAL
// and the experiment's lock.
func pinsEnd(q *Request, id, reason string) error {
	if _, err := experimentTransition(q, id, experimentEvent{To: "stopped", From: []string{"running", "paused"}, StopReason: &reason}); err != nil {
		return err
	}
	return pinsEndUnstarted(q, id, reason)
}

// pinsTrialsStep moves the trials of a running host qualification (labRecord): the first one the CLI failed ends the
// experiment, a start that waits too long ends as a fault, and a faulted trial runs again. It reports whether every trial
// has its last run, so the experiment may complete.
func pinsTrialsStep(q *Request, exp *labExperiment, scores []labScore, now time.Time) (bool, error) {
	trials, err := pinsTrials(q, exp.ID)
	if err != nil {
		return false, err
	}
	labels := []string{}
	for _, v := range exp.Variants {
		labels = append(labels, v.Label)
	}
	st := pinsTrialOutcome(labels, trials, scores)
	for _, f := range st.Failures {
		if !slices.Contains(st.Unscored, f) {
			return false, pinsEnd(q, exp.ID, "verdict: "+f)
		}
	}
	agents, err := pinsUnstarted(q, exp.ID)
	if err != nil {
		return false, err
	}
	for _, a := range agents {
		if now.UnixMilli()-a.CreatedAt < pinsTrialStart.Milliseconds() {
			continue
		}
		if err := pinsCancelTrial(q, a.ID, pinsTrialWaitStop, fmt.Sprintf("not started for %v: %s", pinsTrialStart, a.WaitDetail)); err != nil {
			return false, err
		}
	}
	ended := len(agents) == 0
	_, last := expLatest(trials)
	for _, t := range last {
		c := t.cell()
		if !pinsRunsAgain(t) {
			continue
		}
		ended = false
		var finished int64
		_ = json.Unmarshal(t.FinishedAt, &finished)
		if now.UnixMilli()-finished < pinsTrialRetry.Milliseconds() {
			continue
		}
		pin, variant := exp.pin(c.Example), exp.variant(c.Variant)
		if pin == nil || variant == nil {
			return false, fmt.Errorf("pins qualification %s: trial %s has no example or variant", exp.ID, t.ID)
		}
		if _, err := expLaunchTrial(q, exp, pin, pinsOpenAccount(variant), c.Repeat, c.Attempt+1); err != nil {
			return false, err
		}
	}
	return ended, nil
}

// pinsOpenAccount: the variant without the subscription that experiments fixed at their creation before 2026-12-23.
func pinsOpenAccount(v *labVariant) *labVariant {
	o, err := openObject(jsonBytes(v.Overrides))
	if err != nil || o["account"] == nil {
		return v
	}
	delete(o, "account")
	out := *v
	out.Overrides = o
	return &out
}

// pinsEndStale ends the experiments of heads that no open proposal has: a newer head replaced them, or the pull request
// was merged or closed. It also cancels what an ended experiment left without a start. The open list holds the 100 newest pull requests; a full one cannot prove that one is closed.
func pinsEndStale(ctx context.Context, a *App, open []ghPull) error {
	head := ""
	for _, pr := range open {
		if pinsKind(pr.Head.Ref) == "cli" && pinsWritable(pr) == nil {
			head = pr.Head.SHA
		}
	}
	var running []db.PinsRunningRow
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		return unscopedNoVal(q, func() (err error) {
			running, err = q.db().PinsRunning(q.ctx(), pinsQualifyPipeline)
			return err
		})
	}); err != nil {
		return err
	}
	for _, e := range running {
		sha, ok := strings.CutPrefix(e.LabGroup, "pins:cli:")
		if !ok || !e.Stopped && (sha == head || head == "" && len(open) >= 100) {
			continue
		}
		reason := "the pull request was merged or closed"
		if head != "" {
			reason = "superseded by head " + head[:12]
		}
		if err := a.store.Write(ctx, nil, []string{GLOBAL, "experiment:" + e.ID}, func(q *Request) error {
			if err := pinsAsOwner(q); err != nil {
				return err
			}
			if e.Stopped {
				return pinsEndUnstarted(q, e.ID, e.StopReason)
			}
			return pinsEnd(q, e.ID, reason)
		}); err != nil {
			return err
		}
	}
	return nil
}

var pinsHostWaits sync.Map // head SHA: when this process first saw that no host can run its trials

// pinsHostWait: the text of a head that no host can qualify now, once that lasted as long as a trial's wait may.
func pinsHostWait(sha string, now time.Time) string {
	since, _ := pinsHostWaits.LoadOrStore(sha, now)
	if now.Sub(since.(time.Time)) < problemOwnerLimit {
		return ""
	}
	return "no online host with a current executor can run its check"
}
