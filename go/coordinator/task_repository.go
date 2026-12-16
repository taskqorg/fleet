package main

import (
	"fmt"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

// validTaskRepository: the repository id a task may name (project settings repos[].id). Empty is no selection (the
// project's primary repository). An id the project does not have is refused with the valid ids.
func validTaskRepository(q *Request, projectID *string, id string) (*string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil
	}
	if deref(projectID) == "" {
		return nil, fail(400, "repositoryId needs a project")
	}
	repos := projectRepoSpecs(q, *projectID)
	ids := make([]string, 0, len(repos))
	for _, r := range repos {
		if r.ID == id {
			return &id, nil
		}
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 {
		return nil, fail(400, fmt.Sprintf("Unknown repository %q: the project has no repositories", id))
	}
	return nil, fail(400, fmt.Sprintf("Unknown repository %q; valid repository ids: %s", id, strings.Join(ids, ", ")))
}

// taskRepositoryOf: the repository a task's work is in, for the task read. Nil when the project has none.
func taskRepositoryOf(q *Request, t db.Task) *contract.TaskRepository {
	if deref(t.ProjectID) == "" {
		return nil
	}
	repos := projectRepoSpecs(q, *t.ProjectID)
	if len(repos) == 0 {
		return nil
	}
	pick, defaulted := repos[0], t.RepositoryID == nil
	if !defaulted {
		found := false
		for _, r := range repos {
			if r.ID == *t.RepositoryID {
				pick, found = r, true
				break
			}
		}
		if !found {
			return &contract.TaskRepository{Id: *t.RepositoryID}
		}
	}
	out := &contract.TaskRepository{Id: pick.ID, Defaulted: defaulted, Resolved: true}
	if ref, ok := contract.ParseRepoRemote(pick.Remote, pick.Forge, pick.Host); ok {
		out.Slug = &ref.Slug
	}
	return out
}

// dispatchRepoPin: the one decision of which repository a dispatched session works in, as "provider:host/slug" (the
// form StartRepo uses); empty is the project's primary repository. The session's own pin (a closed change, a review
// convergence) wins; otherwise the repository its task names (the task of a writer, the task under review for a
// reviewer). Placement, the start payload (checkout, work branch, merge request target), the explicit working
// directory and the review checkout all read this and nothing else. A designer keeps its own checkout. A named
// repository the project no longer has is a 409: Fleet never falls back to the primary one.
func dispatchRepoPin(q *Request, s dispatchSession, design bool) (string, error) {
	if s.StartRepo != "" || design {
		return s.StartRepo, nil
	}
	return taskStartRepo(q, firstString(s.TaskID, s.ReviewTaskID))
}

// taskStartRepo: the start repository of a task that names one, in the form StartRepo uses ("provider:host/slug"),
// so placement, checkout, work branch and merge request follow the one pin (startFreshCheckoutAt). Empty when the task
// names none. A named repository the project no longer has is a 409: Fleet never falls back to the primary one.
func taskStartRepo(q *Request, taskID string) (string, error) {
	if taskID == "" {
		return "", nil
	}
	t, err := taskLoad(q, taskID)
	if err != nil || t.RepositoryID == nil || deref(t.ProjectID) == "" {
		return "", nil
	}
	for _, r := range projectRepoSpecs(q, *t.ProjectID) {
		if r.ID != *t.RepositoryID {
			continue
		}
		if ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host); ok {
			return ref.Provider + ":" + ref.Host + "/" + ref.Slug, nil
		}
	}
	return "", fail(409, fmt.Sprintf("The task's repository %q is no longer configured on this project", *t.RepositoryID))
}
