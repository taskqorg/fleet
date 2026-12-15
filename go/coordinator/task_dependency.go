package main

import (
	"errors"
	"regexp"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

var taskCodeRef = regexp.MustCompile(`^T-[A-Za-z][A-Za-z0-9]{1,4}-\d+$`)

// dependencyHint finds a task code the text names as a predecessor: "after T-FLT-1", "depends on ...", "split from ...", "blocked by ...".
// The code starts after a space or one of ([`*_"' and ends before a space, one of )]`*_"'.,;: or the end of the text; attached letters,
// digits, hyphens or accents (T-FLT-42suffix, T-FLT-42-suffix, T-FLT-42é) make it no code reference.
var dependencyHint = regexp.MustCompile("(?i)\\b(?:after|depends on|split from|blocked by)(?:[\\s:]*\\s[\\s:]*[`*_\"'(\\[]*|[\\s:]*[`*_\"'(\\[]+)(T-[A-Z][A-Z0-9]{1,4}-[1-9][0-9]*)(?:[\\s)\\]`*_\"'.,;:]|$)")

// taskIDByCode resolves a current or superseded task code in the caller's scope; "" when unknown or hidden.
func taskIDByCode(q *Request, code string) (string, error) {
	code = strings.ToUpper(code)
	found, err := resolveCodes(q, []string{code})
	if c, ok := found[code]; ok && c.Type == "T" {
		return c.Id, err
	}
	return "", err
}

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
		id, err := taskIDByCode(q, prerequisite)
		if err != nil {
			return none, err
		}
		if id == "" {
			return none, errTaskPrerequisiteNotFound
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
