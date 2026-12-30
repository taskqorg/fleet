package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

var errFailedTaskInstalled = fail(409, "The task has a retained installation: use the installed-delivery recovery control")

// taskRetry reopens a failed task in place and admits one new run through the normal queue
// (docs/contracts/task-lifecycle.md, Task retry). a new session always; avoidHost rides on that run's start request only.
func taskRetry(q *Request, r *contract.TaskRetryRequest) (contract.TaskDetail, error) {
	var none contract.TaskDetail
	id := r.TaskId
	if !idOK(id) {
		return none, fail(400, "Expected taskId")
	}
	reason := strings.TrimSpace(r.Reason)
	if reason == "" {
		return none, fail(400, "Expected reason")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), id); err != nil {
		return none, err
	}
	t, err := taskLoad(q, id)
	if err != nil {
		return none, err
	}
	if err := taskRetryAuthority(q, deref(t.ProjectID)); err != nil {
		return none, err
	}
	if rid := deref(r.RequestId); rid != "" {
		first, err := q.db().TaskRetryReply(q.ctx(), db.TaskRetryReplyParams{Target: "task:" + id, RequestID: rid})
		if err == nil && first != "" {
			var reply contract.TaskDetail
			return reply, json.Unmarshal([]byte(first), &reply) // a replay returns the first result
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return none, err
		}
	}
	// Every check runs before the first write.
	if t.State != db.TaskStateFailed {
		return none, fail(409, fmt.Sprintf("Task is %s: only a failed task can be retried", t.State))
	}
	if next, err := q.db().TaskFailureFollowUp(q.ctx(), &id); err == nil {
		return none, fail(409, "Failure triage already created follow-up "+next+": continue on that task")
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if err := requireInactiveFailedTask(q, id); err != nil {
		return none, err
	}
	if _, _, installed, err := retainedTaskInstallation(q, t, nil); err != nil {
		return none, err
	} else if installed {
		return none, errFailedTaskInstalled
	}
	host := strings.TrimSpace(deref(r.AvoidHost))
	if bodyKeys(q)["avoidHost"] { // present, even as null or empty: it must name a registered host
		if host == "" {
			return none, fail(400, "avoidHost must name a registered host")
		}
		if p := taskPlacementOf(t.Placement); p != nil && host == deref(p.HostId) {
			return none, fail(409, fmt.Sprintf("Retry cannot avoid host %q because the task requires it. Retry without the avoidance.", host))
		}
		if ok, err := unscoped(q, func() (bool, error) {
			return q.db().HostRegisteredInProject(q.ctx(), db.HostRegisteredInProjectParams{HostID: host, ProjectID: deref(t.ProjectID)})
		}); err != nil {
			return none, err
		} else if !ok {
			return none, fail(400, "Host "+host+" is not registered in the project")
		}
	}
	if !profileForRole(projectSettingsOf(q, deref(t.ProjectID)), "worker") {
		return none, fail(409, "The project maps no profile to the worker role")
	}
	director, err := taskRetryDirector(q, t)
	if err != nil {
		return none, err
	}
	rid := firstString(deref(r.RequestId), newID())
	key := "task-retry:" + id + ":" + rid
	if old, err := sessionsByStartRequest(q, deref(t.ProjectID)+":"+key); err != nil { // checked before the first write
		return none, err
	} else if len(old) > 0 {
		return none, fail(409, "requestId already started a run: use a new requestId")
	}
	// The retry answers the failure: its open triage card is withdrawn with the retry's actor and reason,
	// so a later failure opens exactly one new card. It goes first: an open triage card holds work and would make the
	// retried task wait.
	triage, err := q.db().TaskOpenFailureTriage(q.ctx(), &id)
	if err != nil {
		return none, err
	}
	for _, card := range triage {
		if err := withdrawLifecycleDecision(q, card.ID, card.ProjectID, "Task retried: "+reason); err != nil {
			return none, err
		}
	}
	if err := withdrawStaleLifecycleDecisions(q, db.StaleLifecycleDecisionsParams{TaskID: &id}); err != nil {
		return none, err
	}
	if _, err := taskTransition(q, id, "retry", ""); err != nil {
		return none, err
	}
	// The retry always starts a new session (no reuse, no unarchive). avoidHost rides on that run's start only.
	text := fmt.Sprintf("Task %s: %s\n\nFleet retries this failed task. Read its history and the earlier runs' errors first, then do the task under the project rules.\n\nRetry reason:\n%s",
		firstString(deref(t.Code), id), t.Title, reason)
	req := contract.SessionStartRequest{ProjectId: t.ProjectID, TaskId: &id, Role: ptr("worker"), RequestId: &key, Text: &text}
	person, body := q.person, q.body
	defer borrowsPerson(q)()
	q.person, q.body, q.avoidHost = director, jsonBytes(req), host
	out, err := sessionStart(q, &req)
	q.person, q.body, q.avoidHost = person, body, ""
	if err != nil {
		return none, err
	}
	if out.NextAction != nil {
		return none, fail(409, *out.NextAction)
	}
	if isTrue(out.Existing) {
		return none, fail(409, "requestId already started a run: use a new requestId")
	}
	reply, err := taskDetail(q, id)
	if err != nil {
		return none, err
	}
	var fallback json.RawMessage
	if rid := deref(r.RequestId); rid != "" {
		fallback = jsonBytes(retryReceipt{RequestID: rid, Reply: reply})
	}
	return reply, audit(q, "task:"+id, "retry", "failed", "queued", auditExtra{ProjectID: t.ProjectID, Reason: reason, Note: host, Fallback: fallback})
}

// The failed task and its execution settle separately. Both retry routes check
// the execution while holding the predecessor's task lock.
func requireInactiveFailedTask(q *Request, id string) error {
	active, err := q.db().TaskHasActiveLinkedExecutions(q.ctx(), &id)
	if err != nil {
		return err
	}
	if active {
		return fail(409, "The failed task still has an active execution. Retry after it stops.")
	}
	return nil
}

// taskRetryDirector keeps the task's director and checks their current grant
// before an authorized caller starts a fresh worker on their behalf.
func taskRetryDirector(q *Request, t db.Task) (*Person, error) {
	person, err := resolvePersonLive(q, firstString(deref(t.DirectedBy), ownerEmailOf(q.app)))
	if err != nil {
		return nil, err
	}
	if !mayWriteIn(person, deref(t.ProjectID)) {
		return nil, fail(409, "The task's director has no current write access to the project")
	}
	return person, nil
}

// taskRetryAuthority: the owner, the project's PM bot, a duty bot of the project, or an operator (site-agents and its
// coordinator sessions), each with current write access on the project.
func taskRetryAuthority(q *Request, project string) error {
	denied := fail(403, "Retry needs write access on the task project")
	if !mayWriteIn(q.person, project) {
		return denied
	}
	const refused = "Only the owner, the project's PM or duty bot, or an operator may retry a task"
	// An operator is a full-access person other than the owner (site-agents); its coordinator sessions act with it.
	operator := !q.person.Owner && fullAccess(q.person)
	if q.agent == "" {
		if !q.person.Owner && !operator {
			return fail(403, refused)
		}
		return nil
	}
	e, err := getExecution(q, strings.TrimPrefix(q.agent, "execution:"))
	if err != nil {
		return err
	}
	s, err := sessionByID(q, e.SessionID)
	if err != nil {
		return err
	}
	if s.BotID == "" {
		if operator && s.ProjectID == project && s.TaskID == "" && (s.Role == "" || s.Role == "pm") && sessionProfileID(s) == firstString(presetSettingsOf(projectSettingsOf(q, project)).Roles["pm"], "pm") {
			return nil
		}
		return fail(403, refused)
	}
	bot, err := readBotFull(q, s.BotID)
	if err != nil {
		return err
	}
	if checkTechnicalBlockerBot(q, &bot, project) == nil {
		return nil
	}
	duties, err := problemDuties(q)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(duties, func(d problemDuty) bool {
		// system duty covers only projects no duty bot names
		return d.bot == s.BotID && !d.paused && (slices.Contains(d.projects, project) || d.system && projectProblemDuty(duties, project) == "")
	}) {
		return nil
	}
	return fail(403, refused)
}

// retryReceipt rides on the retry audit row so a replay with the same requestId returns the first reply.
type retryReceipt struct {
	RequestID string              `json:"requestId"`
	Reply     contract.TaskDetail `json:"reply"`
}

// sessionProfileID: the profile a session runs under (its agentConfig id), empty when unknown.
func sessionProfileID(s agentSession) string {
	var c struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(s.AgentConfig, &c)
	return c.ID
}
