package main

import (
	"errors"
	"regexp"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

var taskCodeRef = regexp.MustCompile(`^T-[A-Za-z][A-Za-z0-9]{1,4}-\d+$`)

// dependencyHint finds a task code the text names as a predecessor: "after T-FLT-1", "depends on ...", "split from ...", "blocked by ...".
var dependencyHint = regexp.MustCompile(`(?i)\b(?:after|depends on|split from|blocked by)\s+(T-[A-Z][A-Z0-9]{1,4}-\d+)`)

// taskDependencySet adds or removes one blocks link on a live task: the single path behind the task card's control and the agent tool.
func taskDependencySet(q *Request, r *contract.TaskDependencySetRequest) (contract.TaskDetail, error) {
	var none contract.TaskDetail
	if !idOK(r.TaskId) || !idOK(r.DependsOn) {
		return none, fail(400, "Expected taskId and dependsOn")
	}
	if r.Action != "add" && r.Action != "remove" {
		return none, fail(400, "Expected action add or remove")
	}
	prerequisite := r.DependsOn
	if taskCodeRef.MatchString(prerequisite) {
		id, err := q.db().TaskIDByCode(q.ctx(), strings.ToUpper(prerequisite))
		if errors.Is(err, pgx.ErrNoRows) {
			return none, errTaskPrerequisiteNotFound
		}
		if err != nil {
			return none, err
		}
		prerequisite = id
	}
	var err error
	if r.Action == "add" {
		err = resolveTaskDependency(q, r.TaskId, "", prerequisite)
	} else {
		err = resolveTaskDependency(q, r.TaskId, prerequisite, "")
	}
	if err != nil {
		return none, err
	}
	return taskDetail(q, r.TaskId)
}

// dependencySuggestions lists the unlinked tasks of the same project that an open task's title or expected outcome names as a
// predecessor. It only informs; nothing gates on it.
func dependencySuggestions(q *Request, t db.Task, linked []db.TaskDependenciesRow) ([]contract.TaskDependencySuggestion, error) {
	out := []contract.TaskDependencySuggestion{}
	if !openTask[string(t.State)] || deref(t.ProjectID) == "" {
		return out, nil
	}
	seen := map[string]bool{strings.ToUpper(deref(t.Code)): true}
	for _, l := range linked {
		seen[strings.ToUpper(deref(l.Code))] = true
	}
	for _, m := range dependencyHint.FindAllStringSubmatch(t.Title+"\n"+deref(t.ExpectedOutcome), -1) {
		code := strings.ToUpper(m[1])
		if seen[code] {
			continue
		}
		seen[code] = true
		id, err := q.db().TaskIDByCode(q.ctx(), code)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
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
		out = append(out, contract.TaskDependencySuggestion{Id: id, Code: code, Title: other.Title, Phrase: strings.TrimSpace(m[0])})
	}
	return out, nil
}
