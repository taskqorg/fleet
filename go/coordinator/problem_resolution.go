package main

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The close reason, the proof that the cause is gone and the result of each affected task are separate facts
// (docs/designs/fleet-system-management.md, Outcome, cause proof and work result).

type storedFixProof struct {
	contract.ProblemFixProof
	Episode int64 `json:"episode"`
}

// recordFixProof keeps a proof with the opening it was checked in. The audit keeps it through reopens and rollbacks.
func recordFixProof(q *Request, p db.Problem, proof contract.ProblemFixProof) error {
	proof.Version, proof.Check, proof.Evidence = strings.TrimSpace(proof.Version), strings.TrimSpace(proof.Check), strings.TrimSpace(proof.Evidence)
	if proof.Version == "" || proof.Check == "" || proof.Evidence == "" {
		return fail(400, "A proof names the version checked, the check of the original manifestation and its evidence")
	}
	return audit(q, "problem:"+problemCode(p.Seq), "fix-proof", nil, storedFixProof{proof, int64(p.Reopened) + 1}, auditExtra{ProjectID: p.ProjectID})
}

type storedRestored struct {
	Restored contract.ProblemRestored `json:"restored"`
	Episode  int64                    `json:"episode"`
}

// problemRestored: how the work of this opening goes on, when somebody recorded it. A signal seen later shows that the service
// does not work; it says nothing against a workaround.
func problemRestored(q *Request, p db.Problem) (*contract.ProblemRestored, error) {
	row, err := q.db().ProblemFact(q.ctx(), db.ProblemFactParams{ProjectID: p.ProjectID, Target: "problem:" + problemCode(p.Seq), Field: "restored"})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	var stored storedRestored
	if err == nil {
		err = json.Unmarshal(row.Value, &stored)
	}
	if err != nil || stored.Episode != int64(p.Reopened)+1 || stored.Restored == contract.ProblemRestoredService && p.SeenAt.After(row.At) {
		return nil, err
	}
	return &stored.Restored, nil
}

func problemResolution(q *Request, p db.Problem) (*contract.ProblemResolution, error) {
	out := &contract.ProblemResolution{Episode: int64(p.Reopened) + 1, Works: []contract.ProblemWorkResult{},
		Cause: contract.ProblemCause{State: "not_proven", Reason: ptr("no_proof")}}
	// problemUpdateOp writes "Duplicate of P-<seq>" as the first line of the note.
	if deref(p.CloseReason) == "duplicate" {
		first, _, _ := strings.Cut(p.Note, "\n")
		if code, ok := strings.CutPrefix(first, "Duplicate of "); ok {
			out.DuplicateOf = &code
		}
	}
	row, err := q.db().ProblemFact(q.ctx(), db.ProblemFactParams{ProjectID: p.ProjectID, Target: "problem:" + problemCode(p.Seq), Field: "fix-proof"})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		var stored storedFixProof
		if err := json.Unmarshal(row.Value, &stored); err != nil {
			return nil, err
		}
		out.Cause = contract.ProblemCause{State: "proven", Proof: &stored.ProblemFixProof, Episode: &stored.Episode, At: formatTimePtr(&row.At)}
		why := ""
		if stored.Episode != out.Episode {
			why = "earlier_episode"
		} else if p.SeenAt.After(row.At) {
			why = "seen_after_check"
		}
		if why != "" {
			out.Cause.State, out.Cause.Reason = "not_proven", &why
		}
	}
	if out.Restored, err = problemRestored(q, p); err != nil {
		return nil, err
	}
	ids := []string{jsonPathString(p.Data, "taskId")}
	if p.TargetKind == "task" && p.TargetID != ids[0] {
		ids = append(ids, p.TargetID)
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		t, err := taskLoad(q, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if p.ProjectID != nil && deref(t.ProjectID) != *p.ProjectID {
			continue
		}
		work, err := problemWorkResult(q, t)
		if err != nil {
			return nil, err
		}
		out.Works = append(out.Works, work)
	}
	out.WorksLinked = len(out.Works) > 0
	return out, nil
}

func problemWorkResult(q *Request, t db.Task) (contract.ProblemWorkResult, error) {
	out := contract.ProblemWorkResult{TaskId: t.ID, TaskCode: t.Code, TaskState: string(t.State), Result: "not_accepted",
		Unstored: []contract.ProblemUnstoredFile{}}
	switch {
	case t.State == db.TaskStateCompleted:
		out.Result = "accepted"
		var stored storedTaskAcceptance
		if len(t.AcceptanceEvidence) > 0 {
			if err := json.Unmarshal(t.AcceptanceEvidence, &stored); err != nil {
				return out, err
			}
		}
		if stored.Gap != "" {
			out.Result, out.Detail = "accepted_with_gap", &stored.Gap
		}
	case t.State == db.TaskStateCancelled:
		out.Result = "cancelled"
	default:
		owed, err := q.db().TaskOwedResult(q.ctx(), t.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return out, err
		}
		if err == nil {
			out.Result, out.Detail = "owed", ptr(owed.Name+" of run "+owed.ExecutionID)
			if owed.Pending {
				out.Result = "uploading"
			}
		}
	}
	files, err := q.db().TaskUnstoredFiles(q.ctx(), t.ID)
	if err != nil {
		return out, err
	}
	for _, f := range files {
		out.Unstored = append(out.Unstored, contract.ProblemUnstoredFile{ExecutionId: f.ExecutionID, Name: f.Name})
	}
	return out, nil
}
