package main

import (
	"encoding/json"
	"errors"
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
// form StartRepo uses); empty is the project's primary repository. The session's own pin wins: a closed change, a
// detached review bound to the published head, or a writer's frozen task repository (bindTaskWriter). Otherwise the
// repository its task names. Placement, the start payload (checkout, work branch, merge request target), the explicit
// working directory and forge authorization all read this and nothing else. A designer keeps its own checkout, and an
// exact-head reviewer only ever takes the repository its review was bound to. A named repository the project no
// longer has is a 409: Fleet never falls back to the primary one.
func dispatchRepoPin(q *Request, s dispatchSession, design bool) (string, error) {
	if s.StartRepo != "" || design || s.ReviewHead != "" {
		return s.StartRepo, nil
	}
	taskID, err := dispatchTaskID(q, s)
	if err != nil {
		return "", err
	}
	ref, _, err := taskStartRepo(q, taskID)
	return ref, err
}

// dispatchTaskID: the task a session works for: its own, or for a pipeline step the pipeline's task (the one the
// start brief reads), so the step opens the repository its task names.
func dispatchTaskID(q *Request, s dispatchSession) (string, error) {
	if s.TaskID != "" || s.PipelineRunID == nil {
		return s.TaskID, nil
	}
	raw, err := q.db().PipelineRun(q.ctx(), *s.PipelineRunID)
	if err != nil {
		return "", err
	}
	var run runRecord
	if err := json.Unmarshal(raw, &run); err != nil {
		return "", err
	}
	if run.project() != deref(s.row.ProjectID) {
		return "", nil
	}
	return firstString(run.DeliveryID, run.TaskID), nil
}

// taskWriterSession: a session that writes the task's work on its own branch. Its repository is frozen on the
// session (bindTaskWriter) and its starts verify the checkout origin.
func taskWriterSession(s dispatchSession, design bool) bool {
	return s.TaskID != "" && !design && deref(s.Access) == "write" && (s.Branch == nil || *s.Branch) &&
		s.ReviewHead == "" && s.ReviewRecovery == nil && deref(s.Role) != "reviewer" && rawText(s.rest["reviewChoice"]) == ""
}

// taskWriterBinding is the frozen writer repository a session carries under taskWriterRepositoryField.
type taskWriterBinding struct {
	ProjectID string `json:"projectId"`
	ID        string `json:"id"`
	Ref       string `json:"ref"`
}

// bindTaskWriter freezes the task's repository on a writer session: StartRepo and the taskWriterRepo binding. A later
// change of the task's repository applies to its next conversation; continuation, forge authorization and review stay
// with this one. A task without a pin (a single-repository project, no selection) leaves the session unbound.
func bindTaskWriter(q *Request, s *agentSession) error {
	ref, id, err := taskStartRepo(q, s.TaskID)
	if err != nil || ref == "" {
		return err
	}
	s.StartRepo = ref
	if s.rest == nil {
		s.rest = recordRest{}
	}
	s.rest[taskWriterRepositoryField] = jsonBytes(taskWriterBinding{ProjectID: s.ProjectID, ID: id, Ref: ref})
	return nil
}

// taskStartRepo: the start repository of a task and its project repository id, the ref in the form StartRepo uses
// ("provider:host/slug"), so placement, checkout, work branch and merge request follow the one pin. Empty when the
// task pins none. A named repository the project no longer has is a 409: Fleet never falls back to the primary one.
func taskStartRepo(q *Request, taskID string) (string, string, error) {
	if taskID == "" {
		return "", "", nil
	}
	t, err := taskLoad(q, taskID)
	if errors.Is(err, errNotFound) || err == nil && deref(t.ProjectID) == "" {
		return "", "", nil
	}
	if err != nil {
		return "", "", err // a failed read never means "no repository"
	}
	repos := projectRepoSpecs(q, *t.ProjectID)
	if t.RepositoryID == nil || *t.RepositoryID == "" {
		// Default: a project with several repositories pins its primary one, so a host that holds only another
		// checkout is never used for a task that names none.
		if len(repos) < 2 {
			return "", "", nil
		}
		if ref, ok := contract.ParseRepoRemote(repos[0].Remote, repos[0].Forge, repos[0].Host); ok {
			return ref.Provider + ":" + ref.Host + "/" + ref.Slug, repos[0].ID, nil
		}
		return "", "", nil
	}
	for _, r := range repos {
		if r.ID != *t.RepositoryID {
			continue
		}
		if ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host); ok {
			return ref.Provider + ":" + ref.Host + "/" + ref.Slug, r.ID, nil
		}
	}
	return "", "", fail(409, fmt.Sprintf("The task's repository %q is no longer configured on this project", *t.RepositoryID))
}

// pinRepoSettings narrows run settings to the pinned repository and the environments that can serve it, so host
// checkout, git connection and forge checks all evaluate the same repository. unlabelled keeps environments that name
// no repository. An unmatched pin changes nothing and reports false.
func pinRepoSettings(settings *runSettings, pin string, unlabelled bool) bool {
	for _, r := range settings.Repos {
		ref, ok := contract.ParseRepoRemote(r.Remote, r.Forge, r.Host)
		if !ok {
			continue
		}
		full := ref.Provider + ":" + ref.Host + "/" + ref.Slug
		if strings.EqualFold(full, pin) || (!strings.Contains(pin, ":") && strings.EqualFold(ref.Slug, pin)) {
			settings.Repos = []projectRepo{r}
			filtered := settings.Environments[:0:0]
			for _, en := range settings.Environments {
				if en.Repo == nil && unlabelled || en.Repo != nil && *en.Repo == r.ID {
					filtered = append(filtered, en)
				}
			}
			settings.Environments = filtered
			return true
		}
	}
	return false
}

// writerVerifiesOrigin: whether a writer start asks the executor to check the checkout origin: always for a bound
// writer, and for any task writer of a project with repositories (bound or not). Placement and start both read this,
// so a host without the capability is never assigned a start that sets the flag.
func writerVerifiesOrigin(q *Request, projectID string, s dispatchSession, design bool) bool {
	return taskWriterSession(s, design) &&
		(jsonGiven(s.rest[taskWriterRepositoryField]) || len(projectRepoSpecs(q, projectID)) > 0)
}
