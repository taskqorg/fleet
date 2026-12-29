package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("delivery_proof_reconcile", deliveryProofReconcile)
}

// Identify the proof without snapshot age, CI progress or live-check rekeys.
// Closure and merge are separate facts even if the published head stays put.
func deliveryProofFingerprint(pr deliveryMergedPR) string {
	if pr.URL == "" || !validCommitSHA(pr.HeadSHA) {
		return ""
	}
	state := "open"
	switch {
	case pr.MergedAt != "" && validCommitSHA(pr.MergeSHA):
		state = "merged"
	case pr.Stage == "closed":
		state = "closed"
	}
	return frameHash([]string{strings.ToLower(pr.URL), strings.ToLower(pr.HeadSHA), state, strings.ToLower(pr.MergeSHA)})
}

func deliveryProofVerdict(q *Request, t db.Task, fingerprint string) (db.DeliveryProofVerdictRow, error) {
	if fingerprint == "" || t.ProjectID == nil {
		return db.DeliveryProofVerdictRow{}, nil
	}
	row, err := q.db().DeliveryProofVerdict(q.ctx(), db.DeliveryProofVerdictParams{
		ProjectID: *t.ProjectID, Target: "task:" + t.ID, Fingerprint: fingerprint,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return row, err
}

func deliveryProofReconcile(q *Request, req *contract.DeliveryProofReconcileRequest) (contract.DeliveryProofReconcileReply, error) {
	out := contract.DeliveryProofReconcileReply{Anomalies: []contract.DeliveryProofAnomaly{}}
	id, fingerprint := deref(req.TaskId), deref(req.ProofFingerprint)
	reason := strings.TrimSpace(deref(req.Reason))
	if req.Preview {
		if req.Verdict != nil || req.Reason != nil || req.ProofFingerprint != nil {
			return out, fail(400, "Preview takes a project and optional taskId")
		}
		deliveryMu.Lock()
		snapshot := deliveryLast
		deliveryMu.Unlock()
		err := q.app.store.Read(q.ctx(), q, func(sub *Request) error {
			out.Anomalies = out.Anomalies[:0]
			rows, err := sub.db().TaskStallSignals(sub.ctx(), taskStallSignalParams(time.Now(), req.TaskId))
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.StallKind != deliveryProofStall || deref(row.ProjectID) != req.ProjectId {
					continue
				}
				t, err := taskLoad(sub, row.TaskID)
				if err != nil {
					return err
				}
				anomaly, _, _, err := inspectDeliveryProof(sub, t, snapshot)
				if err != nil {
					return err
				}
				anomaly.Since = row.Since.Time.UnixMilli()
				out.Anomalies = append(out.Anomalies, anomaly)
			}
			return nil
		})
		return out, err
	}
	if byAgent(q) || !mayEditProject(q) {
		return out, fail(403, "A project operator acting directly must record the verdict")
	}
	if id == "" || fingerprint == "" || req.Verdict == nil || reason == "" || len([]rune(reason)) > 4000 {
		return out, fail(400, "Settlement requires taskId, proofFingerprint, verdict and a reason of 1 to 4000 characters")
	}
	var change forgeChange
	var initialProof []byte
	err := q.app.store.Read(q.ctx(), q, func(sub *Request) error {
		t, err := deliveryReconcileTask(sub, req.ProjectId, id)
		if err != nil {
			return err
		}
		if found, err := readDeliveryVerdict(sub, t, req, reason, &out); err != nil || found {
			return err
		}
		_, proof, pr, err := inspectDeliveryProof(sub, t, deliveryState{})
		if err != nil {
			return err
		}
		initialProof = proof.Proof
		change, err = reconcileProofSubject(sub, t, proof, pr, fingerprint)
		return err
	})
	if err != nil || out.AuditId != nil {
		return out, err
	}
	live := readForgeChange(q.ctx(), q.app, change)
	if live.err != nil {
		return out, fail(409, "Live provider readback failed: "+truncateRunes(live.err.Error(), 500))
	}
	if !validCommitSHA(live.pr.HeadSHA) {
		return out, fail(409, "Live provider readback did not identify the exact head")
	}
	err = q.app.store.Write(q.ctx(), q, nil, func(sub *Request) error {
		if err := sub.db().TaskLifecycleLock(sub.ctx(), id); err != nil {
			return err
		}
		t, err := deliveryReconcileTask(sub, req.ProjectId, id)
		if err != nil {
			return err
		}
		if !mayEditProject(sub) {
			return fail(403, "Project operator authority changed")
		}
		if found, err := readDeliveryVerdict(sub, t, req, reason, &out); err != nil || found {
			return err
		}
		anomaly, proof, pr, err := inspectDeliveryProof(sub, t, deliveryState{})
		if err != nil {
			return err
		}
		current, err := reconcileProofSubject(sub, t, proof, pr, fingerprint)
		if err != nil {
			return err
		}
		if current != change || deliveryProofObservedAt(proof).After(live.at) || !bytes.Equal(initialProof, proof.Proof) ||
			t.State != db.TaskStateWaiting || t.AcceptedAt != nil {
			return fail(409, "The task or its proof changed during the provider read")
		}
		publication, err := sub.db().TaskLatestPublishedPR(sub.ctx(), id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if publication.PublishedAt.After(live.at) {
			return fail(409, "A new publication was recorded during the provider read")
		}
		if publication.PublishedAt.After(proof.StageSince) &&
			(publication.Number != change.number || !strings.EqualFold(publication.Repo, change.ref.Slug) ||
				!strings.EqualFold(publication.Host, change.ref.Host)) {
			return fail(409, "The task has a newer publication for another change")
		}
		rows, err := sub.db().TaskStallSignals(sub.ctx(), taskStallSignalParams(time.Now(), &id))
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rows, func(row db.TaskStallSignalsRow) bool { return row.StallKind == deliveryProofStall })
		if i < 0 {
			return fail(409, "The task no longer has a delivery-proof stall")
		}
		anomaly.Since = rows[i].Since.Time.UnixMilli()
		if string(*req.Verdict) == "superseded" {
			publications, err := sub.db().DeliveryReplacementPublications(sub.ctx(), []string{req.ProjectId})
			if err != nil {
				return err
			}
			for _, publication := range publications {
				if publication.TaskID == t.ID && (publication.Number != change.number ||
					!strings.EqualFold(publication.Repo, change.ref.Slug) || !strings.EqualFold(publication.Host, change.ref.Host) ||
					!strings.EqualFold(publication.HeadSha, live.pr.HeadSHA)) {
					return fail(409, "The replacement head must first be recorded by managed publishing")
				}
			}
		}
		if err := deliveryReconcileReady(sub, t, string(*req.Verdict)); err != nil {
			return err
		}
		if err := applyDeliveryProofVerdict(sub, t, pr, live, string(*req.Verdict), reason); err != nil {
			return err
		}
		verdict := deliveryReconcileVerdict{Verdict: string(*req.Verdict), Reason: reason, Anomaly: anomaly, Provider: live.pr, ReadAt: live.at}
		verdict.ProblemID, err = problemRaiseID(sub, "delivery-proof-reconcile", Problem{
			Cause: "delivery-proof-reconcile:" + t.ID + ":" + fingerprint, ProjectID: req.ProjectId,
			Text: fmt.Sprintf("%s. %s. %s Reason: %s", firstString(deref(t.Code), t.Title),
				deliveryVerdictLabel(verdict.Verdict), anomaly.Message, reason),
			Data: struct {
				TaskID string `json:"taskId"`
				deliveryReconcileVerdict
			}{t.ID, verdict},
		})
		if err != nil {
			return err
		}
		auditID, err := auditChange(sub, "task:"+t.ID, "delivery-proof-reconcile:"+fingerprint, pr, verdict,
			auditExtra{ProjectID: t.ProjectID, Reason: reason})
		if err == nil {
			out.AuditId, out.ProblemId = &auditID, &verdict.ProblemID
		}
		return err
	})
	return out, err
}

type deliveryReconcileVerdict struct {
	Verdict   string                        `json:"verdict"`
	Reason    string                        `json:"reason"`
	ProblemID string                        `json:"problemId,omitempty"`
	Anomaly   contract.DeliveryProofAnomaly `json:"anomaly"`
	Provider  deliveryMergedPR              `json:"provider"`
	ReadAt    time.Time                     `json:"readAt"`
}

func readDeliveryVerdict(q *Request, t db.Task, req *contract.DeliveryProofReconcileRequest, reason string, out *contract.DeliveryProofReconcileReply) (bool, error) {
	row, err := deliveryProofVerdict(q, t, deref(req.ProofFingerprint))
	if err != nil || row.ID == "" {
		return false, err
	}
	var verdict deliveryReconcileVerdict
	if err := json.Unmarshal(row.Value, &verdict); err != nil {
		return false, err
	}
	if verdict.Verdict != string(*req.Verdict) || verdict.Reason != reason {
		return false, fail(409, "This proof fingerprint already has an immutable verdict")
	}
	out.AuditId, out.ProblemId = &row.ID, &verdict.ProblemID
	return true, nil
}

func deliveryReconcileTask(q *Request, project, id string) (db.Task, error) {
	t, err := taskLoad(q, id)
	if errors.Is(err, errNotFound) || err == nil && deref(t.ProjectID) != project {
		return t, fail(404, "No visible task in this project")
	}
	return t, err
}

func reconcileProofSubject(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR, fingerprint string) (forgeChange, error) {
	if proof.TaskID == "" || deliveryProofFingerprint(pr) != fingerprint ||
		!deliveryRepositoryAllowed(deliveryPolicyForProject(q, deref(t.ProjectID)), pr) {
		return forgeChange{}, fail(409, "The linked change has new evidence. Refresh the installation details before deciding.")
	}
	return proofForgeChange(proof, pr), nil
}

func deliveryReconcileReady(q *Request, t db.Task, verdict string) error {
	d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
	if err != nil {
		return err
	}
	if err := d.ready(); err != nil {
		return err
	}
	latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	action := reconcileDeliveryProof
	if verdict == "accepted_with_gap" && d.autoAccept(false) {
		if err := installedDispositionReady(q, t); err != nil {
			return err
		}
		action = "complete_with_gap"
	}
	return recoveryControlReady(q, t, latest, "delivery", action, false, false)
}

func applyDeliveryProofVerdict(q *Request, t db.Task, old deliveryMergedPR, live forgeChangeRead, verdict, reason string) error {
	pr := live.pr
	switch verdict {
	case "accepted_with_gap":
		if pr.Stage != "merged" || pr.HeadSHA != old.HeadSHA || !validCommitSHA(pr.MergeSHA) ||
			pr.MergeSHA != old.MergeSHA || pr.MergedAt != old.MergedAt || !taskDeliveryInstalled(old) {
			return fail(409, fmt.Sprintf("%s The forge shows %s with head %s and merge %s.",
				installedChangeLabel(old), pr.Stage, pr.HeadSHA, pr.MergeSHA))
		}
		d, err := evaluateInstalledDisposition(q, t, nil, time.Now())
		if err != nil {
			return err
		}
		if !d.autoAccept(false) {
			if !q.person.Owner || !mayAcceptInstalledGap(q, t, old) {
				return fail(403, "Only the Fleet owner may waive missing evidence here. Request an offer to review the installed change.")
			}
			current, gap, err := installedHumanOffer(q, t, false)
			if err != nil {
				return err
			}
			if gap == "" || !sameDeliveryRef(&current, &old) {
				return fail(409, installedChangeLabel(old)+" No missing evidence was found for a waiver. Request ordinary acceptance.")
			}
			detail := gap + " Owner's reason: " + reason
			if err := acceptTaskResult(q, t.ID, actor(q, "operator"), nil, acceptanceBasis{
				delivery: &current, gap: true, gapDetail: detail,
			}); err != nil {
				return err
			}
			return recordDeliveredGap(q, t, deliveredGap{delivery: current, kind: "human_acceptance", detail: detail})
		}
		plan, err := planRecoveryDeliveredGapFor(q, t, nil)
		if err == nil && unseenGap(plan.gap) {
			err = fail(409, "The check waits for an event that has not happened yet. Use problem_recover complete_with_gap and name it in notOccurred.")
		}
		if err != nil {
			return err
		}
		plan.detail = strings.TrimSpace(plan.detail + " " + reason)
		if err := completeDeliveredWithGap(q, t, plan); err != nil {
			return err
		}
		settled, err := taskLoad(q, t.ID)
		if err == nil && (settled.State != db.TaskStateCompleted || settled.AcceptedAt == nil) {
			return fail(409, "The ordinary acceptance policy cannot complete this task with a gap")
		}
		return err
	case "superseded":
		if !openRecoveryDeliveryStage(contract.DeliveryStage(old.Stage)) || old.MergedAt != "" ||
			pr.Stage != "open" || pr.HeadSHA == old.HeadSHA || pr.Branch != old.Branch {
			return fail(409, "The provider must show a replacement head on the same open change")
		}
		pr.Stage = string(contract.DeliveryStagePrOpen)
		if err := retainTaskDeliveryObservation(q, t, pr, true, live.at); err != nil {
			return err
		}
		updated, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
		if err != nil {
			return err
		}
		replacement, err := retainedDelivery(updated)
		if err != nil {
			return err
		}
		if replacement.HeadSHA != pr.HeadSHA {
			return fail(409, "The replacement proof could not be retained")
		}
		_, err = taskTransition(q, t.ID, "blocked", awaitingDeliveryProof)
		return err
	case "invalidated":
		if old.MergedAt != "" || old.Delivered || pr.Stage != "closed" || pr.HeadSHA != old.HeadSHA {
			return fail(409, "The provider must show the retained head closed without a merge")
		}
		if err := retainTaskDelivery(q, t, pr, live.at); err != nil {
			return err
		}
		_, err := taskTransition(q, t.ID, "blocked", awaitingRecovery)
		return err
	default:
		return fail(400, "Unknown proof verdict")
	}
}

// inspectDeliveryProof is read-only. Snapshot entries can explain a missing
// retained proof but do not supply authority to settle it.
func inspectDeliveryProof(q *Request, t db.Task, snapshot deliveryState) (contract.DeliveryProofAnomaly, db.TaskDeliveryResult, deliveryMergedPR, error) {
	out := contract.DeliveryProofAnomaly{TaskId: t.ID, Code: t.Code}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, proof, deliveryMergedPR{}, err
	}
	if proof.TaskID == "" || deref(proof.ProjectID) != deref(t.ProjectID) {
		out.Predicate, out.Message = "delivery_proof_missing", "No delivery proof is retained for this task"
		refs, err := taskExactChanges(q, t)
		if err != nil {
			return out, proof, deliveryMergedPR{}, err
		}
		if len(refs) == 1 {
			c := refs[0]
			key := c.ref.Slug
			if c.ref.Provider == "gitlab" {
				key = "gitlab:" + c.ref.Host + "/" + key
			}
			accessible, err := exactChangeReadAvailable(q, c)
			if err != nil {
				return out, proof, deliveryMergedPR{}, err
			}
			if !accessible {
				out.Predicate, out.Message = "missing_tool_access", "No usable forge connection is granted for this change"
			}
			if repo := snapshot.repos[key]; repo != nil && slices.Contains(repo.projects, c.project) {
				if repo.problem != "" {
					out.Message += ". Last repository observation: " + repo.problem
					if isForgeAuthorityObservationReason(repo.problem) {
						out.Predicate = "missing_tool_access"
					}
				}
				for _, pr := range repo.delivered {
					if pr.Number == c.number {
						out.PrUrl, out.Stage = &pr.URL, &pr.Stage
						break
					}
				}
				for _, it := range repo.items {
					if it.Number == c.number && out.Stage == nil {
						out.PrUrl, out.Stage = &it.Url, ptr(string(it.Stage))
						break
					}
				}
			}
		}
		return out, proof, deliveryMergedPR{}, nil
	}
	pr, err := scopedRetainedDelivery(q, proof)
	if err != nil {
		return out, proof, pr, err
	}
	out.ProofFingerprint = optStr(deliveryProofFingerprint(pr))
	out.PrUrl, out.Stage = optStr(pr.URL), optStr(pr.Stage)
	out.Predicate, out.Message, err = deliveryProofBlocker(q, t, proof, pr)
	if errors.Is(err, errAcceptancePolicy) {
		out.Predicate, out.Message, err = "other_refusal", err.Error(), nil
	}
	if err == nil && taskDeliveryInstalled(pr) {
		out.Message = installedChangeLabel(pr) + " " + out.Message
	}
	return out, proof, pr, err
}

func deliveryVerdictLabel(verdict string) string {
	switch verdict {
	case "accepted_with_gap":
		return "Installed change accepted with missing evidence"
	case "superseded":
		return "A new head replaced the previous head on the same open change"
	default:
		return "The forge confirmed the change closed without merging"
	}
}

func deliveryProofBlocker(q *Request, t db.Task, proof db.TaskDeliveryResult, pr deliveryMergedPR) (string, string, error) {
	req, err := taskAcceptancePolicy(t)
	if err != nil {
		return "", "", err
	}
	policy := deliveryPolicyForProject(q, deref(t.ProjectID))
	if !deliveryRepositoryAllowed(policy, pr) {
		return "delivery_proof_missing", "The retained repository is outside the current project configuration", nil
	}
	if !taskSelectsRetainedDelivery(t, req, pr, policy) {
		return "destination_prose_mismatch", "The retained change does not match the task’s current PR selector", nil
	}
	if !pr.Delivered {
		return "delivery_proof_missing", "The retained change has no qualifying delivery observation", nil
	}
	check, err := taskLiveCheck(t)
	if err != nil {
		return "", "", err
	}
	if check != "" {
		key := deliveryCheckKey(t.ID, check, pr)
		verified, err := taskDeliveryVerified(q, t, check, pr)
		if err != nil {
			return "", "", err
		}
		if !verified {
			if proof.VerificationKey != key {
				return "live_check_unverified", "The required live check changed after the delivery was recorded", nil
			}
			attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), key)
			if err != nil {
				return "", "", err
			}
			reports, err := q.db().TaskDeliveryGapReports(q.ctx(), db.TaskDeliveryGapReportsParams{TaskID: t.ID, Key: key})
			if err != nil {
				return "", "", err
			}
			for _, id := range reports {
				row, err := q.db().ExecutionByID(q.ctx(), id)
				if err != nil {
					return "", "", err
				}
				e, err := executionAs[agentExecution](row)
				if err != nil {
					return "", "", err
				}
				if hasDeliveryGapReport(&e, key) && *e.Report.LiveCheckGap == contract.LiveCheckGapUnavailableEvidence {
					return "missing_tool_access", "The check had no access or no tool. Repair it, then retry the check", nil
				}
			}
			_, installed := deliveryCheckInstallation(pr)
			_, exhausted := deliveryCheckBudget(time.Now(), installed, attempts)
			latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &t.ID})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return "", "", err
			}
			if !exhausted && deliveryCheckRetryUnavailable(installed, attempts, latest.ID) {
				superseded, err := q.db().TaskDeliveryVerificationSuperseded(q.ctx(), db.TaskDeliveryVerificationSupersededParams{
					VerificationKey: key, Attempt: int32(len(attempts) + 1),
				})
				if err != nil {
					return "", "", err
				}
				exhausted = superseded == ""
			}
			if exhausted {
				return "budget_exhausted", "The delivery verification window or retry budget ended without an affirmative live check", nil
			}
			return "live_check_unverified", "There is no affirmative live check for the installed target", nil
		}
	}
	if err := checkDeliveredImplementationReport(q, t, pr); err != nil {
		var conflict *HTTPError
		if errors.As(err, &conflict) && conflict.Code == 409 {
			return "result_contradiction", err.Error(), nil
		}
		return "", "", err
	}
	_, _, err = selectDeliveredResult(q, t, pr, false)
	if errors.Is(err, errContradictingTurn) {
		return "result_contradiction", err.Error(), nil
	}
	var conflict *HTTPError
	if err != nil && (!errors.As(err, &conflict) || conflict.Code != 409) {
		return "", "", err
	}
	if errors.Is(err, errMissingSuccessfulWorkReport) && !deliverySuppliesResult(t, pr) {
		return "destination_prose_mismatch", "The destination requires result evidence beyond the linked change", nil
	}
	if err != nil {
		return "other_refusal", err.Error(), nil
	}
	return "unclassified", "The local evidence does not establish a blocking predicate", nil
}
