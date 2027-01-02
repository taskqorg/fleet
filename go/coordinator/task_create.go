package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// The ordinary detail omits absent fields. Create always sends an array,
// including when there are no matches.
type taskCreateReply struct {
	taskIntakeReply
	SimilarOpenTasks []contract.SimilarOpenTask `json:"similarOpenTasks"`
}

func taskCreateKey(q *Request, requestID string) (db.TaskCreateRequestGetParams, error) {
	if utf8.RuneCountInString(requestID) > 200 {
		return db.TaskCreateRequestGetParams{}, fail(400, "Expected requestId of at most 200 characters")
	}
	return db.TaskCreateRequestGetParams{RequestedBy: director(q), RequestID: []byte(requestID)}, nil
}

func taskCreateDigest(q *Request) (string, error) {
	body, err := canonicalText([]byte(q.body))
	if err != nil {
		return "", fail(400, "Invalid body")
	}
	return sha256Text(body), nil
}

func taskReference(id string, code *string) string {
	if deref(code) != "" {
		return *code
	}
	return id
}

// Conflict diagnostics may name the first task even if its details are no
// longer visible. Restore normal scope before returning any task details.
func taskCreateIncludingDeleted[T any](q *Request, read func() (T, error)) (T, error) {
	return unscoped(q, func() (T, error) {
		var zero T
		scope, err := q.db().TxVisibility(q.ctx())
		if err != nil {
			return zero, err
		}
		if err := showDeleted(q); err != nil {
			return zero, err
		}
		value, err := read()
		if resetErr := q.db().TxShowDeleted(q.ctx(), scope.Deleted); resetErr != nil {
			return zero, errors.Join(err, resetErr)
		}
		return value, err
	})
}

func taskCreateConflictCode(q *Request, id string) (string, error) {
	code, err := taskCreateIncludingDeleted(q, func() (*string, error) {
		return q.db().TaskCodeByID(q.ctx(), id)
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	return taskReference(id, code), nil
}

func lookupTaskCreate(q *Request, requestID *string) (string, error) {
	if requestID == nil {
		return "", nil
	}
	key, err := taskCreateKey(q, *requestID)
	if err != nil {
		return "", err
	}
	prior, err := q.db().TaskCreateRequestGet(q.ctx(), key)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	digest, err := taskCreateDigest(q)
	if err != nil {
		return "", err
	}
	if prior.RequestSha != digest {
		code, err := taskCreateConflictCode(q, prior.TaskID)
		if err != nil {
			return "", err
		}
		return "", fail(409, fmt.Sprintf("Request identity conflict: task %s", code))
	}
	return prior.TaskID, nil
}

func taskCreateOp(q *Request, r *contract.TaskCreateRequest) (taskCreateReply, error) {
	var none taskCreateReply

	cr, crErr := normalizeCompletionRequirements(r.CompletionRequirements)
	if crErr != nil {
		return none, fail(400, "Expected completionRequirements as a JSON object")
	}
	requestedExperiment, err := taskCreateExperiment(cr)
	if err != nil {
		return none, err
	}

	if id, err := lookupTaskCreate(q, r.RequestId); err != nil || id != "" {
		if err != nil {
			return none, err
		}
		return readTaskCreateReply(q, id, false, requestedExperiment)
	}
	if r.Title == "" || utf8.RuneCountInString(r.Title) > 500 {
		return none, fail(400, "Expected title")
	}
	for _, d := range r.DependsOn {
		if d == "" || len(d) > 200 {
			return none, fail(400, "Expected dependsOn")
		}
	}

	if err := checkRequiredCapabilities(db.Task{CompletionRequirements: cr}); err != nil {
		return none, err
	}

	// A target named only inside completionRequirements counts as named: it is checked like the field.
	siteTarget := firstString(deref(r.SiteTargetId), taskSiteTargetOf(cr))

	if r.RepositoryId != nil && deref(r.ProjectId) != "" {
		// Before any existing-task lookup, so every create path refuses an unknown id with the valid ones.
		if _, err := validTaskRepository(q, r.ProjectId, *r.RepositoryId); err != nil {
			return none, err
		}
	}

	if isTrue(r.YoutrackFollowUp) && r.YoutrackIssue == nil {
		return none, fail(400, "youtrackFollowUp needs youtrackIssue")
	}
	var id string
	if r.YoutrackIssue != nil {
		if q.taskYoutrack == nil {
			return none, fail(409, "YouTrack issue verification is missing. Retry task creation with the same requestId")
		}
		q.taskYoutrack.followUp = isTrue(r.YoutrackFollowUp)
		id, err = q.taskYoutrack.existing(q)
		if err != nil {
			return none, err
		}
	}
	created := id == ""
	placement := mergeTaskPlacement(nil, r.Placement)
	if !created && placement != nil {
		existing, err := taskLoad(q, id)
		if err != nil {
			return none, err
		}
		if !includesTaskPlacement(taskPlacementOf(existing.Placement), placement) {
			return none, fail(409, "Existing task "+taskReference(id, existing.Code)+" has different placement. Hold and update that task or request a follow-up")
		}
	}
	if !created && r.RepositoryId != nil {
		// An existing task is returned; a repository id is still checked against its project.
		existing, err := taskLoad(q, id)
		if err != nil {
			return none, err
		}
		if _, err := validTaskRepository(q, existing.ProjectID, *r.RepositoryId); err != nil {
			return none, err
		}
	}
	if created {
		notBefore, err := parseNotBefore(deref(r.NotBefore))
		if err != nil {
			return none, err
		}
		id, err = createTask(q, newTask{NotBefore: notBefore, RepositoryID: r.RepositoryId, Placement: placement, ProjectID: strPtr(r.ProjectId), BotID: strPtr(r.BotId), Title: r.Title,
			ExpectedOutcome: r.ExpectedOutcome, Priority: r.Priority, CompletionRequirements: cr,
			ResultDestination: r.ResultDestination, CreatedBy: actor(q, "operator"), DirectedBy: director(q),
			DependsOn: r.DependsOn, BlocksTaskID: deref(r.BlocksTaskId), DeliveryRepair: isTrue(r.DeliveryRepair),
			HoldReason: deref(r.HoldReason),
			Held:       q.agent != "" || (q.person != nil && q.person.MachineProjects != nil && r.Held == nil) || (r.Held != nil && *r.Held),
			Youtrack:   q.taskYoutrack, RequireVisualImpact: true})
		if err != nil {
			return none, err
		}
		if siteTarget != "" {
			// A bot task takes its project from the bot, known only once the task exists; a refusal rolls it back.
			t, err := taskLoad(q, id)
			if err != nil {
				return none, err
			}
			if err := checkTaskSiteTarget(q, deref(t.ProjectID), siteTarget); err != nil {
				return none, err
			}
			if err := setTaskSiteTarget(q, t, siteTarget); err != nil {
				return none, err
			}
		}
	}
	if r.RequestId != nil {
		digest, err := taskCreateDigest(q)
		if err != nil {
			return none, err
		}
		if err := q.db().TaskCreateRequestInsert(q.ctx(), db.TaskCreateRequestInsertParams{
			RequestedBy: director(q), RequestID: []byte(*r.RequestId), RequestSha: digest, TaskID: id,
		}); err != nil {
			return none, err
		}
	}
	return readTaskCreateReply(q, id, created, requestedExperiment)
}

func taskCreateExperiment(requirements json.RawMessage) (*bool, error) {
	raw, present := recOf(requirements)["experiment"]
	if !present {
		return nil, nil
	}
	experiment, valid := jsonBool(raw)
	if !valid {
		return nil, fail(400, "Expected completionRequirements.experiment to be a boolean")
	}
	return &experiment, nil
}

func readTaskCreateReply(q *Request, id string, created bool, requestedExperiment *bool) (taskCreateReply, error) {
	detail, err := taskDetail(q, id)
	if err != nil {
		return taskCreateReply{}, err
	}
	if requestedExperiment != nil {
		saved, present := recOf(detail.CompletionRequirements)["experiment"]
		actual, valid := jsonBool(saved)
		if actual != *requestedExperiment || present && !valid {
			return taskCreateReply{}, fail(409, fmt.Sprintf("Task %s has a different completionRequirements.experiment. Check the task before release", taskReference(id, detail.Code)))
		}
	}
	detail.Created = &created
	out := taskCreateReply{taskIntakeReply: taskIntakeDetail(detail), SimilarOpenTasks: []contract.SimilarOpenTask{}}
	if detail.ProjectId == nil {
		return out, nil
	}
	matches, err := q.db().TaskSimilarOpen(q.ctx(), db.TaskSimilarOpenParams{
		ID: id, ProjectID: detail.ProjectId, Title: detail.Title,
	})
	if err != nil {
		return taskCreateReply{}, err
	}
	for _, match := range matches[:min(3, len(matches))] {
		out.SimilarOpenTasks = append(out.SimilarOpenTasks, contract.SimilarOpenTask{
			Code: match.Code, State: contract.TaskState(match.State), CreatedBy: match.CreatedBy,
			CreatedAt: timeText(match.CreatedAt),
		})
	}
	if created && len(matches) != 0 {
		err = recordTaskDuplicates(q, id, *detail.ProjectId, matches)
	}
	return out, err
}
