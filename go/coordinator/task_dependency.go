package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

var taskCodeRef = regexp.MustCompile(`^T-[A-Za-z][A-Za-z0-9]{1,4}-\d+$`)

// dependencyHint finds a task code the text names as a predecessor: "after T-FLT-1", "depends on ...", "split from ...", "blocked by ...".
// The code starts after a space or one of ([`*_"' and ends before a space, one of )]`*_"'.,;: or the end of the text; attached letters,
// digits, hyphens or accents (T-FLT-42suffix, T-FLT-42-suffix, T-FLT-42é) make it no code reference.
var dependencyHint = regexp.MustCompile("(?i)\\b(?:after|depends on|split from|blocked by)(?:[\\s:]*\\s[`*_\"'(\\[]*|[\\s:]*[`*_\"'(\\[]+)(T-[A-Z][A-Z0-9]{1,4}-[1-9][0-9]*)(?:[\\s)\\]`*_\"'.,;:]|$)")

// taskIDByCode resolves a current or superseded task code in the caller's scope; "" when unknown or hidden.
func taskIDByCode(q *Request, code string) (string, error) {
	code = strings.ToUpper(code)
	found, err := resolveCodes(q, []string{code})
	if c, ok := found[code]; ok && c.Type == "T" {
		return c.Id, err
	}
	return "", err
}

// dependencyTaskID resolves a predecessor given as an id or a task code, in any project: a code is looked up outside the caller's
// project scope so that an unreadable project is refused by resolveTaskDependency with its own message, not as "not found".
func dependencyTaskID(q *Request, ref string) (string, error) {
	if !taskCodeRef.MatchString(ref) {
		return ref, nil
	}
	id, err := unscoped(q, func() (string, error) { return taskIDByCode(q, ref) })
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", errTaskPrerequisiteNotFound
	}
	return id, nil
}

// requireReadableDependency refuses (403) a predecessor of another project that the caller cannot read; a missing task is 404.
func requireReadableDependency(q *Request, dependentProject *string, id string) error {
	other, err := unscoped(q, func() (db.Task, error) { return taskLoad(q, id) })
	if errors.Is(err, errNotFound) {
		return errTaskPrerequisiteNotFound
	}
	if err != nil {
		return err
	}
	if deref(other.ProjectID) != deref(dependentProject) && !mayAccessProjectID(q.person, deref(other.ProjectID)) {
		return fail(403, "You cannot read the project of task "+deref(other.Code)+", so it cannot be linked as a dependency")
	}
	return nil
}

// dependencyView is how a predecessor shows on the dependent's card: another project's task the caller cannot read shows its code only.
// A predecessor with no project is not shown at all to an operator without full access (ok false).
func dependencyView(q *Request, x db.TaskDependenciesRow, own *string) (d contract.TaskDependency, ok bool) {
	if deref(x.ProjectID) == "" && !fullAccess(q.person) {
		return d, false
	}
	d = contract.TaskDependency{Id: x.ID, Kind: x.Kind, Code: x.Code, Ready: &x.Ready, Accepted: &x.Accepted}
	if deref(x.ProjectID) != deref(own) && !mayAccessProjectID(q.person, deref(x.ProjectID)) {
		return d, true
	}
	d.Title, d.State, d.WaitReason = optStr(x.Title), optStr(x.State), x.WaitReason
	if x.ProjectID != nil {
		var name string
		_ = json.Unmarshal(projectSettingsOf(q, *x.ProjectID)["name"], &name)
		d.ProjectId, d.ProjectName = x.ProjectID, optStr(name)
	}
	return d, true
}

// taskDependencySet adds or removes one blocks link on a live task: the single path behind the task card's control and the agent tool.
func taskDependencySet(q *Request, r *contract.TaskDependencySetRequest) (contract.TaskDetail, error) {
	var none contract.TaskDetail
	if !idOK(r.TaskId) || !idOK(r.DependsOn) {
		return none, fail(400, "Expected taskId and dependsOn")
	}
	switch r.Action {
	case "add", "remove":
		if r.ReplaceDependencyId != nil {
			return none, fail(400, "replaceDependencyId requires action replace")
		}
	case "replace":
		if !idOK(deref(r.ReplaceDependencyId)) {
			return none, fail(400, "Expected replaceDependencyId")
		}
	default:
		return none, fail(400, "Expected action add, remove or replace")
	}
	prerequisite, err := dependencyTaskID(q, r.DependsOn)
	if err != nil {
		return none, err
	}
	blocker, replacement := prerequisite, ""
	if r.Action == "add" {
		blocker, replacement = "", prerequisite
	}
	if r.Action == "replace" {
		replacement, err = dependencyTaskID(q, *r.ReplaceDependencyId)
		if err != nil {
			return none, err
		}
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return none, err
	}
	if !mayEditProject(q) || !mayAccessProjectID(q.person, deref(t.ProjectID)) {
		return none, fail(403, "Editing a dependency requires write access to the task project")
	}
	if isTrue(r.DeliveryRepair) && replacement == "" {
		return none, fail(400, "deliveryRepair requires adding or replacing a prerequisite")
	}
	if err := editTaskDependency(q, t, blocker, replacement, ""); err != nil {
		return none, err
	}
	if isTrue(r.DeliveryRepair) {
		if err := linkDeliveryCheckRepair(q, t.ID, replacement); err != nil {
			return none, err
		}
		if err := wakeTask(q, t.ID); err != nil {
			return none, err
		}
	}
	return taskDetail(q, r.TaskId)
}

func resolveTaskDependency(q *Request, t db.Task, blocker, replacement, reason string) error {
	if !idOK(blocker) || (replacement != "" && !idOK(replacement)) {
		return fail(400, "Supply a dependency to waive and, if needed, a different replacement")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fail(400, "Expected a reason to waive or replace a dependency")
	}
	if err := taskTextLimit("reason", reason); err != nil {
		return err
	}
	if !mayWriteProject(q.person) || !mayAccessProjectID(q.person, deref(t.ProjectID)) ||
		!(mayEditProject(q) || deref(t.DirectedBy) == q.person.Email) || !mayDecideTask(q, t.ID) {
		return fail(403, "Resolving a dependency requires a task director or project operator with project write access")
	}
	blocker, err := dependencyTaskID(q, blocker)
	if err != nil {
		return err
	}
	if replacement, err = dependencyTaskID(q, replacement); err != nil {
		return err
	}
	// Check that the nominated predecessor is linked before reading its state or proof.
	linked, err := q.db().TaskDependencyLinked(q.ctx(), db.TaskDependencyLinkedParams{TaskID: t.ID, Blocker: blocker})
	if err != nil {
		return err
	}
	if !linked {
		return fail(409, "The task has no matching dependency")
	}
	if err := requireReadableDependency(q, t.ProjectID, blocker); err != nil {
		return err
	}
	if err := unscopedNoVal(q, func() error { return checkDependencyRecovery(q, blocker) }); err != nil {
		return err
	}
	return editTaskDependency(q, t, blocker, replacement, reason)
}

func checkDependencyRecovery(q *Request, blocker string) error {
	if err := q.db().TaskLifecycleLock(q.ctx(), blocker); err != nil {
		return err
	}
	t, err := taskLoad(q, blocker)
	if err != nil {
		return err
	}
	if !openTask[string(t.State)] {
		return nil
	}
	proof, pr, installed, err := retainedTaskInstallation(q, t, nil)
	if err != nil {
		return err
	}
	if !installed {
		return fail(409, "The predecessor must be closed or have verified installation")
	}
	landed, err := time.Parse(time.RFC3339Nano, pr.DeliveredAt)
	if err != nil {
		return fail(409, "The predecessor has no verified installation time")
	}
	observations, err := taskCheckObservations(q, t, pr, proof.VerificationKey, landed)
	if err != nil {
		return err
	}
	decisive := slices.DeleteFunc(observations, func(o taskProofObservation) bool { return o.verdict == "cannot_be_proven" })
	if latest := latestTaskProof(decisive); !latest.at.IsZero() && latest.verdict == "not_yet_proven" {
		return fail(409, "A confirmed live check reported a regression for the installed predecessor")
	}
	return nil
}

func editTaskDependency(q *Request, t db.Task, blocker, replacement, reason string) error {
	if blocker == replacement || (blocker != "" && !idOK(blocker)) || (replacement != "" && !idOK(replacement)) {
		return fail(400, "Supply a dependency to waive and, if needed, a different replacement")
	}
	if err := q.db().TaskLifecycleLock(q.ctx(), t.ID); err != nil {
		return err
	}
	t, err := taskLoad(q, t.ID)
	if err != nil {
		return err
	}
	if !openTask[string(t.State)] {
		return fail(409, "The dependent task is closed")
	}
	if replacement != "" {
		if err := requireReadableDependency(q, t.ProjectID, replacement); err != nil {
			return err
		}
	}
	return changeTaskDependency(q, t.ID, t.ProjectID, blocker, replacement, reason)
}

// dependencySuggestions lists the unlinked tasks of the same project that an open task's title or expected outcome names as a
// predecessor. It only informs; nothing gates on it.
func dependencySuggestions(q *Request, t db.Task, linked []db.TaskDependenciesRow) ([]contract.TaskDependencySuggestion, error) {
	out := []contract.TaskDependencySuggestion{}
	if !openTask[string(t.State)] || deref(t.ProjectID) == "" {
		return out, nil
	}
	seen := map[string]bool{t.ID: true}
	for _, l := range linked {
		seen[l.ID] = true
	}
	for _, m := range dependencyHint.FindAllStringSubmatch(t.Title+"\n"+deref(t.ExpectedOutcome), -1) {
		id, err := taskIDByCode(q, m[1])
		if err != nil {
			return nil, err
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		other, err := taskLoad(q, id)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if deref(other.ProjectID) != deref(t.ProjectID) {
			continue
		}
		out = append(out, contract.TaskDependencySuggestion{Id: id, Code: deref(other.Code), Title: other.Title, Phrase: strings.TrimSpace(m[0])})
	}
	return out, nil
}
