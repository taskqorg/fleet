// Problems (docs/designs/fleet-system-management.md#problems-anomalies-with-a-bot-owner): rule findings, dispatch
// stalls and direct signals as problem rows keyed by cause, each owned by a bot by duty; the only writer of problem
// rows (DESIGN_RULES.md S6). A problem is not a question: a source never asks anyone. One open row per cause; a raise
// of an open cause counts one more occurrence; a cause that returns within problemReopenHours of closing reopens its
// row with its owner, work and conversation. Escalations come from duty, the watchdog or the critical SLA.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

const (
	problemReopenHours      = 24 // problems.reopenHours
	problemDispositionHours = 2 * problemReopenHours
	// problemQuietReopen: a cause returning this soon after a quiet-watch close reopens its row.
	problemQuietReopen = 7 * 24 * time.Hour
	problemCriticalSLA = 15 * time.Minute
)

// Problem is one current cause of a source.
type Problem struct {
	Lifecycle         problemLifecycle
	Target            problemTarget
	Cause, Text, Rule string
	Severity          contract.ProblemSeverity
	ProjectID         string          // "" for a system cause
	RefreshText       bool            // Refresh the text while this problem is open.
	RefreshData       bool            // Refresh evidence on a sync without counting another occurrence.
	Opening           *problemOpening // what the rule measures now; a sync keeps the value the Problem opened with
	KeepClosed        bool            // Respect a closure since the observation, even when the cause is still present.
	AutoHeldTask      bool            // Create and link a held task in the Fleet project on open without a model call (D1).
	PreserveDataKey   *string         // Keep the first captured value of this evidence field through syncs.
	Unowned           bool            // No duty owns it (the watchdog's: the duty bot itself is down).
	Count             int64           // >0: the source's own tally of occurrences (agent gaps), not one per raise
	SeenAt            *time.Time      // with Count: the last occurrence
	Owner             string          // the owner bot whatever the duty (a bot's own failed sessions)
	Data              any             // a struct whose JSON fields join the problem's data: hostId, storeId, executionId, exemplars, value
}

// problemData: the problem's data: cause, source and rule, then the problem's own fields over them.
func problemData(source string, p Problem) ([]byte, error) {
	data := map[string]json.RawMessage{"cause": jsonBytes(p.Cause)}
	if source != "" {
		data["source"] = jsonBytes(source)
	}
	if p.Rule != "" {
		data["rule"] = jsonBytes(p.Rule)
	}
	if p.Opening != nil {
		data["opening"] = jsonBytes(p.Opening)
	}
	own, err := openObject(jsonBytes(p.Data))
	if err != nil {
		return nil, fmt.Errorf("problem %s data: %w", p.Cause, err)
	}
	for k, v := range own {
		data[k] = v
	}
	return json.Marshal(data)
}

func (p Problem) severity() string {
	if p.Severity == "" {
		return string(contract.ProblemSeverityNormal)
	}
	return string(p.Severity)
}

// problemRaise opens p, or counts one more occurrence of its open row; it answers the row's id, or
// "" for a deleted project, which gets no Problem.
func problemRaiseID(q *Request, source string, p Problem) (string, error) {
	data, err := problemData(source, p)
	if err != nil {
		return "", err
	}
	p = p.withLifecycle(source, data)
	if p.Target.Kind == "task" && p.Target.Defect == deliveryVerificationDefect && source == "task-recovery" {
		if err := retireDeliveryGapBlockers(q, p.Target.ID); err != nil {
			return "", err
		}
	}
	open, err := q.db().ProblemOpenByCause(q.ctx(), p.Cause)
	if err == nil {
		var text *string
		if p.RefreshText {
			text = &p.Text
		}
		if p.Count > 0 {
			if err := problemTally(q, open.ID, p, text, data); err != nil {
				return open.ID, err
			}
			return open.ID, syncGenericProblemQuestionText(q, open.ID, p.RefreshText)
		}
		if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
			ID: open.ID, IncrementCount: true, Text: text, Data: data, Severity: ptr(p.severity()), PreserveDataKey: p.PreserveDataKey,
		}); err != nil {
			return open.ID, err
		}
		return open.ID, syncGenericProblemQuestionText(q, open.ID, p.RefreshText)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var owner *string
	if p.Owner != "" {
		owner = &p.Owner
	} else if !p.Unowned {
		if owner, err = newProblemOwner(q, p.ProjectID); err != nil {
			return "", err
		}
	}
	since := tsOf(new(time.Now().Add(-problemReopenHours * time.Hour)))
	quietSince := tsOf(new(time.Now().Add(-problemQuietReopen)))
	matchProject := p.Lifecycle == problemIncident || source == "placement-defect" && strings.HasSuffix(p.Cause, ":"+string(RefusalHostForge))
	recent, err := q.db().ProblemRecentClosed(q.ctx(), db.ProblemRecentClosedParams{
		Cause: p.Cause, Since: since, Incident: p.Lifecycle == problemIncident && !p.KeepClosed, Lifecycle: ptr(string(p.Lifecycle)), QuietSince: quietSince, MatchProject: matchProject, ProjectID: optStr(p.ProjectID),
	})
	if err == nil {
		id := recent.ID
		if p.KeepClosed || recent.InCooldown {
			return id, nil
		}
		if p.Cause == ownerQuestionCause {
			// Recheck coverage under the FOR UPDATE row lock acquired by ProblemRecentClosed so a
			// concurrent problem_update close cannot reopen with already-covered question IDs.
			filtered, filteredData, anyLeft, cerr := filterCoveredOwnerQuestions(q, source, id, p)
			if cerr != nil {
				return "", cerr
			}
			if !anyLeft {
				return id, nil
			}
			p, data = filtered, filteredData
		}
		if err := problemReopen(q, db.ProblemReopenParams{ID: id, Text: p.Text, Data: data, OwnerBotID: owner, Severity: p.severity(), PreserveDataKey: p.PreserveDataKey}); err != nil {
			return id, err
		}
		if p.Count > 0 {
			if err := problemTally(q, id, p, nil, nil); err != nil {
				return id, err
			}
		}
		if p.AutoHeldTask {
			return id, linkAutoHeldTask(q, id, p)
		}
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	id := newID()
	seq, err := q.db().ProblemInsert(q.ctx(), db.ProblemInsertParams{ID: id, Cause: p.Cause, Source: source, Rule: p.Rule,
		ProjectID: optStr(p.ProjectID), Text: p.Text, Data: data, OwnerBotID: owner, Severity: p.severity(),
		Lifecycle: string(p.Lifecycle), TargetKind: p.Target.Kind, TargetID: p.Target.ID, DefectClass: p.Target.Defect})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil // the project is deleted
	}
	if err != nil {
		return id, err
	}
	if err := problemHistory(q, seq, optStr(p.ProjectID), "open", nil, "new", p.Text); err != nil {
		return id, err
	}
	if p.Count > 0 {
		if err := problemTally(q, id, p, nil, nil); err != nil {
			return id, err
		}
	}
	if p.AutoHeldTask {
		return id, linkAutoHeldTask(q, id, p)
	}
	return id, nil
}

// problemHistory records one opening, return or close of a Problem in the audit: the row itself is overwritten in place.
func problemHistory(q *Request, seq int64, projectID *string, field string, prev, next any, reason string) error {
	return audit(q, "problem:"+problemCode(seq), field, prev, next, auditExtra{ProjectID: projectID, Reason: cutRunes(reason, 300)})
}

// problemReopen returns a closed Problem to open and keeps in the audit why it had closed, which the row loses.
func problemReopen(q *Request, r db.ProblemReopenParams) error {
	was, err := q.db().ProblemGet(q.ctx(), r.ID)
	if err != nil {
		return err
	}
	if err := q.db().ProblemReopen(q.ctx(), r); err != nil {
		return err
	}
	if err := problemHistory(q, was.Seq, was.ProjectID, "open", was.CloseReason, "back", r.Text); err != nil {
		return err
	}
	if r.Severity != string(contract.ProblemSeverityCritical) && sameEvidence(was.Source, was.Data, r.Data) {
		if deref(was.HeldNeed) != "" && deref(was.CloseReason) == "cleared" { // handed up already and nothing is new: the bot does not start over
			return holdProblem(q, was.ID, was.Seq, was.ProjectID, deref(was.HeldBy), *was.HeldNeed)
		}
		return q.db().ProblemFilterWait(q.ctx(), was.ID)
	}
	return nil
}

func filterCoveredOwnerQuestions(q *Request, source, problemID string, p Problem) (Problem, []byte, bool, error) {
	rd, ok := p.Data.(ruleProblemData)
	if !ok || len(rd.QuestionIDs) == 0 {
		raw, err := problemData(source, p)
		return p, raw, true, err
	}
	row, err := q.db().ProblemGet(q.ctx(), problemID)
	if err != nil {
		return p, nil, false, err
	}
	var stored struct {
		QuestionIDs        []string `json:"questionIds"`
		CoveredQuestionIDs []string `json:"coveredQuestionIds"`
	}
	_ = json.Unmarshal(row.Data, &stored)
	covered := make(map[string]bool, len(stored.QuestionIDs)+len(stored.CoveredQuestionIDs))
	for _, qid := range stored.QuestionIDs {
		covered[qid] = true
	}
	for _, qid := range stored.CoveredQuestionIDs {
		covered[qid] = true
	}
	var ids, codes []string
	var instances []ownerQuestionInstance
	if len(rd.Questions) > 0 {
		for _, inst := range rd.Questions {
			if covered[inst.ID] {
				continue
			}
			ids = append(ids, inst.ID)
			codes = append(codes, inst.Code)
			instances = append(instances, inst)
		}
	} else {
		for i, qid := range rd.QuestionIDs {
			if covered[qid] {
				continue
			}
			ids = append(ids, qid)
			if i < len(rd.QuestionCodes) {
				codes = append(codes, rd.QuestionCodes[i])
			} else {
				codes = append(codes, qid)
			}
		}
	}
	if len(ids) == 0 {
		return p, nil, false, nil
	}
	val := float64(len(ids))
	rd.Value = &val
	rd.QuestionIDs = ids
	rd.QuestionCodes = codes
	rd.Exemplars = slices.Clone(codes)
	rd.Questions = instances
	p.Data = rd
	if len(instances) > 0 {
		finding := ownerQuestionDefectFinding(instances, codes)
		p.Text = deref(finding.Text)
	}
	raw, err := problemData(source, p)
	return p, raw, true, err
}

func linkAutoHeldTask(q *Request, problemID string, p Problem) error {
	fresh, err := q.db().ProblemGet(q.ctx(), problemID)
	if err != nil || strings.TrimSpace(fresh.Work) != "" {
		return err
	}
	rule := firstString(p.Rule, p.Cause)
	title := "Digest rule: " + rule
	outcome := fmt.Sprintf("Investigate and resolve %s (%s): %s", problemCode(fresh.Seq), p.Cause, p.Text)
	if rule == staleYoutrackRule {
		// The held task lives in Fleet. Issue references belong to the project-scoped Problem.
		outcome = "Investigate the unresolved YouTrack issues listed in the linked Problems."
	}
	code, err := ensureProblemHeldTask(q, title, outcome)
	if err != nil {
		return err
	}
	if err := q.db().ProblemLinkAutoWork(q.ctx(), db.ProblemLinkAutoWorkParams{
		ID: problemID, Work: code, Note: "Tracked by held task " + code,
	}); err != nil {
		return err
	}
	return audit(q, "problem:"+problemCode(fresh.Seq), "work", "", code, auditExtra{ProjectID: fresh.ProjectID})
}

// refreshTaskRecoveryProblem changes a duty item only when new evidence or ownership differs.
func refreshTaskRecoveryProblem(q *Request, open db.Problem, p Problem) error {
	// Keep the current owner while it still holds a live duty for the project (including a
	// fallback bot assigned by reconcileUnavailableReaders); otherwise pick an unpaused duty bot.
	owner := open.OwnerBotID
	if owner == nil {
		var err error
		if owner, err = newProblemOwner(q, p.ProjectID); err != nil {
			return err
		}
	} else if err := checkRecoveryDuty(q, open, *owner); err != nil {
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code >= 500 {
			return err
		}
		if next, err := newProblemOwner(q, p.ProjectID); err != nil {
			return err
		} else if next != nil {
			owner = next
		}
	}
	data, err := problemData("task-recovery", p)
	if err != nil {
		return err
	}
	sameOwner := deref(open.OwnerBotID) == deref(owner)
	prevObj, prevErr := openObject(open.Data)
	currObj, currErr := openObject(data)
	delete(prevObj, "recoveryBlocked")
	delete(prevObj, "readerMovedAt")
	// A new text or run does not make the 30-minute rule due again before its limit (ProblemObserve keeps the same keys).
	marks := map[string]json.RawMessage{}
	for _, key := range []string{"ownerDeadlineAt", "ownerDeadlineRung"} {
		if mark, ok := prevObj[key]; ok {
			marks[key] = mark
			delete(prevObj, key)
		}
	}
	comparable := prevErr == nil && currErr == nil
	if comparable && open.Text == p.Text && sameOwner && maps.EqualFunc(prevObj, currObj, func(a, b json.RawMessage) bool {
		return string(a) == string(b)
	}) {
		recordRecoveryWakeSkippedUnchanged(q, open, "unchanged")
		return nil
	}
	wake := true
	if comparable && sameOwner && strings.HasSuffix(p.Cause, ":missing_result") {
		// The same exhausted continuation can be described by both its
		// deadline and its result check. Neither changes the bot's controls.
		wake = string(prevObj["executionId"]) != string(currObj["executionId"]) || string(prevObj["sessionId"]) != string(currObj["sessionId"])
		if !wake {
			recordRecoveryWakeSkippedUnchanged(q, open, "same_execution")
		}
	}
	if comparable && len(marks) > 0 {
		kept := maps.Clone(currObj)
		if kept == nil {
			kept = rawObject{}
		}
		maps.Copy(kept, marks)
		data = jsonBytes(kept)
	}
	if err := q.db().ProblemRefreshRecovery(q.ctx(), db.ProblemRefreshRecoveryParams{
		ID: open.ID, Text: p.Text, Data: data, OwnerBotID: owner, Wake: wake,
	}); err != nil {
		return err
	}
	if wake && open.Phase != "snoozed" && q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return nil
}

func recordRecoveryWakeSkippedUnchanged(q *Request, open db.Problem, reason string) {
	var evidence struct {
		TaskID      string `json:"taskId"`
		ExecutionID string `json:"executionId"`
	}
	_ = json.Unmarshal(open.Data, &evidence)
	ctx := obs.WithRun(q.ctx(), obs.Run{
		ProjectID:   deref(open.ProjectID),
		TaskID:      evidence.TaskID,
		ExecutionID: evidence.ExecutionID,
	})
	_, span := obs.Start(ctx, "problem.recovery.wake_skipped_unchanged", obs.KindCheck)
	span.Set("fleet.problem.id", open.ID)
	if open.Seq > 0 {
		span.Set("fleet.problem.code", problemCode(open.Seq))
	}
	span.Set("fleet.problem.cause", open.Cause)
	if reason != "" {
		span.Set("fleet.recovery.reason", reason)
	}
	span.End(nil)
}

func closeTerminalTaskProblems(q *Request, taskID string) error {
	ids, err := q.db().OpenTaskWorkflowProblems(q.ctx(), taskID)
	if err != nil {
		return err
	}
	return problemsClear(q, ids, "The task reached a terminal state.")
}

func closeTaskRecoveryKind(q *Request, taskID, kind string) error {
	p, err := q.db().ProblemOpenGet(q.ctx(), taskRecoveryCause(taskID, kind))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || p.QuestionID != nil {
		return err
	}
	return problemsClear(q, []string{p.ID}, "The task no longer needs this recovery.")
}

// problemTally: the source's own count and last occurrence on the problem.
func problemTally(q *Request, id string, p Problem, text *string, data []byte) error {
	seen := time.Now()
	if p.SeenAt != nil {
		seen = *p.SeenAt
	}
	return q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
		ID: id, Tally: ptr(int32(min(p.Count, 1<<31-1))), ObservedAt: tsOf(&seen),
		Text: text, Data: data, Severity: ptr(p.severity()),
	})
}

// problemRaise: problemRaiseID without the id.
func problemRaise(q *Request, source string, p Problem) error {
	_, err := problemRaiseID(q, source, p)
	return err
}

// problemClose: the cause is gone: its open problem closes as cleared.
func problemClose(q *Request, cause string) error {
	return problemsClose(q, []string{cause})
}

// problemsClose: problemClose for many causes.
func problemsClose(q *Request, causes []string) error {
	if len(causes) == 0 {
		return nil
	}
	return problemsCloseOf(q, db.ProblemsOpenOfParams{Causes: causes}, "")
}

// problemsClosePrefix: problemClose for every open cause starting with prefix.
func problemsClosePrefix(q *Request, prefix string) error {
	return problemsCloseOf(q, db.ProblemsOpenOfParams{Prefix: &prefix}, "")
}

func problemsCloseOf(q *Request, of db.ProblemsOpenOfParams, note string) error {
	rows, err := q.db().ProblemsOpenOf(q.ctx(), of)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return problemsCloseIDsWithNote(q, ids, "cleared", note)
}

// problemsCloseIDs closes problems and withdraws their obsolete questions.
func problemsCloseIDs(q *Request, ids []string, reason string) error {
	return problemsCloseIDsWithNote(q, ids, reason, "")
}

// problemsClear closes problems whose cause is gone and says in their history why Fleet thinks so.
func problemsClear(q *Request, ids []string, why string) error {
	return problemsCloseBecause(q, ids, "cleared", "", why)
}

func problemsCloseIDsWithNote(q *Request, ids []string, reason, note string) error {
	return problemsCloseBecause(q, ids, reason, note, note)
}

func problemsCloseBecause(q *Request, ids []string, reason, note, because string) error {
	return closeProblems(q, ids, reason, note, because, 0, false)
}

func closeProblems(q *Request, ids []string, reason, note, because string, cooldown int32, bulk bool) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := q.db().ProblemsClose(q.ctx(), db.ProblemsCloseParams{Ids: ids, Reason: reason, CloseNote: note, CooldownHours: cooldown})
	if err != nil {
		return err
	}
	closed := make([]string, 0, len(rows))
	for _, p := range rows {
		why := because
		if why == "" && slices.Contains([]string{"fixed", "duplicate", "tracked", "nothing-to-do"}, reason) {
			why = p.Note // the evidence, or the Problem it repeats; a later note replaces it in the row
		}
		if err := problemHistory(q, p.Seq, p.ProjectID, "close", nil, reason, why); err != nil {
			return err
		}
		if bot, ok := strings.CutPrefix(strings.TrimSuffix(p.Cause, ":down"), "duty:"); ok && !bulk {
			if err := q.db().BotWakesAgain(q.ctx(), bot); err != nil {
				return err
			}
			if q.app != nil {
				afterCommit(q, q.app.wakeBots)
			}
		}
		closed = append(closed, p.ID)
	}
	asked, err := q.db().ProblemQuestionIDs(q.ctx(), closed)
	if err != nil {
		return err
	}
	if !bulk && txHasLock(q.tx, DISPATCH) {
		// The close already holds the dispatch fence: retire in the same transaction so no queued run starts in between.
		for _, id := range closed {
			if err := retireProblemTask(q, id); err != nil {
				return err
			}
		}
	}
	if err := wakeFixedProblems(q, closed); err != nil {
		return err
	}
	if err := withdrawStaleLifecycleDecisions(q, db.StaleLifecycleDecisionsParams{ProblemIds: closed}); err != nil {
		return err
	}
	if err := questionsWithdraw(q, asked); err != nil {
		return err
	}
	return releaseBotSubjects(q, "problem", closed)
}

// problemsSet reconciles a complete observation of one producer group.
func problemsSet(q *Request, source, pattern string, current []Problem) error {
	return problemsSetObserved(q, source, pattern, current, nil)
}

func problemsSetObserved(q *Request, source, pattern string, current []Problem, unverified map[string]bool) error {
	held, err := q.db().ProblemsOpenOf(q.ctx(), db.ProblemsOpenOfParams{Pattern: &pattern, Source: &source})
	if err != nil {
		return err
	}
	return reconcileProblemSet(q, source, held, current, true, unverified)
}

func reconcileProblemSet(q *Request, source string, held []db.ProblemsOpenOfRow, current []Problem, complete bool, unverified map[string]bool) error {
	cleanRuns := problemCleanRuns
	switch source {
	case "price-refresh", "paid-check", "reconcile":
		// These daily producers close on the first verified clean result.
		cleanRuns = 1
	}
	now, have := map[string]bool{}, map[string]bool{}
	var gone []string
	for _, p := range current {
		now[p.Cause] = true
	}
	for _, h := range held {
		have[h.Cause] = true
		clean := complete && !now[h.Cause] && !unverified[h.Cause]
		if clean && h.DefectClass == "route-down" && h.TargetKind == "host" {
			// Legacy dispatch Problems have no observation of their own after route health took ownership.
			recovered, err := q.db().DispatchRouteRecovered(q.ctx(), db.DispatchRouteRecoveredParams{
				RouteHost: h.TargetID, SeenAt: tstz(h.SeenAt),
			})
			if err != nil {
				return err
			}
			clean = isTrue(recovered)
		}
		var misses int32
		if clean {
			misses = h.Misses + 1
		}
		if int(misses) >= cleanRuns {
			gone = append(gone, h.ID)
		} else if misses != h.Misses {
			if err := q.db().ProblemMissed(q.ctx(), db.ProblemMissedParams{ID: h.ID, Misses: misses}); err != nil {
				return err
			}
		}
	}
	if err := problemsClear(q, gone, "The source observed recovery."); err != nil {
		return err
	}
	for _, p := range current {
		if have[p.Cause] {
			continue
		}
		have[p.Cause] = true
		if err := problemRaise(q, source, p.asCondition()); err != nil {
			return fmt.Errorf("problem %s: %w", p.Cause, err)
		}
	}
	return nil
}

// problemsSync: the full current set of one source (rules, delivery, grants): new causes open; an open cause absent
// for problemCleanRuns runs in a row closes, one of the rules only after problemQuiet; a present one resets its miss count.
func problemsSync(q *Request, source string, current []Problem) error {
	return problemsSyncExcept(q, source, current, nil)
}

// problemQuietWhy ends the reason of a close after problemQuiet. ProblemTypicalClear knows by it that the opening includes that time.
const problemQuietWhy = " has not reported it for 30 minutes."

// problemClearing: the cause is gone and the Problem closes when it stays away (SQL: misses >= 2). It wakes no bot, unless it
// is critical, and is not on the coordinator's list.
func problemClearing(p db.Problem) bool {
	return p.State == "open" && int(p.Misses) >= problemCleanRuns
}

// A held cause has no current observation. Break the sequence of clean passes.
// The optional Problem replaces the stored text and evidence with the reason.
func problemsSyncExcept(q *Request, source string, current []Problem, hold func(string) (*Problem, bool)) error {
	return problemsSyncObserved(q, source, current, func(p db.ProblemsOpenOfSourceRow) (*Problem, bool, error) {
		if hold == nil {
			return nil, false, nil
		}
		observation, held := hold(p.Cause)
		return observation, held, nil
	})
}

func problemsSyncObserved(q *Request, source string, current []Problem, hold func(db.ProblemsOpenOfSourceRow) (*Problem, bool, error)) error {
	now := map[string]Problem{}
	for _, p := range current {
		now[p.Cause] = p
	}
	held, err := q.db().ProblemsOpenOfSource(q.ctx(), source)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, h := range held {
		have[h.Cause] = true
		if p, present := now[h.Cause]; present {
			p = p.sinceOpening(h.Opening)
			var text *string
			if p.RefreshText {
				text = &p.Text
			}
			data, err := problemData(source, p)
			if err != nil {
				return err
			}
			if int(h.Misses) >= problemCleanRuns {
				if failed, err := q.db().ProblemRepairFailed(q.ctx(), h.ID); err == nil {
					if err := problemHistory(q, failed.Seq, failed.ProjectID, "phase", "watching", "new", "The reading is back after the repair ended"); err != nil {
						return err
					}
				} else if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
				ID: h.ID, Text: text, Data: data, PreserveDataKey: p.PreserveDataKey, Severity: ptr(p.severity()),
				DataOnlyWhenSnoozed: !p.RefreshData,
			}); err != nil {
				return err
			}
			if err := syncGenericProblemQuestionText(q, h.ID, p.RefreshText); err != nil {
				return err
			}
			continue
		}
		p, held, err := hold(h)
		if err != nil {
			return err
		}
		if held {
			miss := db.ProblemMissedParams{ID: h.ID}
			if p != nil {
				kept := p.sinceOpening(h.Opening)
				data, err := problemData(source, kept)
				if err != nil {
					return err
				}
				miss.Text, miss.Data = &kept.Text, data
			}
			if err := q.db().ProblemMissed(q.ctx(), miss); err != nil {
				return err
			}
			continue
		}
		clean, why := int(h.Misses)+1 >= problemCleanRuns, source+" no longer reports it."
		if source == "rules" { // a reading near its limit crosses it again and again
			clean, why = clean && time.Since(h.SeenAt) >= problemQuiet, source+problemQuietWhy
		}
		if clean {
			if err := problemsClear(q, []string{h.ID}, why); err != nil {
				return err
			}
			continue
		}
		if err := q.db().ProblemMissed(q.ctx(), db.ProblemMissedParams{ID: h.ID, Misses: min(h.Misses+1, int32(problemCleanRuns))}); err != nil {
			return err
		}
	}
	for _, p := range current {
		if have[p.Cause] {
			continue
		}
		if err := problemRaise(q, source, p.asCondition()); err != nil {
			return fmt.Errorf("problem %s: %w", p.Cause, err)
		}
	}
	return nil
}

// problemDuty: one bot's problem duty.
type problemDuty struct {
	bot, project, director string
	system, paused         bool
	projects               []string
}

func problemDuties(q *Request) ([]problemDuty, error) {
	rows, err := q.db().BotDuties(q.ctx())
	if err != nil {
		return nil, err
	}
	out := make([]problemDuty, 0, len(rows))
	for _, r := range rows {
		var d contract.BotDuty
		if json.Unmarshal(r.Duty, &d) != nil || d.Problems == nil {
			continue
		}
		pd := problemDuty{bot: r.ID, project: r.ProjectID, director: r.Director, projects: d.Problems.Projects, paused: r.Paused}
		if d.Problems.System != nil {
			pd.system = *d.Problems.System
		}
		out = append(out, pd)
	}
	return out, nil
}

// problemOwner: the bot whose duty names the project, else the first system duty bot; nil when no bot has a duty.
func problemOwner(q *Request, projectID string) (*string, error) {
	duties, err := problemDuties(q)
	if err != nil {
		return nil, err
	}
	if bot := projectProblemDuty(duties, projectID); bot != "" {
		return &bot, nil
	}
	for _, d := range duties {
		if d.system {
			return &d.bot, nil
		}
	}
	return nil, nil
}

// newProblemOwner: the owner of a Problem being raised. A paused bot cannot act on it, so an unpaused bot of the
// same duty takes it. When only a paused bot holds that duty, the Problem stays unowned for the owner and the bot
// adopts it on resume; it never falls through to the system duty. Every path that gives an owner to a Problem without
// one uses it; paths acting for an already-owned Problem keep problemOwner.
func newProblemOwner(q *Request, projectID string) (*string, error) {
	duties, err := problemDuties(q)
	if err != nil {
		return nil, err
	}
	active := slices.DeleteFunc(slices.Clone(duties), func(d problemDuty) bool { return d.paused })
	if projectProblemDuty(duties, projectID) != "" {
		if bot := projectProblemDuty(active, projectID); bot != "" {
			return &bot, nil
		}
		return nil, nil
	}
	for _, d := range duties {
		if d.system && !d.paused {
			return &d.bot, nil
		}
	}
	return nil, nil
}

// botUnpaused: the bot exists and is not paused, so it may take a Problem as a new owner.
func botUnpaused(q *Request, id string) (bool, error) {
	b, err := q.db().BotGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && !b.Paused, err
}

// holdsProblemDuty: the bot is live (BotDuties skips tombstoned bots) and has a Problem duty, paused or not.
func holdsProblemDuty(q *Request, id string) (bool, error) {
	duties, err := problemDuties(q)
	return slices.ContainsFunc(duties, func(d problemDuty) bool { return d.bot == id }), err
}

func projectProblemDuty(duties []problemDuty, projectID string) string {
	if projectID != "" {
		for _, d := range duties {
			if slices.Contains(d.projects, projectID) {
				return d.bot
			}
		}
	}
	return ""
}

// problemsAdopt: a duty saved after problems opened: the bot takes the open problems without an owner that its duty
// names (a system duty: those without a project or of a project no other duty claims).
func problemsAdopt(q *Request, botID string, d *contract.BotDuty) error {
	if d == nil || d.Problems == nil {
		return nil
	}
	// A paused bot saving its duty takes nothing yet; it adopts on resume.
	if ok, err := botUnpaused(q, botID); err != nil || !ok {
		return err
	}
	duties, err := problemDuties(q)
	if err != nil {
		return err
	}
	claimed := []string{}
	for _, o := range duties {
		if o.bot != botID {
			claimed = append(claimed, o.projects...)
		}
	}
	system := d.Problems.System != nil && *d.Problems.System
	return q.db().ProblemsSetOwner(q.ctx(), db.ProblemsSetOwnerParams{Bot: botID, System: system, Claimed: claimed,
		Projects: append([]string{}, d.Problems.Projects...)})
}

// problemsAdoptOnResume: while a bot was paused, new Problems its duty names went to an unpaused bot of that duty or
// stayed unowned. On resume it takes the open unowned ones, as when its duty is saved. Its own Problems stay with it.
func problemsAdoptOnResume(q *Request, botID string) error {
	b, err := readBotFull(q, botID)
	if err != nil {
		return err
	}
	return problemsAdopt(q, botID, b.Settings.Duty)
}

// problemsAdoptOwnerless: every watchdog pass gives open Problems without an owner to an unpaused duty bot that
// names them (owner decision 2026-12-13, A). A Problem of a project whose duty is paused stays ownerless for the
// owner: a paused project duty never hands it to the system duty. It waits on the coordinator's list.
func problemsAdoptOwnerless(q *Request) error {
	duties, err := problemDuties(q)
	if err != nil {
		return err
	}
	for _, d := range duties {
		if d.paused {
			continue
		}
		system := d.system
		if err := problemsAdopt(q, d.bot, &contract.BotDuty{Problems: &contract.BotProblemDuty{System: &system, Projects: d.projects}}); err != nil {
			return err
		}
	}
	return nil
}

// Operations.

func init() {
	onStart(func(ctx context.Context, a *App) {
		interval := envMs("FLEET_PROBLEMS_WATCH_TICK_MS", 60_000)
		every(ctx, "problems-watch", interval, func(ctx context.Context) error {
			watchErr := a.store.Write(ctx, nil, []string{"problems:watch"}, problemsWatch)
			return errors.Join(watchErr, assignDueProblemOwners(ctx, a, time.Now()),
				a.store.Write(ctx, nil, []string{"problems:watch"}, withdrawUnwatchedCard), a.reconcileProjectSiteProblems(ctx),
				retireIdleProblemTasks(ctx, a), a.decidePendingFilters(ctx))
		})
		every(ctx, "accepted-review-problems", interval, func(ctx context.Context) error {
			return reconcileAcceptedReviewProblems(ctx, a, taskWakeCohort)
		})
	})
	op("problems_list", func(q *Request, r *contract.ProblemsListRequest) (contract.ProblemsListReply, error) {
		out, err := problemsList(q, r)
		if err != nil || !q.hubFleetOwn {
			return out, err
		}
		closed, err := namesClosedProject(q)
		for i, row := range out.Problems {
			if err == nil && valueOr(row.FleetOwn) && closed(row) {
				out.Problems[i] = withheldProblem(row, closed)
			}
		}
		return out, err
	})
	op("problem_get", func(q *Request, r *contract.ProblemGetRequest) (contract.ProblemGetReply, error) {
		out, err := problemGetOp(q, r)
		if err != nil || !valueOr(out.Problem.FleetOwn) {
			return out, err
		}
		closed, err := namesClosedProject(q)
		if err == nil && closed(out) {
			out = contract.ProblemGetReply{Problem: withheldProblem(out.Problem, closed)}
		}
		return out, err
	})
	op("problem_history", problemHistoryOp)
	op("problem_update", func(q *Request, r *contract.ProblemUpdateRequest) (contract.ProblemUpdateReply, error) {
		out, err := problemUpdateOp(q, r)
		if err == nil {
			out.Problem, err = hubProblem(q, out.Problem)
		}
		return out, err
	})
	op("problem_escalate", problemEscalateOp)
	op("problem_talk", problemTalkOp)
}

var problemCodePattern = regexp.MustCompile(`^P-[1-9][0-9]{0,11}$`)

func problemCode(seq int64) string { return "P-" + strconv.FormatInt(seq, 10) }

// problemFind: a problem by id, code (P-12) or open cause.
// errNoOpenCause: a cause selector with no open Problem. Same 404 as errNotFound; the message lets run-gap rules tell it from an ID miss.
var errNoOpenCause = fail(404, "No open problem for this cause")

func problemSelector(id, cause string) (db.ProblemDetailParams, error) {
	switch {
	case cause != "":
		return db.ProblemDetailParams{Cause: &cause}, nil
	case strings.HasPrefix(strings.ToUpper(id), "P-"):
		n, err := strconv.ParseInt(id[2:], 10, 64)
		if err != nil {
			return db.ProblemDetailParams{}, fail(400, "Expected a problem code like P-12")
		}
		return db.ProblemDetailParams{Seq: &n}, nil
	case id != "":
		return db.ProblemDetailParams{ID: &id}, nil
	default:
		return db.ProblemDetailParams{}, fail(400, "Expected id or cause")
	}
}

func problemLookupError(err error, byCause bool) error {
	if errors.Is(err, pgx.ErrNoRows) {
		if byCause {
			return errNoOpenCause // an expected miss: the selector is a guess, not a fault
		}
		return errNotFound
	}
	return err
}

func problemFind(q *Request, id, cause string) (db.Problem, error) {
	selector, err := problemSelector(id, cause)
	if err != nil {
		return db.Problem{}, err
	}
	var p db.Problem
	switch {
	case selector.Cause != nil:
		p, err = q.db().ProblemOpenGet(q.ctx(), *selector.Cause)
	case selector.Seq != nil:
		p, err = q.db().ProblemBySeq(q.ctx(), *selector.Seq)
	default:
		p, err = q.db().ProblemGet(q.ctx(), *selector.ID)
	}
	return p, problemLookupError(err, selector.Cause != nil)
}

func problemOut(q *Request, p db.Problem) contract.ProblemRow {
	waits := ""
	if p.State == "open" {
		waits, _ = q.db().ProblemWaitsFor(q.ctx(), p.ID)
	}
	return problemOutNamed(q, p, waits, map[string]db.ProblemOwnerInfoRow{}, true)
}

// problemOutNamed: problemOut with what the Problem waits for, and with the owners read once per call;
// conversation: also look up the owner's problem conversation (one problem; a list leaves it out: the session read
// under its row policies costs most of a second a row on prod).
func problemOutNamed(q *Request, p db.Problem, waits string, owners map[string]db.ProblemOwnerInfoRow, conversation bool) contract.ProblemRow {
	out := contract.ProblemRow{Id: p.ID, Code: problemCode(p.Seq), Cause: p.Cause, Source: p.Source, ProjectId: p.ProjectID,
		Text: p.Text, Data: p.Data, State: contract.ProblemState(p.State), Phase: contract.ProblemPhase(p.Phase),
		Severity: contract.ProblemSeverity(p.Severity), SnoozedUntil: formatTimePtr(p.SnoozedUntil),
		OwnerBotId: p.OwnerBotID, Note: p.Note, Work: p.Work, QuestionId: p.QuestionID, Count: int64(p.Count),
		Reopened: int64(p.Reopened), Lifecycle: &p.Lifecycle, TargetKind: &p.TargetKind, TargetId: &p.TargetID,
		DefectClass: &p.DefectClass, RecurrenceCount: ptr(int64(p.Reopened)), OpenedAt: p.OpenedAt.UTC().Format(time.RFC3339Nano), SeenAt: p.SeenAt.UTC().Format(time.RFC3339Nano),
		PhaseAt: p.PhaseAt.UTC().Format(time.RFC3339Nano), ClosedAt: formatTimePtr(p.ClosedAt), CloseReason: p.CloseReason}
	out.Text, out.Data = problemVisibleContent(q, p)
	out.Observation = problemObservation(p)
	if q.hubFleetOwn && p.ProjectID == nil {
		out.FleetOwn = ptr(true)
	}
	if p.Source == gapSource {
		evidence, _ := jsonAs[gapProblemData](p.Data)
		out.MeasuredRepeat = evidence.MeasuredRepeat
	}
	if p.Rule == indexCoverageRule && !fullAccess(q.person) {
		out.Data = nil
		if data, err := openObject(p.Data); err == nil {
			delete(data, indexCoverageFirstKey)
			delete(data, indexCoverageKey)
			out.Data = jsonBytes(data)
		}
	}
	if p.Rule == subscriptionStallRule && !fullAccess(q.person) {
		out.Data = visibleWaitingRuns(q.person, p.Data)
	}
	if p.Rule != "" {
		out.Rule = &p.Rule
	}
	out.WaitsFor = optStr(waits)
	out.OwnerName = problemOwnerName(p, db.ProblemOwnerInfoRow{})
	if p.OwnerBotID != nil {
		if owner, ok := problemOwnerInfo(q, *p.OwnerBotID, owners); ok {
			out.OwnerName = problemOwnerName(p, owner)
			if owner.Unavailable {
				out.OwnerPaused = ptr(true)
			}
		} else if !problemUnscoped(q) {
			out.OwnerBotId = nil
		}
	}
	out.Held = problemHold(q, p, owners)
	if conversation && p.OwnerBotID != nil {
		if id, err := q.db().BotConversationBySubject(q.ctx(), db.BotConversationBySubjectParams{BotID: p.OwnerBotID, Subject: strPtr(problemSubject(p.ID))}); err == nil {
			out.ConversationId = &id
		}
	}
	return out
}

// namesClosedProject tells whether an answer names a project that is closed to outside agents: its id, name or
// repository as a whole word. A Problem without a project can carry raw text of any project.
func namesClosedProject(q *Request) (func(answer any) bool, error) {
	heads, err := headTexts(q, "project")
	if err != nil {
		return nil, err
	}
	var names []string
	add := func(name string) {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, regexp.QuoteMeta(strings.Trim(js(name), `"`)))
		}
	}
	for _, h := range heads {
		set := rawObject(recOf(recOf(json.RawMessage(h.text))["settings"]))
		if outsideAgentsAllowed(set) {
			continue
		}
		add(h.id)
		add(set.text("name"))
		repos, _ := jsonAs[[]projectRepo](set["repos"])
		for _, repo := range repos {
			remote := strings.TrimSuffix(strings.TrimRight(repo.Remote, "/"), ".git")
			add(remote[strings.LastIndexAny(remote, "/:")+1:])
		}
	}
	// The answer is searched as JSON, where an escape such as \n can stand directly before a name.
	word, err := regexp.Compile(`(?i)(?:^|[^\pL\pN]|\\[bfnrt]|\\u[0-9a-f]{4})(?:` + strings.Join(names, "|") + `)(?:$|[^\pL\pN])`)
	return func(answer any) bool { return len(names) != 0 && word.MatchString(js(answer)) }, err
}

// withheldProblem keeps the code, class, state and times of a Problem. The defect class can be the cause itself and
// goes when it names the project.
func withheldProblem(p contract.ProblemRow, closed func(any) bool) contract.ProblemRow {
	if closed(p.DefectClass) {
		p.DefectClass = nil
	}
	return contract.ProblemRow{Id: p.Id, Code: p.Code, FleetOwn: p.FleetOwn, Source: p.Source, Rule: p.Rule, DefectClass: p.DefectClass,
		Severity: p.Severity, Lifecycle: p.Lifecycle, State: p.State, Phase: p.Phase, Count: p.Count, Reopened: p.Reopened,
		RecurrenceCount: p.RecurrenceCount, OpenedAt: p.OpenedAt, SeenAt: p.SeenAt, PhaseAt: p.PhaseAt, ClosedAt: p.ClosedAt,
		SnoozedUntil: p.SnoozedUntil, Text: "This Problem names a project that is closed to outside agents. The details are on the site."}
}

// hubProblem: Fleet's own Problem in the answer to a change on the hub, withheld as problem_get withholds it.
func hubProblem(q *Request, p contract.ProblemRow) (contract.ProblemRow, error) {
	if !valueOr(p.FleetOwn) {
		return p, nil
	}
	closed, err := namesClosedProject(q)
	if err == nil && closed(p) {
		p = withheldProblem(p, closed)
	}
	return p, err
}

func problemVisibleContent(q *Request, p db.Problem) (string, json.RawMessage) {
	if p.Rule == readinessCommonRule {
		return visibleCommonReadiness(q.person, p.Data)
	}
	return visibleHandoffStall(q, p)
}

func problemOwnerName(p db.Problem, owner db.ProblemOwnerInfoRow) *string {
	if p.OwnerBotID == nil && p.Source == connectionHealthSource {
		return optStr(jsonPathString(p.Data, "reader"))
	}
	return optStr(owner.Name)
}

func problemOwnerInfo(q *Request, id string, owners map[string]db.ProblemOwnerInfoRow) (db.ProblemOwnerInfoRow, bool) {
	if owner, ok := owners[id]; ok {
		return owner, true
	}
	rows, err := q.db().ProblemOwnerInfo(q.ctx(), []string{id})
	if err != nil || len(rows) == 0 {
		return db.ProblemOwnerInfoRow{}, false
	}
	owners[id] = rows[0]
	return rows[0], true
}

// problemsSubject: the owner bot's conversation for its batches of problems (one message per pass).
const problemsSubject = "problems"

// problemSubject: the owner bot's conversation subject for one problem (a person's words, a long investigation).
func problemSubject(id string) string { return "problem:" + id }

func problemsList(q *Request, r *contract.ProblemsListRequest) (contract.ProblemsListReply, error) {
	out := contract.ProblemsListReply{Problems: []contract.ProblemRow{}}
	lim := 50
	if r.Limit != nil {
		if *r.Limit < 1 || *r.Limit > 200 {
			return out, fail(400, "Expected limit 1 to 200")
		}
		lim = int(*r.Limit)
	}
	state := ptr("open")
	if r.State != nil {
		state = ptr(string(*r.State))
		if *state == "all" {
			state = nil
		}
	}
	var phase *string
	if r.Phase != nil {
		phase = ptr(string(*r.Phase))
	}
	var before *int64
	if r.Before != nil {
		p, err := problemFind(q, *r.Before, "")
		if err != nil {
			return out, err
		}
		before = &p.Seq
	}
	waiting := r.Waiting != nil && *r.Waiting
	var minSeverity *string
	if r.MinSeverity != nil {
		minSeverity = ptr(string(*r.MinSeverity))
	}
	includeImpact := r.IncludeImpact != nil && *r.IncludeImpact
	queryLimit := int32(lim + 1)
	if includeImpact && r.Limit == nil {
		queryLimit = 0
	}
	// Each phase has its own span, which counts its statements, so a slow call shows where the time went.
	var rows []db.ProblemsListRow
	project, include := r.ProjectId, append([]string{}, r.ProjectIds...)
	if q.hubFleetOwn {
		project, include = nil, []string{q.hubProject, "-"} // the questions below stay with the project
	}
	err := requestPhase(q, "problems_list.query", func(q *Request) (err error) {
		rows, err = q.db().ProblemsList(q.ctx(), db.ProblemsListParams{State: state, Phase: phase, OwnerBotID: r.OwnerBotId,
			ProjectID: project, Before: before, Lim: queryLimit, IncludeSnoozed: r.IncludeSnoozed,
			MinSeverity: minSeverity, Waiting: waiting, IncludeImpact: includeImpact,
			Include: include, Exclude: append([]string{}, r.ExcludeProjectIds...)})
		return err
	})
	if err != nil {
		return out, err
	}
	if queryLimit != 0 && len(rows) > lim {
		rows, out.HasMore = rows[:lim], true
	}
	related := map[string]db.BalanceTaskCodesRow{}
	tracked := map[string]contract.EntityCode{}
	if includeImpact && len(rows) != 0 {
		var ids, codes []string
		for _, row := range rows {
			if id := jsonPathString(row.Problem.Data, "taskId"); id != "" {
				ids = append(ids, id)
			}
			work := strings.TrimSpace(row.Problem.Work)
			if taskCodeRef.MatchString(work) {
				codes = append(codes, strings.ToUpper(work))
			} else if len(work) == 36 && uuidRe.FindString(work) == work {
				ids = append(ids, work)
			}
		}
		if len(ids) != 0 {
			tasks, err := q.db().BalanceTaskCodes(q.ctx(), ids)
			if err != nil {
				return out, err
			}
			for _, task := range tasks {
				related[task.ID] = task
			}
		}
		if len(codes) != 0 {
			tracked, err = resolveCodes(q, codes)
			if err != nil {
				return out, err
			}
		}
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.Problem.ID)
	}
	responsibilities, err := problemResponsibilities(q, ids)
	if err != nil {
		return out, err
	}
	owners := map[string]db.ProblemOwnerInfoRow{}
	err = requestPhase(q, "problems_list.rows", func(q *Request) error {
		_, err := memoReads(q, func(q *Request) (struct{}, error) {
			for _, listed := range rows {
				row := problemOutNamed(q, listed.Problem, listed.WaitsFor, owners, false)
				if err := applyProblemResponsibility(q, listed.Problem, responsibilities[row.Id], &row); err != nil {
					return struct{}{}, err
				}
				if includeImpact {
					row.Impact = problemImpact(row)
					row.Topic = problemTopic(row.Source, listed.Problem.Text, listed.Problem.Data)
					change, err := problemWorkChange(q, deref(row.ProjectId), row.Work)
					if err != nil {
						return struct{}{}, err
					}
					row.WorkChange = change
					if listed.LinkedQuestionClosed && row.QuestionId != nil {
						row.LinkedQuestionClosed = ptr(true)
					}
					task, ok := related[jsonPathString(row.Data, "taskId")]
					if ok && deref(task.ProjectID) == deref(row.ProjectId) {
						row.RelatedTaskCode = task.Code
					}
					work := strings.TrimSpace(row.Work)
					if ref := tracked[strings.ToUpper(work)]; ref.Type == "T" {
						row.TrackedTaskCode = optStr(ref.CurrentCode)
					} else if task, ok := related[work]; ok {
						row.TrackedTaskCode = task.Code
					}
				}
				out.Problems = append(out.Problems, row)
			}
			return struct{}{}, nil
		})
		return err
	})
	if err != nil || !waiting {
		return out, err
	}
	// The recovery checks of the rows share set-based reads across the page and memoize repeated caller/duty reads.
	err = requestPhase(q, "problems_list.waiting", func(q *Request) error {
		_, err := memoReads(q, func(q *Request) (none struct{}, err error) {
			batch, err := preloadWaitingRecoveryBatch(q, rows)
			if err != nil {
				return none, err
			}
			q.waitingBatch = batch
			defer func() { q.waitingBatch = nil }()
			for i, listed := range rows {
				row := &out.Problems[i]
				if row.Waiting, err = problemWaiting(q, listed, *row, owners[deref(listed.Problem.OwnerBotID)]); err != nil {
					return none, err
				}
			}
			return none, nil
		})
		return err
	})
	if err != nil || r.Before != nil {
		return out, err
	}
	err = requestPhase(q, "problems_list.questions", func(q *Request) error {
		questions, err := q.db().QuestionsWaiting(q.ctx(), db.QuestionsWaitingParams{
			ProjectID: r.ProjectId, ExcludeProblemDecisions: delegatedProblemDecisionRead(q), OutsideProject: outsideQuestionProject(q),
		})
		if err != nil {
			return err
		}
		inFocus := projectFocus(r.ProjectIds, r.ExcludeProjectIds)
		for _, row := range questions {
			if !inFocus(row.ProjectID) {
				continue
			}
			text, actions := row.Text, []string{"question_answer"}
			if row.PersonAccepts {
				text += "\nA person's own login must accept this result."
				if !answersInPerson(q) {
					actions = []string{}
				}
			}
			out.Questions = append(out.Questions, contract.WaitingQuestion{Id: row.ID, Code: row.Code, ProjectId: row.ProjectID, Text: text, Since: row.Since.Time.UTC().Format(time.RFC3339), Actions: actions})
		}
		return nil
	})
	return out, err
}

func problemGetOp(q *Request, r *contract.ProblemGetRequest) (contract.ProblemGetReply, error) {
	selector, err := problemSelector(deref(r.Id), deref(r.Cause))
	if err != nil {
		return contract.ProblemGetReply{}, err
	}
	detail, err := q.db().ProblemDetail(q.ctx(), selector)
	if err != nil {
		return contract.ProblemGetReply{}, problemLookupError(err, selector.Cause != nil)
	}
	p := detail.Problem
	if err := deliveryCheckProblem(q, p); err != nil {
		return contract.ProblemGetReply{}, err
	}
	out := contract.ProblemGetReply{Problem: problemOutNamed(q, p, detail.WaitsFor, map[string]db.ProblemOwnerInfoRow{}, true)}
	responsibilities, err := problemResponsibilities(q, []string{p.ID})
	if err != nil {
		return out, err
	}
	if err := applyProblemResponsibility(q, p, responsibilities[p.ID], &out.Problem); err != nil {
		return out, err
	}
	if problemDecisionReader(q, p) {
		row, err := latestProblemDecision(q, p)
		if err != nil {
			return contract.ProblemGetReply{}, err
		}
		out.Decision = problemDecisionReceipt(p, row)
	}
	out.Resolution, err = problemResolution(q, p)
	if err != nil {
		return out, err
	}
	out.Takeover, err = readProblemTakeover(q, p)
	if err != nil {
		return out, err
	}
	// The paused-owner control uses its own operator check and shares identical
	// reads with the recovery actions in this snapshot.
	return memoReads(q, func(q *Request) (contract.ProblemGetReply, error) {
		recovery, err := problemRecovery(q, p, r)
		out.Recovery = recovery
		if err == nil && p.State == "open" && valueOr(out.Problem.OwnerPaused) && p.OwnerBotID != nil {
			if problemRecoveryRetryEligible(q, p) {
				out.CanRetryPausedOwner = ptr(true)
			}
			if isBotResumableByCaller(q, *p.OwnerBotID) {
				out.CanResumeOwner = ptr(true)
			}
		}
		return out, err
	})
}

// problemRecovery: the recovery actions of a Problem and what blocks each, nil for a source without any.
func problemRecovery(q *Request, p db.Problem, r *contract.ProblemGetRequest) (*contract.ProblemRecoveryEligibility, error) {
	switch {
	case p.Source == "task-recovery":
		return problemRecoveryEligibility(q, p, r)
	case missingReviewReportProblem(p):
		return reviewRetryEligibility(q, p)
	}
	return nil, nil
}

// problemCaller: the bot and conversation of the agent run calling, empty for a person.
func problemCaller(q *Request) (bot, session string) {
	eid, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || eid == "" {
		return "", ""
	}
	e, err := getExecution(q, eid)
	if err != nil {
		return "", ""
	}
	bot, _ = q.db().ExecutionBotID(q.ctx(), eid)
	return bot, e.SessionID
}

// callerRunLives refuses a run that has ended in Fleet: a lost host can come back with a run whose Problems are given on.
func callerRunLives(q *Request) error {
	if e, err := getExecution(q, strings.TrimPrefix(q.agent, "execution:")); err != nil {
		return err
	} else if e.terminal() {
		return fail(409, "This run is over in Fleet, and its Problems went back to the list. Stop here: another run has them, or will get them.")
	}
	return nil
}

// problemTaken refuses a bot once a person or an outside agent holds the Problem. One that only stands on the coordinator's
// list, handed up by a bot or put there by Fleet, stays its bot's to act on (owner decision 2026-12-29).
func problemTaken(p db.Problem) error {
	if by := deref(p.HeldBy); p.HeldAt != nil && by != "fleet" && !strings.HasPrefix(by, "bot:") {
		return fail(409, "The coordinator holds this Problem now. Leave it until it is given back.")
	}
	return nil
}

// problemMayAct checks the assigned bot's problem grant or Fleet administration access. A Hub read runs with the person
// narrowed to one project; what they may do is decided by the person before that.
func problemMayAct(q *Request, p db.Problem) error {
	if bot, _ := problemCaller(q); bot != "" {
		if err := callerRunLives(q); err != nil {
			return err
		}
		if p.OwnerBotID != nil && *p.OwnerBotID == bot && (p.ProjectID == nil || mayAccessProjectID(q.person, *p.ProjectID)) {
			return problemTaken(p)
		}
		return fail(403, "Only the problem's owner bot or the owner acts on it")
	}
	if q.person != nil && (fullAccess(q.person) || q.hubReader != nil && fullAccess(q.hubReader)) {
		return nil
	}
	return fail(403, "Only the problem's owner bot or the owner acts on it")
}

func problemFindLocked(q *Request, id string) (db.Problem, error) {
	p, err := problemFind(q, id, "")
	if err != nil {
		return p, err
	}
	p, err = q.db().ProblemLock(q.ctx(), p.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, errNotFound
	}
	return p, err
}

func checkProblemCloseQuestion(q *Request, row db.Question) error {
	if row.State != db.QuestionStateOpen {
		return nil
	}
	personal, err := personalDecisionOf(row)
	if err != nil {
		return err
	}
	if personal.any() && !personal.mayDecide(q) {
		return fail(409, "The owner has not answered the linked question yet. Leave this problem open.")
	}
	return nil
}

func problemUpdateOp(q *Request, r *contract.ProblemUpdateRequest) (contract.ProblemUpdateReply, error) {
	p, err := problemFindLocked(q, r.Id)
	if err != nil {
		return contract.ProblemUpdateReply{}, err
	}
	if err := problemMayAct(q, p); err != nil {
		return contract.ProblemUpdateReply{}, err
	}
	if p.State != "open" {
		return contract.ProblemUpdateReply{}, fail(409, "The problem is closed")
	}
	bot, _ := problemCaller(q)
	handedUp := bot != "" && p.HeldAt != nil
	if handedUp && (r.Close != nil || r.Proof != nil || r.Restored != nil || r.DecisionSettlement != nil || r.Phase != nil || r.SnoozedUntil != nil) { // a quiet watch closes
		// The run that was woken because nobody took the hand-up may end it. problemMayAct refused it if somebody has taken it.
		untaken := false
		if r.Close != nil && r.DecisionSettlement == nil && r.Phase == nil && r.SnoozedUntil == nil {
			if untaken, err = q.db().RunWokenUntaken(q.ctx(), db.RunWokenUntakenParams{ExecutionID: strings.TrimPrefix(q.agent, "execution:"), ProblemID: p.ID}); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
		if !untaken {
			return contract.ProblemUpdateReply{}, fail(409, "This Problem is handed up. Go on with it by naming an open repair task or a run that you started in work, or leave it to the coordinator, who decides how it ends.")
		}
		if r.Proof == nil {
			return contract.ProblemUpdateReply{}, fail(400, "Close a hand-up that nobody took with proof: the version checked, the check of the original manifestation and its evidence")
		}
	}
	returning := valueOr(r.GiveBack)
	if err := checkProblemTakeover(q, p, r.Takeover, returning); err != nil {
		return contract.ProblemUpdateReply{}, err
	}
	if r.Takeover != nil && returning && (r.Phase != nil || r.SnoozedUntil != nil || r.Note != nil ||
		r.Work != nil || r.Observation != nil || r.Close != nil || r.DecisionSettlement != nil || r.Proof != nil || r.Restored != nil) {
		return contract.ProblemUpdateReply{}, fail(400, "Give back this transfer in a separate operation")
	}
	if r.DecisionSettlement != nil {
		if !problemDecisionReader(q, p) {
			return contract.ProblemUpdateReply{}, fail(403, "Only the current Problem holder can record its decision outcome")
		}
		if err := settleProblemDecision(q, p, *r.DecisionSettlement, deref(r.Note)); err != nil {
			return contract.ProblemUpdateReply{}, err
		}
	}
	if r.Close != nil && p.StallStage != nil {
		return contract.ProblemUpdateReply{}, fail(409, "Resolve the task blocker. Fleet clears the stall when it observes recovery.")
	}
	if r.Close != nil && p.QuestionID != nil {
		row, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return contract.ProblemUpdateReply{}, err
		}
		if err == nil {
			if err := checkProblemCloseQuestion(q, row); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
	}
	if r.Close != nil && p.Source == stuckClusterSource {
		return contract.ProblemUpdateReply{}, fail(409, "Resolve the affected Problems. Fleet clears the summary when no member remains stuck.")
	}
	if bot != "" && r.Close != nil && strings.TrimSpace(deref(r.Note)) == "" {
		return contract.ProblemUpdateReply{}, fail(400, "A bot closes a Problem with a note: what was done, or why there is nothing to do")
	}
	var stillOpen *string // the finding is usually right and only early: closed now, the rule would reopen it in its next pass
	if r.Close != nil && *r.Close == contract.ProblemCloseNothingToDo && p.Source == "rules" && p.Lifecycle == string(problemCondition) &&
		p.Severity != string(contract.ProblemSeverityCritical) && !problemClearing(p) {
		watched := *r
		watched.Close, watched.Phase, r = nil, ptr(contract.ProblemSetPhaseWatching), &watched
		stillOpen = ptr("The rule still measures this, last at " + p.SeenAt.UTC().Format("15:04") + " UTC. Your finding is saved; Fleet closes the Problem 30 minutes after the last reading over the limit.")
	}
	var phase *string
	if r.Phase != nil {
		phase = ptr(string(*r.Phase))
		switch *r.Phase {
		case contract.ProblemSetPhaseNew:
			if p.Phase == "new" {
				phase = nil
			} else if p.Phase != "snoozed" {
				return contract.ProblemUpdateReply{}, fail(409, "Only a snoozed problem can return to New")
			}
		case contract.ProblemSetPhaseStuck:
			if p.Source == stuckClusterSource {
				return contract.ProblemUpdateReply{}, fail(409, "Cluster summaries track stuck members. Update the affected Problems.")
			}
		case contract.ProblemSetPhaseWatching:
			if p.Source == "task-recovery" {
				return contract.ProblemUpdateReply{}, fail(409, "Task recovery Problems cannot use watching. Follow problem_recover or problem_escalate.")
			}
			if p.WatchNoisyAt != nil && p.Phase != "watching" {
				work := p.Work
				if r.Work != nil {
					work = *r.Work
				}
				if open, err := problemWorkOpenTask(q, work); err != nil {
					return contract.ProblemUpdateReply{}, err
				} else if !open {
					return contract.ProblemUpdateReply{}, fail(409, "The last watch ended with new events. Link an open fix task in work, or use problem_escalate.")
				}
			}
		}
	}
	var deadline *time.Time
	if r.SnoozedUntil != nil {
		if firstString(deref(phase), p.Phase) != "snoozed" {
			return contract.ProblemUpdateReply{}, fail(400, "snoozedUntil requires phase snoozed")
		}
		until, err := time.Parse(time.RFC3339Nano, *r.SnoozedUntil)
		if err != nil {
			return contract.ProblemUpdateReply{}, fail(400, "Expected snoozedUntil in RFC 3339 format")
		}
		phase, deadline = ptr("snoozed"), &until
	}
	if phase != nil && *phase == "snoozed" && p.StallStage != nil && strings.HasPrefix(q.agent, "execution:") {
		return contract.ProblemUpdateReply{}, fail(409, "A bot's snooze does not stop the deadlines of a stalled task. Act on it, or hand it up with problem_escalate, kind coordinator.")
	}
	if bot != "" && phase != nil && *phase == "snoozed" && deadline == nil {
		return contract.ProblemUpdateReply{}, fail(400, "A bot snoozes a problem until a time: set snoozedUntil")
	}
	if phase != nil && *phase == "snoozed" && p.Source == "digest-rules" {
		if bot != "" && (r.Note == nil || strings.TrimSpace(*r.Note) == "") {
			return contract.ProblemUpdateReply{}, fail(400, "Snoozing a digest problem requires a note explaining the reason")
		}
	}
	if r.Close != nil && *r.Close == contract.ProblemCloseTracked {
		effectiveWork := strings.TrimSpace(p.Work)
		if r.Work != nil {
			effectiveWork = strings.TrimSpace(*r.Work)
		}
		if effectiveWork == "" {
			return contract.ProblemUpdateReply{}, fail(400, "Closing a problem as tracked requires work to be set")
		}
	}
	if r.Observation != nil {
		if err := validObservation(*r.Observation); err != nil {
			return contract.ProblemUpdateReply{}, err
		}
	}
	observation := observationToStore(p, r)
	target := "problem:" + problemCode(p.Seq)
	byRun := strings.HasPrefix(q.agent, "execution:") // a run inside Fleet neither takes nor gives back a Problem
	if returning {
		if byRun {
			return contract.ProblemUpdateReply{}, fail(403, "Only a person or an outside agent gives a Problem back to its bot")
		}
		if n, err := q.db().ProblemGiveBack(q.ctx(), db.ProblemGiveBackParams{ID: p.ID, Wake: true}); err != nil {
			return contract.ProblemUpdateReply{}, err
		} else if n == 0 {
			return contract.ProblemUpdateReply{}, fail(409, "The coordinator does not hold this Problem")
		}
		if err := audit(q, target, "holder", "coordinator", nil, auditExtra{ProjectID: p.ProjectID}); err != nil {
			return contract.ProblemUpdateReply{}, err
		}
		if q.app != nil {
			afterCommit(q, q.app.wakeBots)
		}
	} else if (phase != nil || r.Note != nil || r.Work != nil || r.Observation != nil || r.Proof != nil || r.Restored != nil) && r.Close == nil && stillOpen == nil && !byRun {
		// Whoever works on a waiting Problem holds it: its bot does not get it back by itself.
		if n, err := q.db().ProblemHold(q.ctx(), db.ProblemHoldParams{ID: p.ID, By: actor(q, "fleet")}); err != nil {
			return contract.ProblemUpdateReply{}, err
		} else if n > 0 {
			if err := audit(q, target, "holder", nil, "coordinator", auditExtra{ProjectID: p.ProjectID, Transition: "taken"}); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
	}
	if r.Proof != nil {
		if err := recordFixProof(q, p, *r.Proof); err != nil {
			return contract.ProblemUpdateReply{}, err
		}
	}
	if r.Restored != nil {
		if err := audit(q, target, "restored", nil, storedRestored{*r.Restored, int64(p.Reopened) + 1}, auditExtra{ProjectID: p.ProjectID}); err != nil {
			return contract.ProblemUpdateReply{}, err
		}
	}
	if phase != nil || r.Note != nil || r.Work != nil || r.Observation != nil || r.Proof != nil || r.Restored != nil {
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{
			ID: p.ID, Phase: phase, SnoozedUntil: tsOf(deadline), Note: r.Note, Work: r.Work, Observation: observation, WakeOwner: q.agent == "" && stillOpen == nil,
		}); err != nil {
			return contract.ProblemUpdateReply{}, err
		}
		if bot != "" && r.Work != nil && r.Close == nil {
			if err := checkWorkRuns(q, p.ID); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
		if handedUp && r.Work != nil {
			if waits, err := q.db().ProblemWaitsFor(q.ctx(), p.ID); err != nil {
				return contract.ProblemUpdateReply{}, err
			} else if waits != "" {
				if err := resumeHandedUp(q, p); err != nil {
					return contract.ProblemUpdateReply{}, err
				}
			}
		}
		if bot != "" && phase != nil && *phase == "snoozed" {
			// The snooze ends with what it waits for (ProblemsIdle), so it has to name it.
			if waits, err := q.db().ProblemWaitsFor(q.ctx(), p.ID); err != nil {
				return contract.ProblemUpdateReply{}, err
			} else if waits == "" {
				return contract.ProblemUpdateReply{}, fail(400, "A bot's snooze waits for something: name the open task or question in work. If there is none, close the Problem with nothing-to-do, or hand it up with problem_escalate")
			}
		}
		extra := auditExtra{ProjectID: p.ProjectID}
		if stillOpen != nil {
			extra.Reason = deref(r.Note)
		}
		if phase != nil && (p.Phase != *phase || stillOpen != nil) { // a second finding has its own row
			if err := audit(q, target, "phase", p.Phase, *phase, extra); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
		if phase != nil && (p.Phase == "snoozed" || *phase == "snoozed") && deref(formatTimePtr(p.SnoozedUntil)) != deref(formatTimePtr(deadline)) {
			if err := audit(q, target, "snoozedUntil", formatTimePtr(p.SnoozedUntil), formatTimePtr(deadline), extra); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
		if r.Work != nil && p.Work != *r.Work {
			if err := audit(q, target, "work", p.Work, *r.Work, extra); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
		if r.Observation != nil {
			if err := audit(q, target, "observation", json.RawMessage(p.Observation), r.Observation, extra); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
	}
	if r.Takeover != nil && !returning {
		if err := recordProblemTakeoverUpdate(q, p, r); err != nil {
			return contract.ProblemUpdateReply{}, err
		}
	}
	if r.Close != nil {
		reason := string(*r.Close)
		disposition := reason == "cleared" || reason == "suppressed"
		if disposition && (p.Lifecycle != string(problemIncident) || strings.TrimSpace(deref(r.Note)) == "") {
			return contract.ProblemUpdateReply{}, fail(400, "An Incident disposition requires a reason in note")
		}
		if reason == "duplicate" {
			if r.DuplicateOf == nil {
				return contract.ProblemUpdateReply{}, fail(400, "Expected duplicateOf with close duplicate")
			}
			other, err := problemFind(q, *r.DuplicateOf, "")
			if err != nil {
				return contract.ProblemUpdateReply{}, err
			}
			if other.ID == p.ID {
				return contract.ProblemUpdateReply{}, fail(400, "A problem is not a duplicate of itself")
			}
			note := strings.TrimSpace("Duplicate of " + problemCode(other.Seq) + "\n" + deref(r.Note))
			if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Note: &note, Observation: observation}); err != nil {
				return contract.ProblemUpdateReply{}, err
			}
		}
		var err error
		if p.Source == publishingBlockerSource {
			_, err = unscoped(q, func() (bool, error) {
				return true, closeDeliveryBlocker(q, p, reason, "The delivery problem was closed")
			})
		} else {
			signal := "" // what the rule still measures while somebody says that there is nothing to do
			if (p.Source == "rules" || p.Source == "digest-rules") && *r.Close == contract.ProblemCloseNothingToDo {
				own, _, _ := strings.Cut(p.Text, databaseMark)
				signal = "Signal at close, read " + p.SeenAt.UTC().Format("2006-01-02 15:04 UTC") + ": " + own
			}
			if disposition {
				err = closeProblems(q, []string{p.ID}, reason, "", *r.Note, problemDispositionHours, false)
			} else {
				err = problemsCloseBecause(q, []string{p.ID}, reason, signal, "")
			}
		}
		if err != nil {
			return contract.ProblemUpdateReply{}, err
		}
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	return contract.ProblemUpdateReply{Problem: problemOut(q, p), StillOpen: stillOpen}, err
}

func problemEscalateOp(q *Request, r *contract.ProblemEscalateRequest) (contract.ProblemEscalateReply, error) {
	p, err := problemFindLocked(q, r.Id)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	bot, session := problemCaller(q)
	if bot != "" {
		if err := callerRunLives(q); err != nil {
			return contract.ProblemEscalateReply{}, err
		}
	}
	// A run asks only about a Problem of its own bot and project; a person or an outside agent who may update it may ask too.
	if err := problemMayAct(q, p); err != nil && p.HeldAt != nil {
		return contract.ProblemEscalateReply{}, err
	} else if err != nil || bot == "" && strings.HasPrefix(q.agent, "execution:") {
		return contract.ProblemEscalateReply{}, fail(403, "Only the problem's owner bot, or a person who may update it, escalates it. Check ownerBotId with problem_get and leave escalation to the assigned bot or Problems duty.")
	}
	if err := checkProblemTakeover(q, p, r.Takeover, false); err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	closed, err := reconcileAcceptedReviewEscalation(q, p)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	if closed {
		p, err = q.db().ProblemGet(q.ctx(), p.ID)
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		if err := recordProblemTakeover(q, p, r.Takeover, "escalate", ""); err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		return contract.ProblemEscalateReply{Problem: problemOut(q, p)}, nil
	}
	reply, err := escalateOwnedProblem(q, p, r, session, bot)
	var conflict *problemEscalationConflict
	if errors.As(err, &conflict) {
		err = explainProblemEscalationConflict(q, conflict)
	}
	if err == nil && bot != "" && p.HeldAt != nil { // the owner's question takes the place of the hand-up, and his answer wakes the bot
		if err = resumeHandedUp(q, p); err == nil {
			reply.Problem.Held = nil
		}
	}
	if err == nil && r.Takeover != nil {
		var wait string
		wait, err = q.db().ProblemTakeoverWait(q.ctx(), db.ProblemTakeoverWaitParams{ID: p.ID})
		if err == nil {
			err = recordProblemTakeover(q, p, r.Takeover, "escalate", wait)
		}
	}
	return reply, err
}

// resumeHandedUp: the bot goes on with a Problem that it handed up and nobody has taken, so it is off the coordinator's list.
func resumeHandedUp(q *Request, p db.Problem) error {
	if n, err := q.db().ProblemGiveBack(q.ctx(), db.ProblemGiveBackParams{ID: p.ID}); err != nil || n == 0 {
		return err
	}
	return audit(q, "problem:"+problemCode(p.Seq), "holder", "coordinator", nil, auditExtra{ProjectID: p.ProjectID})
}

// handUpProblem: the Problem leaves its bot and waits on the coordinator's list with who handed it up, when and what is needed.
func handUpProblem(q *Request, p db.Problem, r *contract.ProblemEscalateRequest, bot string) (contract.ProblemEscalateReply, error) {
	need := strings.TrimSpace(r.Text)
	if need == "" || r.Need != nil || len(r.Options) > 0 {
		return contract.ProblemEscalateReply{}, fail(400, "To hand a Problem up to the coordinator, say in text what is needed and omit need and options, which belong to a question for the owner")
	}
	by := actor(q, "fleet")
	if bot != "" {
		by = "bot:" + bot
		if p.Source == "task-recovery" && p.HeldAt == nil {
			if t, latest, _, err := recoveryTarget(q, p, false); err == nil {
				_, err := planProblemRecoveryGap(q, t, latest, nil)
				var refusal *HTTPError
				if errors.As(err, &refusal) && refusal.deliveryReason == requiredCheckUnproven {
					// This is for the coordinator to decide. A duty reminder cannot supply the missing proof.
					by = "fleet"
				}
			}
		}
	}
	n, err := q.db().ProblemHold(q.ctx(), db.ProblemHoldParams{ID: p.ID, By: by, Need: need})
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	if n == 0 {
		return contract.ProblemEscalateReply{}, fail(409, "The coordinator already holds this Problem")
	}
	if p.Phase != "working" {
		if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working")}); err != nil {
			return contract.ProblemEscalateReply{}, err
		}
	}
	if err := audit(q, "problem:"+problemCode(p.Seq), "holder", nil, "coordinator", auditExtra{ProjectID: p.ProjectID, Reason: need}); err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	p, err = q.db().ProblemGet(q.ctx(), p.ID)
	return contract.ProblemEscalateReply{Problem: problemOut(q, p)}, err
}

func escalateOwnedProblem(q *Request, p db.Problem, r *contract.ProblemEscalateRequest, session, bot string) (contract.ProblemEscalateReply, error) {
	if p.State != "open" {
		return contract.ProblemEscalateReply{}, fail(409, "The problem is closed")
	}
	if p.Phase == "snoozed" {
		return contract.ProblemEscalateReply{}, fail(409, "The problem is snoozed")
	}
	if p.Source == readerWatchSource {
		return contract.ProblemEscalateReply{}, fail(409, "Reader-watch problems never escalate to an owner question")
	}
	if r.Decision != nil && (r.Kind == contract.ProblemEscalationKindCoordinator ||
		r.DeliveryAuthority != nil || r.SiteAccessTargets != nil || len(r.Options) > 0 ||
		p.Source == loginCoverageSource || p.Source == publishingBlockerSource || p.StallStage != nil) {
		return contract.ProblemEscalateReply{}, fail(400, "Use decision only for an ordinary owner escalation and omit options and specialized authority fields")
	}
	if r.Kind == contract.ProblemEscalationKindCoordinator {
		return handUpProblem(q, p, r, bot)
	}
	if r.SiteAccessTargets != nil {
		return askProblemSiteAccess(q, p, r, session)
	}
	if r.Decision == nil && (string(r.Kind) == "only-you" || string(r.Kind) == "authority") && p.ProjectID != nil {
		if covered, err := problemSiteAccessDecision(q, p, nil); err != nil {
			return contract.ProblemEscalateReply{}, err
		} else if covered.ID != "" {
			return reusedSiteAccessDecision(q, p, covered), nil
		}
	}
	if p.Source == publishingBlockerSource {
		var conflict *problemEscalationConflict
		reply, err := unscoped(q, func() (contract.ProblemEscalateReply, error) {
			reply, err := askDeliveryAuthority(q, p, r, session, bot)
			if errors.As(err, &conflict) {
				// Restore the caller's scope before looking up the question for disclosure.
				return reply, nil
			}
			return reply, err
		})
		if err == nil && conflict != nil {
			err = conflict
		}
		return reply, err
	}
	if r.DeliveryAuthority != nil {
		return contract.ProblemEscalateReply{}, fail(400, "Delivery authority belongs to a CI or delivery problem")
	}
	if p.Source == loginCoverageSource {
		text, opts := loginCoverageDecision(p)
		r.Text, r.Options, r.Kind, r.Need = text, opts, "only-you", ptr(contract.ProblemEscalationNeed("access"))
	}
	if r.Need == nil {
		return contract.ProblemEscalateReply{}, fail(400, "Name in need what only the owner can give: money, access, deletion, design or lost_result. Without one the Problem is not a question for him: work on it, or hand it up to the coordinator with kind coordinator.")
	}
	if len(r.Options) > 4 {
		return contract.ProblemEscalateReply{}, fail(400, "Expected at most 4 options")
	}
	var options []byte
	if len(r.Options) > 0 {
		options = jsonBytes(r.Options)
	}
	by := actor(q, "fleet")
	data := workStallDecision{ProblemID: p.ID, Problem: problemCode(p.Seq), Escalation: string(r.Kind), Need: string(*r.Need)}
	if p.Source == loginCoverageSource {
		evidence, _ := jsonAs[coverageProblemEvidence](p.Data)
		data.CoverageSignInPath = evidence.SignInPath
		if slices.Contains(r.Options, coverageWaitOption) {
			data.CoverageResetAt = evidence.ResetAt
		}
	}
	text := fmt.Sprintf("%s (%s, %s)", strings.TrimSpace(r.Text), problemCode(p.Seq), escalationNeedWords[*r.Need])
	if p.StallStage != nil {
		e, t, stall, decisionID, err := stallDecisionContext(q, p, "", false)
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		if decisionID != "" || p.QuestionID != nil {
			compatibleOpen := false
			if p.QuestionID != nil {
				prev, qerr := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
				switch {
				case errors.Is(qerr, pgx.ErrNoRows):
					// The historical match remains available when the link is outside scope.
				case qerr != nil:
					return contract.ProblemEscalateReply{}, qerr
				case prev.State == db.QuestionStateOpen:
					if !ownerDeadlineCard(prev) && !sameQuestionOptions(prev.Options, options) {
						return contract.ProblemEscalateReply{}, escalationConflict(prev.ID, "The stall already has an escalation with different answer options")
					}
					compatibleOpen = true
				case prev.Code != nil && prev.TombstonedAt == nil:
					decisionID = prev.ID
				}
			}
			if !compatibleOpen {
				return contract.ProblemEscalateReply{}, escalationConflict(decisionID, "The stall already has an escalation")
			}
		}

		stall.Escalation, stall.Need, stall.Problem = data.Escalation, data.Need, data.Problem
		if r.Kind == "only-you" && len(r.Options) == 0 {
			text = "Open this question in Questions and use its Answer field while signed in as the Fleet owner. " +
				"Include the exact evidence or identify the specific Fleet post that contains it. " +
				"A conversation post leaves this question open.\n\n" + text
		}
		text, err = addWorkStallCardEvidence(q, p, e, &stall, workStallCardText(e, t, "en")+"\n\n"+text, "en")
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		data = stall
	}

	task, err := q.db().ProblemLinkedTask(q.ctx(), p.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return contract.ProblemEscalateReply{}, err
	}
	ask := questionAsk{Kind: "operator_decision", Text: text, Options: options, AskedBy: &by,
		TaskID: task.ID, ProjectID: firstString(deref(p.ProjectID), deref(task.ProjectID)),
		SessionID: optStr(session), Data: jsonBytes(data)}
	if r.Decision != nil {
		if !problemDecisionReader(q, p) {
			return contract.ProblemEscalateReply{}, fail(403, "Only the current Problem holder can ask for its scoped decision")
		}
		return askScopedProblemDecision(q, p, r, ask)
	}
	if p.StallStage == nil && p.Source != loginCoverageSource {
		previous, err := latestProblemDecision(q, p)
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		if previous.ID != "" && (problemDecisionOf(previous) != nil || bot != "") {
			return contract.ProblemEscalateReply{}, escalationConflict(previous.ID, "Use the retained decision or submit a new exact scope with decision")
		}
	}
	var holder string
	if data.StallEscalation || task.ID != "" {
		holder = ownerEmail(q)
	}
	return askProblemDecision(q, p, ask, holder)
}

// Carry the candidate question internally. Only a scoped read can name it to a caller.
type problemEscalationConflict struct {
	HTTPError
	questionID string
}

func (e *problemEscalationConflict) Unwrap() error { return &e.HTTPError }

func escalationConflict(id, message string) *problemEscalationConflict {
	return &problemEscalationConflict{HTTPError: HTTPError{Code: 409, Msg: message}, questionID: id}
}

func explainProblemEscalationConflict(q *Request, conflict *problemEscalationConflict) error {
	fallback := conflict.Msg + ". Check the Problem and its linked task's visible questions."
	if conflict.questionID == "" {
		return fail(409, fallback)
	}
	row, err := q.db().TaskQuestion(q.ctx(), conflict.questionID)
	if err != nil || row.Code == nil || row.TombstonedAt != nil {
		return fail(409, fallback)
	}
	switch row.State {
	case db.QuestionStateAnswered:
		return failf(409, "This escalation conflicts with an answered question. Read the recorded answer in %s and verify its scope before acting.", *row.Code)
	case db.QuestionStateWithdrawn:
		return failf(409, "Question %s was withdrawn. Recheck the current Problem and question history before acting.", *row.Code)
	case db.QuestionStateOpen:
		if row.Class == "information" {
			return failf(409, "Information question %s conflicts with this escalation. Check its addressee and answer eligibility. Follow its existing route, then recheck the Problem.", *row.Code)
		}
		return failf(409, "%s. Follow %s and preserve its answer route and choices while waiting for an authorized answer.", conflict.Msg, *row.Code)
	default:
		return failf(409, "%s. Recheck %s and the current Problem before acting.", conflict.Msg, *row.Code)
	}
}

const supersededSameCauseReason = "superseded-same-cause"

// sameQuestionOptions compares stored jsonb options and newly marshaled options semantically,
// ignoring PostgreSQL jsonb spacing differences (e.g. ["A", "B"] vs ["A","B"]).
func sameQuestionOptions(a, b []byte) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return string(a) == string(b)
	}
	return string(jsonBytes(av)) == string(jsonBytes(bv))
}

// sameDeliveryAuthorityTerms ensures in-place reuse and answer redirection never change
// the consent-bearing terms (delivery authority, choice labels/consequences, recommendation,
// policy binding, target, site-access target keys, or coverage reset) of an already-delivered decision,
// while permitting evidence-only refreshes.
func sameDeliveryAuthorityTerms(existingData, nextData []byte) bool {
	var prevSite, nextSite struct {
		Keys            []string `json:"siteAccessKeys"`
		CoverageResetAt int64    `json:"coverageResetAt"`
	}
	_ = json.Unmarshal(existingData, &prevSite)
	_ = json.Unmarshal(nextData, &nextSite)
	if prevSite.CoverageResetAt != nextSite.CoverageResetAt {
		return false
	}
	if len(prevSite.Keys) > 0 || len(nextSite.Keys) > 0 {
		if !slices.Equal(prevSite.Keys, nextSite.Keys) {
			return false
		}
	}
	prev, prevOK := deliveryAuthorityOf(existingData)
	next, nextOK := deliveryAuthorityOf(nextData)
	if !prevOK && !nextOK {
		return true
	}
	if prevOK != nextOK {
		return false
	}
	return prev.Decision.Authority == next.Decision.Authority &&
		prev.Decision.Recommendation == next.Decision.Recommendation &&
		string(jsonBytes(prev.Decision.Choices)) == string(jsonBytes(next.Decision.Choices)) &&
		string(jsonBytes(prev.Policy)) == string(jsonBytes(next.Policy)) &&
		string(jsonBytes(prev.Target)) == string(jsonBytes(next.Target))
}

func problemCriticalRiseSeq(rawData []byte) int32 {
	var pMeta struct {
		CriticalRiseSeq int32 `json:"criticalRiseSeq"`
	}
	_ = json.Unmarshal(rawData, &pMeta)
	return pMeta.CriticalRiseSeq
}

// questionNeedsCriticalNotification is true when a Problem has risen to critical while its open
// question was created at a non-critical severity (info/normal) or at an older criticalRiseSeq,
// so one fresh critical alert is due.
func questionNeedsCriticalNotification(p db.Problem, rawData []byte) bool {
	if p.Severity != string(contract.ProblemSeverityCritical) {
		return false
	}
	var meta struct {
		NotifySeverity string `json:"notifySeverity"`
		NotifyRiseSeq  int32  `json:"notifyRiseSeq"`
	}
	_ = json.Unmarshal(rawData, &meta)
	if meta.NotifySeverity == string(contract.ProblemSeverityInfo) || meta.NotifySeverity == string(contract.ProblemSeverityNormal) {
		return true
	}
	riseSeq := problemCriticalRiseSeq(p.Data)
	return riseSeq > 0 && meta.NotifyRiseSeq < riseSeq
}

func askProblemDecision(q *Request, p db.Problem, ask questionAsk, holder string) (contract.ProblemEscalateReply, error) {
	existing, err := reusableTaskDecision(q, ask, false)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	if existing.ID != "" {
		sameProblem := (p.Cause != "" && deref(existing.Cause) == p.Cause) || (p.QuestionID != nil && *p.QuestionID == existing.ID)
		if !sameProblem {
			if !sameDeliveryAuthorityTerms(existing.Data, ask.Data) {
				return contract.ProblemEscalateReply{}, escalationConflict(existing.ID, "The open authority decision has different terms")
			}
			if (existing.Class == "information" || existing.Class == "coordinator") && jsonPathString(existing.Data, "blocker") != "technical" {
				data, err := recordMap(existing.Data)
				if err != nil {
					return contract.ProblemEscalateReply{}, err
				}
				data["escalation"] = jsonBytes(jsonPathString(ask.Data, "escalation"))
				if need := jsonPathString(ask.Data, "need"); need != "" {
					data["need"] = jsonBytes(need)
				}
				if err := q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
					ID: existing.ID, Text: existing.Text, Data: jsonBytes(data),
				}); err != nil {
					return contract.ProblemEscalateReply{}, err
				}
				if holder != "" && !strings.HasPrefix(deref(existing.AddressedTo), "bot:") {
					if err := q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{ID: existing.ID, Holder: holder}); err != nil {
						return contract.ProblemEscalateReply{}, err
					}
				}
			}
			return contract.ProblemEscalateReply{Problem: problemOut(q, p), QuestionId: existing.ID, Reused: ptr(true)}, nil
		}
	}
	return createProblemDecision(q, p, ask, holder)
}

// createProblemDecision enforces at most one open owner question per Problem cause using question.cause.
// When an open question already exists for p.Cause (or linked to p without a cause), it updates that question
// in place, withdraws any open duplicates with reason superseded-same-cause, keeps the same code, and sends no
// new notification.
func createProblemDecision(q *Request, p db.Problem, ask questionAsk, holder string) (contract.ProblemEscalateReply, error) {
	data := ask.Data
	if len(data) == 0 {
		data = []byte("{}")
	}
	// Fleet's 30-minute owner card is informational: a question that an agent or a person asks takes its place as a
	// question of its own. Fleet's informational ask never touches such a question; the Problem links it.
	if byFleet := deref(ask.AskedBy) == "fleet"; !byFleet || jsonPathString(data, "escalation") == "only-you" {
		rows, err := openProblemQuestions(q, p)
		if err != nil {
			return contract.ProblemEscalateReply{}, err
		}
		if !byFleet {
			if err := withdrawReplacedCards(q, p, rows); err != nil {
				return contract.ProblemEscalateReply{}, err
			}
		} else if i := slices.IndexFunc(rows, askedByOthers); i >= 0 {
			reply, err := ensureProblemEscalationLink(q, p, rows[i].ID)
			reply.Reused = ptr(true)
			return reply, err
		}
	}
	if p.Cause != "" {
		existing, err := q.db().QuestionOpenByCause(q.ctx(), p.Cause)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return contract.ProblemEscalateReply{}, err
		}
		if err == nil {
			if problemDecisionOf(existing) != nil {
				return contract.ProblemEscalateReply{}, escalationConflict(existing.ID, "The open Problem decision has exact scope")
			}
			if !sameQuestionOptions(existing.Options, ask.Options) {
				return contract.ProblemEscalateReply{}, escalationConflict(existing.ID, "The open escalation has different answer options")
			}
			if !sameDeliveryAuthorityTerms(existing.Data, data) {
				return contract.ProblemEscalateReply{}, escalationConflict(existing.ID, "The open authority decision has different terms")
			}
			if questionNeedsCriticalNotification(p, existing.Data) {
				if err := questionsWithdrawReason(q, []string{existing.ID}, supersededSameCauseReason); err != nil {
					return contract.ProblemEscalateReply{}, err
				}
				if err := withdrawDuplicateProblemQuestions(q, p, ""); err != nil {
					return contract.ProblemEscalateReply{}, err
				}
			} else {
				if err := q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
					ID: existing.ID, Text: ask.Text, Options: ask.Options, Data: data, AskedBy: ask.AskedBy,
				}); err != nil {
					return contract.ProblemEscalateReply{}, err
				}
				if err := withdrawDuplicateProblemQuestions(q, p, existing.ID); err != nil {
					return contract.ProblemEscalateReply{}, err
				}
				reply, err := ensureProblemEscalationLink(q, p, existing.ID)
				if err != nil {
					return contract.ProblemEscalateReply{}, err
				}
				reply.Reused = ptr(true)
				return reply, nil
			}
		} else {
			openRows, err := q.db().ProblemOpenQuestions(q.ctx(), db.ProblemOpenQuestionsParams{
				ProblemID: p.ID, QuestionID: p.QuestionID,
			})
			if err != nil {
				return contract.ProblemEscalateReply{}, err
			}
			if len(openRows) > 0 {
				kept := openRows[0]
				if problemDecisionOf(kept) != nil {
					return contract.ProblemEscalateReply{}, escalationConflict(kept.ID, "The open Problem decision has exact scope")
				}
				if !sameQuestionOptions(kept.Options, ask.Options) {
					return contract.ProblemEscalateReply{}, escalationConflict(kept.ID, "The open escalation has different answer options")
				}
				if !sameDeliveryAuthorityTerms(kept.Data, data) {
					return contract.ProblemEscalateReply{}, escalationConflict(kept.ID, "The open authority decision has different terms")
				}
				if questionNeedsCriticalNotification(p, kept.Data) {
					ids := make([]string, 0, len(openRows))
					for _, row := range openRows {
						ids = append(ids, row.ID)
					}
					if err := questionsWithdrawReason(q, ids, supersededSameCauseReason); err != nil {
						return contract.ProblemEscalateReply{}, err
					}
				} else {
					if err := q.db().QuestionSetCause(q.ctx(), db.QuestionSetCauseParams{ID: kept.ID, Cause: p.Cause}); err != nil {
						return contract.ProblemEscalateReply{}, err
					}
					if err := q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
						ID: kept.ID, Text: ask.Text, Options: ask.Options, Data: data, AskedBy: ask.AskedBy,
					}); err != nil {
						return contract.ProblemEscalateReply{}, err
					}
					if len(openRows) > 1 {
						dups := make([]string, 0, len(openRows)-1)
						for _, dup := range openRows[1:] {
							dups = append(dups, dup.ID)
						}
						if err := questionsWithdrawReason(q, dups, supersededSameCauseReason); err != nil {
							return contract.ProblemEscalateReply{}, err
						}
					}
					reply, err := ensureProblemEscalationLink(q, p, kept.ID)
					if err != nil {
						return contract.ProblemEscalateReply{}, err
					}
					reply.Reused = ptr(true)
					return reply, nil
				}
			}
		}
	}
	riseSeq := problemCriticalRiseSeq(p.Data)
	notified, err := q.db().ProblemNotifiedInCycle(q.ctx(), db.ProblemNotifiedInCycleParams{
		ProblemID: p.ID, Reopened: p.Reopened, Severity: p.Severity,
		CriticalRiseSeq: riseSeq,
	})
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	return insertProblemDecision(q, p, ask, holder, notified)
}

func insertProblemDecision(q *Request, p db.Problem, ask questionAsk, holder string, notified bool) (contract.ProblemEscalateReply, error) {
	dm, _ := recordMap(ask.Data)
	if dm == nil {
		dm = map[string]json.RawMessage{}
	}
	if _, ok := dm["problemId"]; !ok {
		dm["problemId"] = jsonBytes(p.ID)
	}
	dm["notifyCycle"] = jsonBytes(p.Reopened)
	dm["notifySeverity"] = jsonBytes(p.Severity)
	dm["notifyRiseSeq"] = jsonBytes(problemCriticalRiseSeq(p.Data))
	if notified {
		dm["suppressTelegram"] = jsonBytes(true)
	}
	ask.Data = jsonBytes(dm)
	qid, err := askQuestionAs(q, ask)
	if err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	if p.Cause != "" {
		if err := q.db().QuestionSetCause(q.ctx(), db.QuestionSetCauseParams{ID: qid, Cause: p.Cause}); err != nil {
			return contract.ProblemEscalateReply{}, err
		}
	}
	if holder != "" {
		if err := q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{Holder: holder, ID: qid}); err != nil {
			return contract.ProblemEscalateReply{}, err
		}
	}
	return linkProblemEscalation(q, p.ID, qid)
}

func withdrawDuplicateProblemQuestions(q *Request, p db.Problem, keepID string) error {
	openRows, err := q.db().ProblemOpenQuestions(q.ctx(), db.ProblemOpenQuestionsParams{
		ProblemID: p.ID, QuestionID: p.QuestionID,
	})
	if err != nil {
		return err
	}
	var dups []string
	for _, row := range openRows {
		if row.ID != keepID {
			dups = append(dups, row.ID)
		}
	}
	return questionsWithdrawReason(q, dups, supersededSameCauseReason)
}

func ensureProblemEscalationLink(q *Request, p db.Problem, qid string) (contract.ProblemEscalateReply, error) {
	if deref(p.QuestionID) == qid && p.Phase == "escalated" {
		return contract.ProblemEscalateReply{Problem: problemOut(q, p), QuestionId: qid}, nil
	}
	return linkProblemEscalation(q, p.ID, qid)
}

// syncOpenCauseQuestion reconciles any open question(s) for an open Problem on routine refreshes:
// attaches p.Cause to a legacy open question, updates its text in place without a new code or
// notification, and withdraws any open duplicates with reason superseded-same-cause.
// A question that an agent or a person asked, or any that holds work, keeps its text: the Problem only links it.
func syncOpenCauseQuestion(q *Request, p db.Problem, text string) error {
	if p.Cause == "" {
		return nil
	}
	rows, err := openProblemQuestions(q, p)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(rows, func(row db.Question) bool { return deref(row.AskedBy) != "fleet" || row.HoldsWork }); i >= 0 {
		_, err = ensureProblemEscalationLink(q, p, rows[i].ID)
		return err
	}
	existing, err := q.db().QuestionOpenByCause(q.ctx(), p.Cause)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil {
		if err := q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
			ID: existing.ID, Text: text, Options: existing.Options, Data: existing.Data,
		}); err != nil {
			return err
		}
		if err := withdrawDuplicateProblemQuestions(q, p, existing.ID); err != nil {
			return err
		}
		_, err = ensureProblemEscalationLink(q, p, existing.ID)
		return err
	}
	openRows, err := q.db().ProblemOpenQuestions(q.ctx(), db.ProblemOpenQuestionsParams{
		ProblemID: p.ID, QuestionID: p.QuestionID,
	})
	if err != nil || len(openRows) == 0 {
		return err
	}
	kept := openRows[0]
	if err := q.db().QuestionSetCause(q.ctx(), db.QuestionSetCauseParams{ID: kept.ID, Cause: p.Cause}); err != nil {
		return err
	}
	if err := q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
		ID: kept.ID, Text: text, Options: kept.Options, Data: kept.Data,
	}); err != nil {
		return err
	}
	if len(openRows) > 1 {
		dups := make([]string, 0, len(openRows)-1)
		for _, dup := range openRows[1:] {
			dups = append(dups, dup.ID)
		}
		if err := questionsWithdrawReason(q, dups, supersededSameCauseReason); err != nil {
			return err
		}
	}
	_, err = ensureProblemEscalationLink(q, p, kept.ID)
	return err
}

func linkProblemEscalation(q *Request, problemID, qid string) (contract.ProblemEscalateReply, error) {
	if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: problemID, Phase: ptr("escalated"), QuestionID: &qid}); err != nil {
		return contract.ProblemEscalateReply{}, err
	}
	p, err := q.db().ProblemGet(q.ctx(), problemID)
	return contract.ProblemEscalateReply{Problem: problemOut(q, p), QuestionId: qid}, err
}

// escalationNeedWords: what only the owner can give, in the question's words.
var escalationNeedWords = map[contract.ProblemEscalationNeed]string{
	"money":       "you decide about the money",
	"access":      "only you can give this access",
	"deletion":    "you decide about the deletion",
	"design":      "you decide about the design",
	"lost_result": "a result would be lost",
}

// escalationWords: an escalation's kind in the question's words.
func escalationWords(kind string) string {
	switch kind {
	case "product":
		return "a product decision"
	case "authority":
		return "needs your authority"
	}
	return "only you can do this"
}

// wakeBatch: what is due for a bot, up to batchText runes: its critical Problems and stalled tasks, then the questions addressed
// to it, then its other Problems. The item that waits longest since the bot last had it always has a place, so nothing can be
// pushed away for ever. What does not fit stays due for the next batch.
func wakeBatch(q *Request, bot string, now time.Time) (lines, problems, questions []string, err error) {
	rows, err := q.db().ProblemsLockWakeBatch(q.ctx(), db.ProblemsLockWakeBatchParams{Bot: bot, BatchAt: tstz(now)})
	if err != nil {
		return nil, nil, nil, err
	}
	asked, err := questionsDue(q, bot, now)
	if err != nil || len(rows)+len(asked) == 0 {
		return nil, nil, nil, err
	}
	all := make([]string, 0, len(rows))
	for _, p := range rows {
		all = append(all, p.ID)
	}
	families, err := problemWakeFamilies(q, all)
	if err != nil {
		return nil, nil, nil, err
	}
	dossiers, err := problemDossiers(q, all)
	if err != nil {
		return nil, nil, nil, err
	}
	var first, rest []batchItem
	database, most, slow := "", time.Duration(0), map[string]bool{} // what the database does, once for all slowness cards of the batch
	seen := map[string]bool{}
	for _, p := range rows {
		family, allowed := families[p.ID]
		if !allowed || seen[family.TaskID] {
			continue
		}
		if family.TaskID != "" {
			seen[family.TaskID] = true
		}
		what := "problem " + p.Phase
		switch p.Reason {
		case "new":
			what = "new problem"
		case "back":
			what = "problem back"
		case "watch-expired":
			what = "problem watch expired with new events"
		case "repair-failed":
			what = "the repair in work did not hold, its reading is back. Empty work or name the open repair there: the same finished work wakes you again at every return. Problem"
		case "snooze-expired":
			what = "problem snooze expired"
		case "severity-regressed":
			what = "problem became critical"
		case wakeIdle:
			what = "problem still open and nothing is under way for it"
		case wakeReturned:
			what = "problem returned, the last run left no outcome"
		case wakeRunEnded:
			what = "the run that its work names has ended: problem"
		case wakeUntaken:
			what = "MASTER has not taken your hand-up. Go on with your four actions (note, retry, repair task, run), say in note what is missing, or, if the fault is gone, close it with a note and proof. Start nothing when its project is on hold or the owner has to decide: problem"
		}
		own, below, found := strings.Cut(p.Text, databaseMark)
		slow[p.ID] = found
		if _, by := largestRise(below); by > most || by == most && len(below) > len(database) { // the card with the largest rise, then the waits
			database, most = below, by
		}
		cause, dossier := p.Cause, dossiers[p.ID]
		if strings.HasPrefix(cause, staleYoutrackCause+":") {
			// The duty conversation can live in a different project from the Problem.
			cause, own, dossier = staleYoutrackCause, staleYoutrackProblemBrief, ""
		}
		line := fmt.Sprintf("%s %s ×%d (cause %s, phase %s): %s",
			what, problemCode(p.Seq), p.Count, oneLine(cause), p.Phase, quoted(own, 300)) + family.Reasons + dossier
		item := batchItem{id: p.ID, line: line, since: p.WaitsSince.Time, problem: &p}
		if p.First {
			first = append(first, item)
		} else {
			rest = append(rest, item)
		}
	}
	items := slices.Concat(first, asked, rest)
	if len(items) == 0 {
		return nil, nil, nil, nil
	}
	oldest := 0
	for i, x := range items {
		if x.since.Before(items[oldest].since) {
			oldest = i
		}
	}
	used := utf8.RuneCountInString(items[oldest].line) + utf8.RuneCountInString(database)
	hasDigest, hasCoverage, hasNoisyWatch, hasSlow := false, false, false, false
	full := false
	for i, x := range items {
		if i != oldest {
			if full = full || used+utf8.RuneCountInString(x.line) > batchText; full {
				continue
			}
			used += utf8.RuneCountInString(x.line)
		}
		lines = append(lines, x.line)
		p := x.problem
		if p == nil {
			questions = append(questions, x.id)
			continue
		}
		problems = append(problems, x.id)
		hasNoisyWatch = hasNoisyWatch || p.Reason == "watch-expired"
		hasSlow = hasSlow || slow[p.ID]
		if strings.HasPrefix(p.Cause, "problem:coverage:") {
			hasCoverage = true
		}
		if strings.HasPrefix(p.Cause, digestCausePrefix) {
			hasDigest = true
		}
	}
	if len(problems) == 0 {
		return lines, nil, questions, nil
	}
	if hasSlow {
		lines = append(lines, "What the database does, for the slow items above:\n"+database)
	}
	lines = append(lines, "Work these here: problem_get for the evidence, then problem_update (phase, note, work; for an error Problem also observation: date, operation and codes; with close fixed also proof: the version, the check of the original manifestation and its evidence, without which the fix reads not proven) or problem_escalate. If you cannot settle a Problem, hand it up with problem_escalate kind coordinator and say what is needed. For a work stall, act in this pass. If the owner must give money, access, a deletion, a design choice or save a result, use problem_escalate with that need and say in plain words what he has to decide. Fleet routes the linked escalation to Needs you and checks Telegram delivery. For task recovery, read the recovery eligibility in problem_get and check the task, execution and scoped publishing status before applying a control with problem_recover. For CI or delivery, investigate the evidence yourself and escalate only with deliveryAuthority for an owner-only choice; open a problem's own conversation only for a long investigation. To wait for a run that you started, write its executionId into work, also when the run has no host yet: that is an outcome, and the Problem comes back with the result when that run ends. The next batch starts without this conversation, so put what it must know into note and work. Leave each with an outcome: closed, snoozed until a time, watching, an open task or your own run in work, a recovery applied, an escalation or handed up. A note alone is none: the problem returns once, then goes to the coordinator.")
	if hasNoisyWatch {
		lines = append(lines, "A watch that expired with new events does not return to watching as it is: create or link an open fix task (problem_update work), or use problem_escalate.")
	}
	if hasDigest {
		lines = append(lines, "For problem:digest:* causes: link an existing task or create a held task in the Fleet project, then set watching or snooze with a reason.")
	}
	if hasCoverage {
		lines = append(lines, "For login coverage, use problem_escalate to offer the owner the existing host sign-in and leave-empty choices.")
	}
	return lines, problems, questions, nil
}

func recordProblemWake(q *Request, ids []string, execution string, focused bool) error {
	given, err := q.db().RunProblemsGiven(q.ctx(), db.RunProblemsGivenParams{Ids: ids, ExecutionID: execution})
	if err != nil {
		return err
	}
	stalls, err := q.db().WorkStallPass(q.ctx(), db.WorkStallPassParams{Ids: ids, ExecutionID: execution, Focused: focused})
	if err != nil {
		return err
	}
	recorded := make(map[string]bool, len(stalls))
	for _, stall := range stalls {
		recorded[stall.ID] = true
		if err := audit(q, "problem:"+stall.ID, "stall-pass", stall.StallStage, execution, auditExtra{ProjectID: stall.ProjectID}); err != nil {
			return err
		}
	}
	for _, p := range given {
		if !recorded[p.ID] {
			if err := audit(q, "problem:"+problemCode(p.Seq), "given", nil, execution, auditExtra{ProjectID: p.ProjectID}); err != nil {
				return err
			}
		}
	}
	return q.db().ProblemQuietWake(q.ctx(), ids)
}

func isCriticalSLAQuestion(p db.Problem, askedBy *string, options, rawData []byte) bool {
	if p.Severity != string(contract.ProblemSeverityCritical) || deref(askedBy) != "fleet" || len(options) > 0 {
		return false
	}
	var meta struct {
		Escalation string `json:"escalation"`
	}
	_ = json.Unmarshal(rawData, &meta)
	return meta.Escalation == "only-you"
}

// syncGenericProblemQuestionText refreshes a Fleet-generated critical SLA question in place
// when its underlying Problem text refreshes, without touching custom bot escalations or option cards.
func syncGenericProblemQuestionText(q *Request, problemID string, refreshText bool) error {
	if !refreshText {
		return nil
	}
	fresh, err := q.db().ProblemGet(q.ctx(), problemID)
	if err != nil || fresh.QuestionID == nil || fresh.Source == readerWatchSource || fresh.Source == "watchdog" {
		return err
	}
	qu, err := q.db().TaskQuestion(q.ctx(), *fresh.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || qu.State != db.QuestionStateOpen || !isCriticalSLAQuestion(fresh, qu.AskedBy, qu.Options, qu.Data) {
		return err
	}
	if ownerAlert(fresh) == "" {
		return nil
	}
	return syncOpenCauseQuestion(q, fresh, ownerCardText(fresh))
}

// problemAnswerAfter (runAnswerAfter): an answered escalation hands its problem back to the owner bot (phase working);
// the decision remains on the answered question, independent of the active wait.
func problemAnswerAfter(q *Request, questionID string, data json.RawMessage, wakeOwner bool, answer string) error {
	var d workStallDecision
	if json.Unmarshal(data, &d) != nil || d.ProblemID == "" {
		return nil
	}
	p, err := q.db().ProblemLock(q.ctx(), d.ProblemID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (p.QuestionID == nil || *p.QuestionID != questionID || p.State != "open") {
		return nil
	}
	if err != nil {
		return err
	}
	if p.Source == loginCoverageSource && answer == coverageWaitOption {
		return snoozeLoginCoverage(q, p, d.CoverageResetAt)
	}
	var phase *string
	if p.Phase != "snoozed" {
		phase = ptr("working")
	}
	// Keep the answered question link on unowned Problems and critical Problems so the watchdog
	// does not re-ask while the same cause remains open; ProblemReopen clears it on reopen.
	// Active duty bots are still woken to act on the owner's answer.
	keepAnswered := p.OwnerBotID == nil || p.Severity == string(contract.ProblemSeverityCritical)
	activeOwner := false
	if p.OwnerBotID != nil && p.HeldAt == nil {
		ok, err := botUnpaused(q, *p.OwnerBotID)
		if err != nil {
			return err
		}
		activeOwner = ok
	}
	return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{
		ID: p.ID, Phase: phase, ClearQuestion: !keepAnswered, WakeOwner: wakeOwner && activeOwner, AnswerReceived: wakeOwner && activeOwner,
	})
}

// Expire a delivered choice in place by withdrawing its card. Telegram
// button indexes must keep the same meaning for the lifetime of a card.
func expireLoginCoverageQuestion(q *Request, id string, now time.Time) error {
	p, err := q.db().ProblemGet(q.ctx(), id)
	if err != nil || p.QuestionID == nil {
		return err
	}
	question, err := q.db().TaskQuestionForAnswer(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || question.State != db.QuestionStateOpen {
		return err
	}
	decision, _ := jsonAs[workStallDecision](question.Data)
	if !coverageResetExpired(decision.CoverageResetAt, now.UnixMilli()) {
		return nil
	}
	if err := questionsWithdrawReason(q, []string{question.ID}, "coverage-reset"); err != nil {
		return err
	}
	current, err := q.db().ProblemLock(q.ctx(), id)
	if err != nil || current.State != "open" || deref(current.QuestionID) != question.ID {
		return err
	}
	return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{
		ID: id, Phase: ptr("new"), ClearQuestion: true, WakeOwner: true,
	})
}

func snoozeLoginCoverage(q *Request, p db.Problem, reset int64) error {
	if reset <= nowMs() {
		return fail(409, coverageResetPassed)
	}
	until := time.UnixMilli(reset)
	if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{
		ID: p.ID, Phase: ptr("snoozed"), SnoozedUntil: tsOf(&until), ClearQuestion: true,
		Note: ptr(coverageWaitOption),
	}); err != nil {
		return err
	}
	return audit(q, "problem:"+problemCode(p.Seq), "phase", p.Phase, "snoozed", auditExtra{ProjectID: p.ProjectID})
}

// problemTalkOp: a person's message to the problem's owner bot, in the problem's conversation (created on the first
// message), with the problem's line first so the bot knows what it is about.
func problemTalkOp(q *Request, r *contract.ProblemTalkRequest) (contract.ProblemTalkReply, error) {
	var out contract.ProblemTalkReply
	text := strings.TrimSpace(r.Text)
	if text == "" {
		return out, fail(400, "Enter a message")
	}
	p, err := problemFind(q, r.Id, "")
	if err != nil {
		return out, err
	}
	if p.OwnerBotID == nil {
		return out, fail(409, "No bot owns this problem: give a bot the duty first")
	}
	b, err := readBotFull(q, *p.OwnerBotID)
	if err != nil {
		return out, err
	}
	if err := botDirects(q, b.BotRecord); err != nil {
		return out, err
	}
	if err := botRunMayStart(q, b.BotRecord); err != nil {
		return out, err
	}
	dedup := ""
	if rid := strings.TrimSpace(deref(r.RequestId)); rid != "" {
		dedup = "problem:" + p.ID + ":" + rid
	}
	own, database, slow := strings.Cut(p.Text, databaseMark)
	cause := p.Cause
	if p.Rule == staleYoutrackRule {
		cause, own = staleYoutrackCause, staleYoutrackProblemBrief
	}
	head := fmt.Sprintf("About %s ×%d (cause %s, phase %s): %s\n\n", problemCode(p.Seq), p.Count, cause, p.Phase, cutRunes(own, 400))
	if slow {
		head += "What the database does:\n" + database + "\n\n"
	}
	_, sid, admitted, err := admitBotWake(q, &b, botWakeReq{Cause: "manual", DedupKey: dedup, Text: head + text, SentBy: director(q),
		Source: "problem", Thread: problemSubject(p.ID)})
	if err != nil {
		return out, err
	}
	return contract.ProblemTalkReply{Problem: problemOut(q, p), SessionId: sid, Admitted: admitted}, nil
}

const staleYoutrackProblemBrief = "YouTrack issues lack confirmed resolution. Open the Problem for the issue references."

const (
	dutyNewMinutes = 30 // duty.newMinutes
	dutyCause      = "duty:%s:down"
)

// problemCloseQuietWatch: the close reason of a watch whose term ended with no event in it.
const problemCloseQuietWatch = "quiet-watch"

// quietWatchNote: the note of a quiet-watch close, with the term and the last event.
func quietWatchNote(term time.Duration, seen time.Time) string {
	return fmt.Sprintf("Closed as quiet-watch: no event in the watch term of %s. Last event %s.",
		term, seen.UTC().Format(time.RFC3339))
}

// problemTaskCode: a task code inside a Problem's work.
var problemTaskCode = regexp.MustCompile(`(?i)\bT-[A-Z0-9]+-[0-9]+\b`)

// problemWorkOpenTask: whether work names an open task.
func problemWorkOpenTask(q *Request, work string) (bool, error) {
	codes := problemTaskCode.FindAllString(strings.ToUpper(work), -1)
	if len(codes) == 0 {
		return false, nil
	}
	return q.db().ProblemWorkOpenTask(q.ctx(), codes)
}

func problemWatchTerm() time.Duration {
	ttl := envMs("FLEET_PROBLEMS_WATCH_TTL_MS", int(problemWatchTTL.Milliseconds()))
	if ttl <= 0 {
		return problemWatchTTL
	}
	return ttl
}

// problemsWatch advances expired phases, records duty outages and escalates critical Problems that are due.
// A down duty bot has one unowned critical Problem that closes when it runs again.
func problemsWatch(q *Request) error {
	if err := refreshTaskDuplicateProblems(q); err != nil {
		return err
	}
	if err := q.db().ProblemsStale(q.ctx(), int32(problemStuckLimit/time.Hour)); err != nil {
		return err
	}
	now := time.Now()
	ttl := problemWatchTerm()
	before := tstz(now.Add(-ttl))
	quiet, err := q.db().ProblemsQuietWatch(q.ctx(), db.ProblemsQuietWatchParams{WatchBefore: before, TermSecs: ttl.Seconds()})
	if err != nil {
		return err
	}
	for _, w := range quiet {
		if err := problemsCloseIDsWithNote(q, []string{w.ID}, problemCloseQuietWatch, quietWatchNote(ttl, w.SeenAt)); err != nil {
			return err
		}
	}
	expired, err := q.db().ProblemsExpireWatching(q.ctx(), db.ProblemsExpireWatchingParams{WatchBefore: before, TermSecs: ttl.Seconds()})
	if err != nil {
		return err
	}
	snoozed, err := q.db().ProblemsExpireSnoozed(q.ctx())
	if err != nil {
		return err
	}
	idle, err := returnIdleProblems(q)
	if err != nil {
		return err
	}
	untaken, err := wakeUntakenHandUps(q)
	if err != nil {
		return err
	}
	if expired+snoozed+idle+untaken > 0 && q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	if err := syncStuckProblemClusters(q, now); err != nil {
		return err
	}
	if err := botBreaker(q, now); err != nil {
		return err
	}
	if err := botFailures(q); err != nil {
		return err
	}
	if err := problemsAdoptOwnerless(q); err != nil {
		return err
	}
	bots, err := q.db().ProblemDutyHealth(q.ctx())
	if err != nil {
		return err
	}
	for _, b := range bots {
		cause := fmt.Sprintf(dutyCause, b.ID)
		reason := ""
		switch {
		case b.Paused:
			// A paused bot is not down: its pause is the owner's, or the breaker's with its own problem.
		case b.WakesFailing:
			reason = "three runs in a row failed before they could work on its Problems, the last with " + firstString(b.LastFailure, "no reason recorded")
		case b.Failing > 0:
			reason = "its triggers fail"
		case b.OldestNew.Valid && now.Sub(b.OldestNew.Time) > dutyNewMinutes*time.Minute && (!b.LastRun.Valid || b.LastRun.Time.Before(b.OldestNew.Time)):
			reason = fmt.Sprintf("it has not run for %s while problems wait", now.Sub(b.OldestNew.Time).Round(time.Minute))
		}
		if reason == "" {
			if err := dutyRecovered(q, cause); err != nil {
				return err
			}
			continue
		}
		text := fmt.Sprintf("%s is not working: %s. %d problems wait for it. A PM can fix it or take the problems duty: tell one on Home.", b.Name, reason, b.Waiting)
		// Retain one down Problem with the current evidence while the duty is unavailable.
		const severity = contract.ProblemSeverityCritical
		dutyPayload := struct {
			BotID   string `json:"botId"`
			BotName string `json:"botName"`
			Waiting int32  `json:"waiting"`
		}{BotID: b.ID, BotName: b.Name, Waiting: b.Waiting}
		open, err := q.db().ProblemOpenByCause(q.ctx(), cause)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = problemRaise(q, "watchdog", Problem{Cause: cause, Text: text, Severity: severity, Unowned: true, Count: int64(b.Waiting), Data: dutyPayload})
		case err == nil:
			data, derr := problemData("watchdog", Problem{Cause: cause, Data: dutyPayload})
			if derr != nil {
				return derr
			}
			err = q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: open.ID, Tally: ptr(b.Waiting), Text: &text, Data: data, Severity: ptr(string(severity))})
			if err == nil {
				if fresh, gerr := q.db().ProblemGet(q.ctx(), open.ID); gerr == nil {
					err = syncOpenCauseQuestion(q, fresh, formatWatchdogQuestionText(fresh))
				}
			}
		}
		if err != nil {
			return err
		}
		if b.WakesFailing {
			// Its items stand on the coordinator's list with it, and closing it wakes the bot once (BotWakesAgain).
			down, err := q.db().ProblemOpenGet(q.ctx(), cause)
			if errors.Is(err, pgx.ErrNoRows) { // A disposition can keep the Problem closed during its cooldown.
				continue
			}
			if err != nil {
				return err
			}
			if err := holdProblem(q, down.ID, down.Seq, down.ProjectID, "fleet", "Repair what stops "+b.Name+" and close this Problem: that wakes it once. "+reason+"."); err != nil {
				return err
			}
		}
	}
	groupedIDs, err := reconcileUnavailableReaders(q, now)
	if err != nil {
		return err
	}
	due, err := q.db().ProblemsCriticalDue(q.ctx(), tstz(now.Add(-problemCriticalSLA)))
	if err != nil {
		return err
	}
	for _, p := range due {
		if p.Rule == subscriptionStallRule || p.Source == readerWatchSource || groupedIDs[p.ID] {
			continue
		}
		if err := escalateCriticalProblem(q, p); err != nil {
			return err
		}
	}
	return nil
}

// Withdraw the pre-existing Fleet notice while keeping its question history.
func withdrawUnwatchedCard(q *Request) error {
	open, err := q.db().QuestionOpenByCause(q.ctx(), unwatchedCause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return withdrawLifecycleDecision(q, open.ID, nil, "Unattended Problems remain on the waiting list")
}

const stuckClusterSource = "stuck-cluster"

func formatWatchdogQuestionText(p db.Problem) string {
	code := problemCode(p.Seq)
	var d struct {
		BotName string `json:"botName"`
	}
	_ = json.Unmarshal(p.Data, &d)
	if d.BotName != "" {
		return fmt.Sprintf("%s is not working while problems wait for it. Check %s; a PM can fix it or take the problems duty on Home. (%s, only you can do this)", d.BotName, code, code)
	}
	return fmt.Sprintf("A duty bot is not working while problems wait for it. Check %s; a PM can fix it or take the problems duty on Home. (%s, only you can do this)", code, code)
}

// Reconcile one durable wake per cluster through the regular Problems trigger.
// escalateCriticalProblem links the addressed decision in the same transaction as its admission.
// When re-raising a withdrawn decision on an open Problem, preserve the original decision's text,
// options and task/session linkage.
func deliveryRecoveryTaskFence(q *Request, source, cause string, rawData []byte) (cancelled, busy bool, err error) {
	if source != "task-recovery" {
		return false, false, nil
	}
	var data struct {
		TaskID string `json:"taskId"`
	}
	_ = json.Unmarshal(rawData, &data)
	if data.TaskID == "" || cause != taskRecoveryCause(data.TaskID, deliveryRecoveryCause) {
		return false, false, nil
	}
	var state db.TaskState
	err = withSavepoint(q, func(sub *Request) (err error) {
		state, err = sub.db().TaskStateShareNowait(sub.ctx(), data.TaskID)
		return err
	})
	if pgCode(err) == "55P03" {
		return false, true, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return state == db.TaskStateCancelled, false, nil
}

func escalateCriticalProblem(q *Request, p db.Problem) error {
	if cancelled, busy, err := deliveryRecoveryTaskFence(q, p.Source, p.Cause, p.Data); err != nil || cancelled || busy {
		return err
	}
	// Severity opens or updates the operational Problem. Only an existing,
	// confirmed authority request can be refreshed as an owner question.
	if p.QuestionID == nil || p.Source == readerWatchSource || p.Source == "watchdog" {
		return nil
	}
	prev, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if prev.Class == "information" || prev.Class == "coordinator" || isCriticalSLAQuestion(p, prev.AskedBy, prev.Options, prev.Data) ||
		prev.State != db.QuestionStateOpen || !questionNeedsCriticalNotification(p, prev.Data) {
		return nil
	}
	holder := deref(prev.AddressedTo)
	if holder == "" || strings.HasPrefix(holder, "bot:") {
		return nil
	}
	var recovery workStallDecision
	if err := lenientDecode(prev.Data, &recovery); err != nil {
		return err
	}
	if isDeliveryCancelDecision(prev, recovery) {
		return recoveryCardFault(q, p, prev.ID)
	}
	if recovery.ClosedChange != nil || recovery.StallEscalation && recovery.Escalation == "work-stall" && recovery.Key != nil {
		recipient := *q
		recipient.person = q.peopleSnapshot().person(holder)
		eligible, err := recoveryQuestionActions(&recipient, prev, recovery)
		if err != nil {
			return err
		}
		if len(eligible) == 0 {
			return recoveryCardFault(q, p, prev.ID)
		}
	}
	data, err := recordMap(prev.Data)
	if err != nil {
		return err
	}
	delete(data, "suppressTelegram")
	_, err = createProblemDecision(q, p, questionAsk{
		Kind: string(prev.Kind), Text: prev.Text, Options: prev.Options,
		AskedBy: prev.AskedBy, TaskID: deref(prev.TaskID),
		ProjectID: firstString(deref(prev.ProjectID), deref(p.ProjectID)),
		SessionID: prev.SessionID, Data: jsonBytes(data),
	}, holder)
	return err
}

func syncStuckProblemClusters(q *Request, now time.Time) error {
	clusters, err := q.db().ProblemStuckClusters(q.ctx(), db.ProblemStuckClustersParams{ObservedAt: tstz(now)})
	if err != nil {
		return err
	}
	open, err := q.db().ProblemsOpenOfSource(q.ctx(), stuckClusterSource)
	if err != nil {
		return err
	}
	unmatched := make(map[string]string, len(open))
	for _, p := range open {
		unmatched[p.Cause] = p.ID
	}
	for _, c := range clusters {
		cause := fmt.Sprintf("problem:stuck-cluster:%x", sha256.Sum256(jsonBytes([3]string{c.Project, c.Source, c.Reason})))
		id := unmatched[cause]
		if c.Victims < 2 || !c.Due && id == "" {
			continue // one stuck Problem is its own card
		}
		message := fmt.Sprintf("%d stuck Problems share the %s reason %q. Examples: %s. Investigate a shared fix and reconcile the affected Problems.",
			c.Victims, digestLabel(c.Source, 64), digestLabel(c.Reason, 220), clusterExamples(c.Examples))
		p := Problem{Cause: cause, Text: message, ProjectID: c.Project,
			Data: struct {
				Victims int64  `json:"victims"`
				Reason  string `json:"reason"`
			}{c.Victims, c.Reason}}
		if id == "" {
			if err := problemRaise(q, stuckClusterSource, p); err != nil {
				return err
			}
			continue
		}
		data, err := problemData(stuckClusterSource, p)
		if err != nil {
			return err
		}
		if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: id, Text: &p.Text, Data: data}); err != nil {
			return err
		}
		delete(unmatched, cause)
	}
	return problemsClear(q, slices.Collect(maps.Values(unmatched)), "Fewer than two of its Problems are stuck.")
}

// dutyRecovered: the bot works again: its down problem closes and the question, if still open, is withdrawn.
func dutyRecovered(q *Request, cause string) error {
	p, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return problemsClear(q, []string{p.ID}, "Its last run worked, or the bot is paused.")
}

const (
	breakerFactor      = 10.0 // breaker.factor
	breakerWindowMin   = 60   // breaker.window
	breakerFloor       = 20   // breaker.floor
	breakerCoolMinutes = 30   // breaker.coolMinutes
	burstCause         = "burst:%s"
)

// burstData: the breaker's state on its problem.
type burstData struct {
	Bot       string  `json:"bot"`
	Recent    int     `json:"recent"`
	Median    float64 `json:"median"`
	CoolMin   int     `json:"coolMinutes"`
	PausedAt  string  `json:"pausedAt,omitempty"`
	Probation string  `json:"probationUntil,omitempty"`
}

// botBreaker: the run-rate breaker (docs/designs/fleet-system-management.md, Run-rate breaker). A bot that started more
// than breakerFactor times its usual runs in the window (and at least breakerFloor) is paused and one problem without
// an owner names it; after the cool time the bot resumes on probation, and a trip within the window pauses it again
// for twice as long. A person who resumes it starts the probation too. The problem closes after a window under the
// threshold. No concurrency cap: only the rate trips it.
func botBreaker(q *Request, now time.Time) error {
	rates, err := q.db().BotRunRates(q.ctx(), db.BotRunRatesParams{WindowMinutes: breakerWindowMin, Floor: breakerFloor})
	if err != nil {
		return err
	}
	for _, b := range rates {
		cause := fmt.Sprintf(burstCause, b.ID)
		open, err := q.db().ProblemOpenGet(q.ctx(), cause)
		var held *db.Problem
		var st burstData
		if err == nil {
			held = &open
			_ = json.Unmarshal(open.Data, &st)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		usual := max(b.Median, 1) // a bot without a history counts as one run per hour
		recent := int(b.Recent)
		if held != nil && st.Probation != "" {
			// On probation only the runs since the resume count, not the burst it paused for.
			until, _ := time.Parse(time.RFC3339, st.Probation)
			since := until.Add(-breakerWindowMin * time.Minute)
			n, err := q.db().BotRunsSince(q.ctx(), db.BotRunsSinceParams{Bot: b.ID, Since: tsOf(&since)})
			if err != nil {
				return err
			}
			recent = int(n)
		}
		tripped := recent >= breakerFloor && float64(recent) > breakerFactor*usual
		ours := b.Paused && b.PausedBy == "fleet:burst"
		switch {
		case ours && held == nil:
			// Its burst problem went (closed by a person): the breaker's pause goes with it.
			if err := q.db().BotBreakerPause(q.ctx(), db.BotBreakerPauseParams{ID: b.ID, Paused: false}); err != nil {
				return err
			}
			if err := problemsAdoptOnResume(q, b.ID); err != nil {
				return err
			}
			if err := audit(q, "bot:"+b.ID, "paused", true, false, auditExtra{Reason: "burst problem closed"}); err != nil {
				return err
			}
		case held != nil && !b.Paused && st.Probation == "":
			// A person resumed it: probation from the resume. Before the trip, so the burst it paused for cannot pause it again.
			st.PausedAt, st.Probation = "", b.UnpausedAt.Time.Add(breakerWindowMin*time.Minute).UTC().Format(time.RFC3339)
			if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: held.ID, Tally: &held.Count, ObservedAt: tsOf(&now), Data: jsonBytes(st)}); err != nil {
				return err
			}
		case tripped && !b.Paused:
			cool := breakerCoolMinutes
			if held != nil && st.Probation != "" {
				cool = max(st.CoolMin, breakerCoolMinutes) * 2 // tripped again on probation
			}
			if err := q.db().BotBreakerPause(q.ctx(), db.BotBreakerPauseParams{ID: b.ID, Paused: true}); err != nil {
				return err
			}
			if err := audit(q, "bot:"+b.ID, "paused", false, true, auditExtra{Reason: "burst"}); err != nil {
				return err
			}
			st = burstData{Bot: b.ID, Recent: recent, Median: b.Median, CoolMin: cool, PausedAt: now.UTC().Format(time.RFC3339)}
			text := fmt.Sprintf("%s started %d runs in the last hour, %.0f times its usual %.0f: Fleet paused it for %d minutes. Its running turns finish; resume it on its page or tell a PM.",
				b.Name, recent, float64(recent)/usual, usual, cool)
			if _, err := problemRaiseID(q, "breaker", Problem{Cause: cause, Text: text, RefreshText: true, Unowned: true, Data: st}); err != nil {
				return err
			}
		case held != nil && ours && st.PausedAt != "":
			at, _ := time.Parse(time.RFC3339, st.PausedAt)
			if now.Before(at.Add(time.Duration(st.CoolMin) * time.Minute)) {
				continue
			}
			if err := q.db().BotBreakerPause(q.ctx(), db.BotBreakerPauseParams{ID: b.ID, Paused: false}); err != nil {
				return err
			}
			if err := problemsAdoptOnResume(q, b.ID); err != nil {
				return err
			}
			if err := audit(q, "bot:"+b.ID, "paused", true, false, auditExtra{Reason: "burst probation"}); err != nil {
				return err
			}
			st.PausedAt, st.Probation = "", now.Add(breakerWindowMin*time.Minute).UTC().Format(time.RFC3339)
			if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: held.ID, Tally: &held.Count, ObservedAt: tsOf(&now), Data: jsonBytes(st)}); err != nil {
				return err
			}
		case held != nil && !b.Paused && st.Probation != "":
			until, _ := time.Parse(time.RFC3339, st.Probation)
			if now.After(until) && !tripped {
				if err := problemsClear(q, []string{held.ID}, "The bot ran at its usual rate for a full window."); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// botFailures: a bot's conversations whose latest run failed, by plain cause, are that bot's problems
// (run-failed:<bot>:<cause>, ×N), not cards on a person's Home; a cause gone closes its problem.
func botFailures(q *Request) error {
	rows, err := q.db().BotFailedSessions(q.ctx())
	if err != nil {
		return err
	}
	type key struct{ bot, cause string }
	agg := map[key]*Problem{}
	n := map[key]int{}
	order := []key{}
	for _, r := range rows {
		if r.LaunchProblem != "" && workProblem(r.Cause) == r.LaunchProblem {
			continue
		}
		c := contract.PlainCause(r.Cause, "")
		k := key{r.BotID, c.Cause}
		if agg[k] == nil {
			agg[k] = &Problem{Cause: "run-failed:" + r.BotID + ":" + c.Cause, Owner: r.BotID, RefreshText: true}
			order = append(order, k)
		}
		n[k] += int(r.N)
		agg[k].Text = fmt.Sprintf("%s's conversations failed: %s (%d).", r.Name, strings.TrimSuffix(c.Text, "."), n[k])
	}
	current := make([]Problem, 0, len(order))
	for _, k := range order {
		current = append(current, *agg[k])
	}
	return problemsSet(q, "bot-failures", "^run-failed:", current)
}

const taskDuplicatesSource = "task-duplicates"
const taskDuplicatesCause = "problem:task-duplicates:"

func recordTaskDuplicates(q *Request, id, project string, matches []db.TaskSimilarOpenRow) error {
	anchor := matches[0].ID
	for _, task := range matches {
		if task.DuplicateAnchor != nil {
			anchor = *task.DuplicateAnchor
			break
		}
	}
	ids := []string{id}
	for _, task := range matches {
		ids = append(ids, task.ID)
	}
	if err := q.db().TaskDuplicateAttach(q.ctx(), db.TaskDuplicateAttachParams{Anchor: &anchor, Ids: ids}); err != nil {
		return err
	}
	cause := taskDuplicatesCause + anchor
	if closed, err := q.db().TaskDuplicateManuallyClosed(q.ctx(), cause); err != nil || closed {
		return err
	}
	members, err := q.db().TaskDuplicateMembers(q.ctx(), &anchor)
	if err != nil {
		return err
	}
	return problemRaise(q, taskDuplicatesSource, Problem{
		Cause: cause, ProjectID: project, Text: taskDuplicateText(members),
		Count: int64(len(members)), RefreshText: true,
	})
}

func taskDuplicateText(members []db.TaskDuplicateMembersRow) string {
	lines := make([]string, 0, len(members))
	for _, task := range members {
		creator := deref(task.CreatedBy)
		if creator == "" {
			creator = "unknown"
		}
		started := "no agent run started"
		if task.Started {
			started = "agent run started"
		}
		lines = append(lines, fmt.Sprintf("%s (created by %s, %s)", taskReference(task.ID, task.Code), creator, started))
	}
	return fmt.Sprintf("Tasks with the same title: %s. Review them and cancel the newer one if it is not needed.", strings.Join(lines, ", "))
}

func refreshTaskDuplicateProblem(q *Request, anchor string) error {
	p, err := q.db().ProblemOpenByCause(q.ctx(), taskDuplicatesCause+anchor)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	members, err := q.db().TaskDuplicateMembers(q.ctx(), &anchor)
	if err != nil {
		return err
	}
	open := 0
	for _, task := range members {
		if task.IsOpen != nil && *task.IsOpen {
			open++
		}
	}
	if open <= 1 {
		return problemsClear(q, []string{p.ID}, "At most one of the similar tasks is open.")
	}
	return q.db().TaskDuplicateProblemRefresh(q.ctx(), db.TaskDuplicateProblemRefreshParams{ID: p.ID, Text: taskDuplicateText(members)})
}

func refreshTaskDuplicateProblems(q *Request) error {
	open, err := q.db().TaskDuplicateProblems(q.ctx())
	if err != nil {
		return err
	}
	for _, cause := range open {
		if err := refreshTaskDuplicateProblem(q, strings.TrimPrefix(cause, taskDuplicatesCause)); err != nil {
			return err
		}
	}
	return nil
}
