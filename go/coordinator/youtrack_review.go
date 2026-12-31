package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"slices"

	"fleet/contract"
	"fleet/coordinator/db"
)

type youtrackReviewWork struct {
	issue        youtrackIssue
	observations []youtrackAgreementObservationV1
}

func (w youtrackReviewWork) apply(ctx context.Context, a *App, call youtrackCall, b db.YoutrackBinding) error {
	if b.ProjectID != "fleet" || b.RemoteProjectKey != "FLT" || os.Getenv("FLEET_YOUTRACK_FLT_REVIEW") != "1" ||
		!slices.ContainsFunc(w.observations, func(o youtrackAgreementObservationV1) bool { return o.Verdict != youtrackAgreementUnknown }) {
		return nil
	}
	type receipt struct {
		IssueKey  string           `json:"issueKey"`
		Tagged    bool             `json:"tagged"`
		Owned     bool             `json:"owned"`
		Bases     []string         `json:"bases"`
		Revisions map[string]int32 `json:"revisions"`
	}
	params := map[string]string{"issue": w.issue.ID}
	// A fresh provider read precedes each attempt, also after an uncertain POST.
	// The provider checks the issue revision and changes the tag and its receipt together.
	state, err := youtrackRead[receipt](ctx, call, "handoff_review_read", params)
	if err != nil {
		return err
	}
	if state.IssueKey != w.issue.Key || state.Bases == nil {
		return fail(503, "YouTrack review receipt is incomplete")
	}
	if state.Tagged && !state.Owned && len(state.Bases) == 0 {
		return nil
	}
	if len(state.Bases) == 0 && !slices.ContainsFunc(w.observations, func(o youtrackAgreementObservationV1) bool {
		return o.Verdict == youtrackAgreementDiscrepancy
	}) {
		return nil
	}
	if err := youtrackLiveCommentGrant(ctx, a, b); err != nil {
		return err
	}
	planIDs := make([]string, 0, len(w.observations))
	for _, observation := range w.observations {
		planIDs = append(planIDs, observation.PlanID)
	}
	slices.Sort(planIDs)
	var line contract.CallLine
	sent := false
	// Serialize the provider write with revision commits on these anchors.
	// A Store retry must never repeat an uncertain external write.
	err = a.store.Write(ctx, nil, nil, func(q *Request) error {
		if sent {
			return fail(503, "YouTrack review write requires readback")
		}
		for _, id := range planIDs {
			if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
				return err
			}
		}
		rows, err := q.db().YoutrackCardPlans(q.ctx(), db.YoutrackCardPlansParams{BindingID: b.ID, IssueID: w.issue.ID})
		if err != nil {
			return err
		}
		if len(rows) != len(w.observations) {
			return fail(409, "YouTrack review plans changed")
		}
		base := youtrackAgreementObservationV1{Version: 1, IssueID: w.issue.ID, IssueKey: w.issue.Key,
			IssueUpdated: w.issue.Updated, IssueState: youtrackIssueState(w.issue)}
		prefix := youtrackAgreementSource + ":" + b.ID + ":" + w.issue.ID + ":"
		for i, row := range rows {
			var plan fplanSnapshot
			if err := json.Unmarshal(row.Snapshot, &plan); err != nil {
				return err
			}
			if err := fplanProjectStatus(q, &plan); err != nil {
				return err
			}
			current := youtrackAgreementObservation(base, prefix, plan, w.issue.Resolved)
			if !bytes.Equal(jsonBytes(current), jsonBytes(w.observations[i])) {
				return fail(409, "YouTrack review plan observation changed")
			}
		}
		sent = true
		line = call(q.ctx(), "handoff_review_apply", map[string]any{
			"issue": w.issue.ID, "issueKey": w.issue.Key, "issueUpdated": w.issue.Updated, "observations": w.observations,
		})
		return nil
	})
	if err != nil {
		return err
	}

	readback, err := youtrackRead[receipt](ctx, call, "handoff_review_read", params)
	applied, ok := jsonAs[receipt](line.Output)
	if err != nil || line.Outcome != contract.CallOutcomeOk || !ok || applied.IssueKey != w.issue.Key ||
		readback.IssueKey != applied.IssueKey || readback.Tagged != applied.Tagged || readback.Owned != applied.Owned ||
		!slices.Equal(readback.Bases, applied.Bases) || !maps.Equal(readback.Revisions, applied.Revisions) {
		return fail(503, "YouTrack review routing was not confirmed")
	}
	return nil
}
