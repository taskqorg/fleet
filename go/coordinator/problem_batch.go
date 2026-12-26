package main

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("problems_batch_close", problemsBatchClose)
	opGates["problems_batch_close"] = func(q *Request) error {
		if strings.HasPrefix(q.agent, "execution:") {
			return fail(403, "Batch close requires Fleet administration access outside a managed run")
		}
		return nil
	}
}

func problemsBatchClose(q *Request, r *contract.ProblemsBatchCloseRequest) (contract.ProblemsBatchCloseReply, error) {
	out := contract.ProblemsBatchCloseReply{
		AffectedIds: []string{}, QuestionIds: []string{}, TaskWakeProblemIds: []string{},
		SuppressedBotIds: []string{}, ProtectedIds: []string{},
	}
	reason := strings.TrimSpace(r.Reason)
	if reason == "" || len(r.Ids) == 0 {
		return out, fail(400, "Specify Problem IDs and a disposition reason")
	}
	if !r.Preview && deref(r.PreviewToken) == "" {
		return out, fail(400, "Preview the batch first and supply its previewToken")
	}
	var rows []db.Problem
	seen := map[string]bool{}
	for _, ref := range r.Ids {
		p, err := problemFind(q, ref, "")
		if err != nil {
			return out, err
		}
		if !seen[p.ID] {
			seen[p.ID] = true
			rows = append(rows, p)
		}
	}
	slices.SortFunc(rows, func(a, b db.Problem) int { return strings.Compare(a.ID, b.ID) })
	if !r.Preview {
		if err := acquireTxLock(q, DISPATCH); err != nil {
			return out, err
		}
		ids := make([]string, 0, len(rows))
		for _, p := range rows {
			ids = append(ids, p.ID)
		}
		locked, err := q.db().ProblemsBatchRows(q.ctx(), ids)
		if err != nil {
			return out, err
		}
		if len(locked) != len(rows) {
			return out, fail(409, "The Problem batch changed. Preview it again")
		}
		rows = locked
	}
	override := isTrue(r.OverrideFences)
	var snapshot []db.Problem
	for _, p := range rows {
		if p.State != "open" {
			continue
		}
		snapshot = append(snapshot, p)
		protected := p.Source == "task-recovery" || p.StallStage != nil ||
			p.Source == publishingBlockerSource && jsonPathString(p.Data, "delivery.reason") == contract.ForgePermissionDenied
		if protected {
			out.ProtectedIds = append(out.ProtectedIds, p.ID)
		}
		if bot, ok := strings.CutPrefix(strings.TrimSuffix(p.Cause, ":down"), "duty:"); ok {
			out.SuppressedBotIds = append(out.SuppressedBotIds, bot)
		}
		out.AffectedIds = append(out.AffectedIds, p.ID)
	}
	asked, err := q.db().ProblemQuestionIDs(q.ctx(), out.AffectedIds)
	if err != nil {
		return out, err
	}
	stale, err := q.db().StaleLifecycleDecisions(q.ctx(), db.StaleLifecycleDecisionsParams{
		ProblemIds: out.AffectedIds, ClosingProblems: true,
	})
	if err != nil {
		return out, err
	}
	for _, card := range stale {
		out.QuestionIds = append(out.QuestionIds, card.ID)
	}
	out.QuestionIds = append(out.QuestionIds, asked...)
	for _, p := range snapshot {
		if p.QuestionID == nil || p.Source != publishingBlockerSource {
			continue
		}
		card, err := q.db().TaskQuestion(q.ctx(), *p.QuestionID)
		if err != nil {
			return out, err
		}
		if _, ok := deliveryAuthorityOf(card.Data); ok && card.State == db.QuestionStateOpen {
			out.QuestionIds = append(out.QuestionIds, card.ID)
		}
	}
	slices.Sort(out.QuestionIds)
	out.QuestionIds = slices.Compact(out.QuestionIds)
	slices.Sort(out.SuppressedBotIds)
	out.SuppressedBotIds = slices.Compact(out.SuppressedBotIds)
	out.TaskWakeProblemIds = out.AffectedIds
	out.PreviewToken = fmt.Sprintf("%x", sha256.Sum256(jsonBytes([]any{
		actor(q, ""), r.Disposition, reason, override, snapshot, out,
	})))
	if !r.Preview {
		if !override && len(out.ProtectedIds) > 0 {
			return out, fail(409, "The batch contains active control-plane fences. Preview again with overrideFences to close them explicitly")
		}
		if *r.PreviewToken != out.PreviewToken {
			return out, fail(409, "The Problem batch changed. Preview it again")
		}
	}
	for _, id := range out.QuestionIds {
		if !r.Preview {
			state, err := q.db().QuestionLockState(q.ctx(), id)
			if err != nil {
				return out, err
			}
			if state != db.QuestionStateOpen {
				return out, fail(409, "A linked question changed. Preview the Problem batch again")
			}
		}
		row, err := q.db().TaskQuestion(q.ctx(), id)
		if err != nil {
			return out, err
		}
		if err := checkProblemCloseQuestion(q, row); err != nil {
			return out, err
		}
	}
	if r.Preview {
		return out, nil
	}
	if err := closeProblems(q, out.AffectedIds, string(r.Disposition), reason, reason, problemDispositionHours, true); err != nil {
		return out, err
	}
	if err := questionsWithdrawReason(q, out.QuestionIds, reason); err != nil {
		return out, err
	}
	out.Applied = true
	return out, nil
}
