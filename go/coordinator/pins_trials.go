package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
)

// The life of a host qualification's trials (docs/designs/fleet-host-updates.md, step 4): which end is no verdict about
// the CLI, when such a trial runs again, and when the trials that have not started end.
const (
	pinsTrialAttempts = 3             // runs of one trial before it stays unchecked
	pinsTrialRetry    = time.Hour     // between two of them
	pinsTrialStart    = 6 * time.Hour // to start, before the wait counts as a fault: three attempts fit in the day between two proposals

	pinsGroup        = "pins:cli:" // and the head's SHA: the Lab group of a proposal's qualification
	pinsVerdictStop  = "verdict: "
	pinsReplacedStop = "superseded by head "
	pinsClosedStop   = "the pull request was merged or closed"

	pinsTrialWaitStop = "pins-trial-not-started"
	pinsTrialEndStop  = "pins-qualification-ended"
)

// pinsTrial: a run of a host qualification.
func pinsTrial(e *dispatchExecution) bool {
	p, ok := profileOf(e.AgentConfig)
	return ok && deref(e.ExperimentID) != "" && strings.HasPrefix(p.ID, pinsQualifyPipeline+"-")
}

// pinsProposalTrial: a trial that belongs to a proposal, whose line on the coordinator's list says why it waits.
func pinsProposalTrial(q *Request, e *dispatchExecution) (bool, error) {
	if !pinsTrial(e) {
		return false, nil
	}
	exp, err := unscoped(q, func() (*labExperiment, error) { return expRow(q, *e.ExperimentID) })
	return err == nil && strings.HasPrefix(deref(exp.LabGroup), pinsGroup), err
}

// pinsRefusals: how a trial that did not run to its end proves that its CLI is at fault. Every other end is a fault that
// is not the CLI's, also with a text that nobody has seen before: a wrong fault costs two more attempts, a wrong
// refusal holds a good update until the next head.
var pinsRefusals = []*regexp.Regexp{
	// The host refused the payload while it staged it (fleet-update stage-candidate): its digest, the archive itself
	// (not a full disk under it), or an answered --version (not one that was killed).
	regexp.MustCompile(`(?s)^preparation failed: .*harness candidate .*(harness-checksum|harness-archive: (gzip|archive/tar|zip|flate|unexpected EOF|payload|executable)\b|harness-version: \S+ --version: (<nil>|exit status|[^"]*(exec format error|bad CPU type)))`),
	// The CLI refused its arguments or its configuration, in the last line of its stderr.
	regexp.MustCompile(`(?i)^harness exited \d+: .*(unexpected argument|(unknown|unrecognized) (option|argument|flag|command|subcommand)|flag provided but not defined|try '--help'|error loading config)`),
	// The CLI refused the protocol: no such method, invalid parameters, another ACP version.
	regexp.MustCompile(`^harness protocol failed: (native protocol request failed: -3260[12]$|ACP request failed \(code -3260[12]\)|unqualified ACP protocol version)`),
}

// pinsRunEnd: what a trial's agent run says when the trial did not succeed: the CLI's refusal, or else the fault.
func pinsRunEnd(a db.PinsTrialAgentsRow) (refusal, fault string) {
	why := firstString(a.Error, a.Problem, a.WaitDetail, "no reason recorded")
	switch {
	case a.State == "succeeded":
		return "", "the CLI finished, but Fleet did not finish the trial"
	case a.State == "failed" && slices.ContainsFunc(pinsRefusals, func(r *regexp.Regexp) bool { return r.MatchString(a.Problem) }):
		return a.Problem, ""
	case !a.Started:
		return "", "did not start: " + why
	case a.State == "cancelled":
		return "", "stopped: " + why
	}
	return "", "ended without a verdict: " + why
}

// pinsTrials: the trials of experiment id; those of a host qualification that did not succeed carry the CLI's
// refusal or their fault. An ended trial whose host does not allow its CLI carries only that: it neither counts nor runs again.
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
		if !t.terminal() {
			continue
		}
		of := pinsLabelled(deref(t.Variant))
		if t.NotAllowed, err = pinsNotAllowed(q, of.Host, of.Harness); err != nil {
			return nil, err
		}
		if t.NotAllowed != "" || t.State == "succeeded" {
			continue
		}
		t.Fault = "did not start"
		for _, a := range agents {
			if a.RunID == t.ID {
				t.Refusal, t.Fault = pinsRunEnd(a)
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
			return false, pinsEnd(q, exp.ID, pinsVerdictStop+f)
		}
	}
	agents, err := pinsUnstarted(q, exp.ID)
	if err != nil {
		return false, err
	}
	_, last := expLatest(trials)
	for _, a := range agents {
		reads := false
		if i := slices.IndexFunc(trials, func(t *labRun) bool { return t.ID == a.RunID }); i >= 0 {
			if reads, err = pinsReadsInstead(q, trials[i], last); err != nil {
				return false, err
			}
		}
		waited := time.Duration(now.UnixMilli()-a.CreatedAt) * time.Millisecond
		if !reads && waited < pinsTrialStart {
			continue
		}
		if err := pinsCancelTrial(q, a.ID, pinsTrialWaitStop, fmt.Sprintf("not started for %v: %s", waited.Round(time.Minute), a.WaitDetail)); err != nil {
			return false, err
		}
	}
	ended := len(agents) == 0
	for _, t := range last {
		c := t.cell()
		if !pinsRunsAgain(t) {
			continue
		}
		ended = false
		var finished int64
		_ = json.Unmarshal(t.FinishedAt, &finished)
		reads, err := pinsReadsInstead(q, t, last)
		if err != nil {
			return false, err
		}
		if !reads && now.UnixMilli()-finished < pinsTrialRetry.Milliseconds() {
			continue
		}
		pin, variant := exp.pin(c.Example), exp.variant(c.Variant)
		if pin == nil || variant == nil {
			return false, fmt.Errorf("pins qualification %s: trial %s has no example or variant", exp.ID, t.ID)
		}
		variant = pinsOpenAccount(variant)
		if reads || pinsReads(t) {
			variant = pinsReadOnly(variant)
		}
		if _, err := expLaunchTrial(q, exp, pin, variant, c.Repeat, c.Attempt+1); err != nil {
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

// pinsReads: t is a read-only trial.
func pinsReads(t *labRun) bool { return t.run != nil && t.run.Overrides.Access == "read" }

// pinsReadsInstead: the trial t that did not start goes on as a read-only one, because ordinary placement starts only read
// runs of its CLI on its host (pinsOnlyReads) and writing is proven on another host (pinsWriteProven).
func pinsReadsInstead(q *Request, t *labRun, last map[string]*labRun) (bool, error) {
	if !pinsWriteProven(t, last) {
		return false, nil
	}
	of := pinsLabelled(deref(t.Variant))
	r, err := q.db().HostObservationOf(q.ctx(), of.Host)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
		return false, err
	}
	var o hostSeen
	if err := lenientDecode(r.Payload, &o); err != nil {
		return false, err
	}
	return r.LastSeenAt != nil && pinsOnlyReads(o, of.Harness, *r.LastSeenAt), nil
}

// pinsOnlyReads: the CLI's write probe has had no result on the host for as long as work may wait for it before it leaves
// that host, up to its last report at seen: silence after it proves nothing. A shorter gap, such as after a restart, changes
// no trial.
func pinsOnlyReads(o hostSeen, harness string, seen time.Time) bool {
	since := o.writesUnproven(harness)
	return since > 0 && seen.UnixMilli()-since >= continuationHostWait
}

// pinsWriteProven: a trial on another host ran the payload and model of t with write access. A trial that is read-only
// already needs no such proof.
func pinsWriteProven(t *labRun, last map[string]*labRun) bool {
	if t.run == nil || pinsReads(t) || len(t.run.Overrides.Candidate) == 0 {
		return false
	}
	for _, o := range last {
		if o.run != nil && o.State == "succeeded" && !pinsReads(o) && bytes.Equal(o.run.Overrides.Candidate, t.run.Overrides.Candidate) &&
			bytes.Equal(o.run.Overrides.Model, t.run.Overrides.Model) {
			return true
		}
	}
	return false
}

// pinsReadOnly: the variant as a read-only trial: the CLI starts, answers, calls two Fleet tools and ends. It runs no shell
// and writes no file, so the prompt gives the text that the example's check expects of the shell.
func pinsReadOnly(v *labVariant) *labVariant {
	o, err := openObject(jsonBytes(v.Overrides))
	if err != nil {
		return v
	}
	o["access"] = jsonBytes("read")
	o["prompt"] = jsonBytes("This session is read-only: run no shell command and write no file.\n" +
		"1. Call the Fleet tool execution_status (no arguments) and keep the executionId it answers.\n" +
		"2. Call the Fleet tool artifact_save with name qualify.json, media_type application/json, required true and text exactly " +
		"{\"reversed\": \"yfilauq-teelf\", \"executionId\": <that executionId>}.\nThen reply done.")
	out := *v
	out.Overrides = o
	return &out
}

// pinsReleased: the experiment lost its proposal before it gave a verdict. When a proposal has its head again, such as a
// reopened pull request, a new experiment checks it.
func pinsReleased(stopReason string) bool {
	return !strings.HasPrefix(stopReason, pinsVerdictStop) &&
		(strings.Contains(stopReason, pinsReplacedStop) || strings.Contains(stopReason, pinsClosedStop))
}

// pinsEndStale ends the experiments of heads that no open proposal has: a newer head replaced them, or the pull request
// was merged or closed. An experiment that already ended as not checked gets that reason too, so its head starts anew
// when a proposal has it again. It also cancels what an ended experiment left without a start. The open list holds the
// 100 newest pull requests; a full one cannot prove that one is closed.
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
		sha, ok := strings.CutPrefix(e.LabGroup, pinsGroup)
		stale := sha != head && (head != "" || len(open) < 100)
		if !ok || !stale && !e.Leftover {
			continue
		}
		reason := pinsClosedStop
		if head != "" {
			reason = pinsReplacedStop + head[:12]
		}
		if err := a.store.Write(ctx, nil, []string{GLOBAL, "experiment:" + e.ID}, func(q *Request) error {
			if err := pinsAsOwner(q); err != nil {
				return err
			}
			if !e.Ended {
				return pinsEnd(q, e.ID, reason)
			}
			if stale && !pinsReleased(e.StopReason) {
				reason = strings.TrimPrefix(e.StopReason+"; "+reason, "; ")
				if _, err := experimentTransition(q, e.ID, experimentEvent{To: e.State, From: []string{e.State}, StopReason: &reason}); err != nil {
					return err
				}
			}
			return pinsEndUnstarted(q, e.ID, firstString(e.StopReason, reason))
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
