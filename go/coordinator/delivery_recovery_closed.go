package main

import (
	"encoding/json"
	"errors"
	"fleet/contract"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
	"strings"
)

// startFreshCheckoutAt pins a start-fresh worker's repository (failing if the requested repo is no longer configured
// in live project settings or the dispatch snapshot) and worktree base ref to origin/<baseBranch>. session_start records
// "main" for every fresh writer: it stands for the default branch of the repository the run starts in.
func startFreshCheckoutAt(q *Request, projectID string, p *contract.StartPayload, baseBranch, startRepo string) error {
	if startRepo != "" && q != nil && projectID != "" {
		foundLive := false
		for _, repo := range projectRepoSpecs(q, projectID) {
			if ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok {
				full := ref.Provider + ":" + ref.Host + "/" + ref.Slug
				if strings.EqualFold(full, startRepo) || (!strings.Contains(startRepo, ":") && strings.EqualFold(ref.Slug, startRepo)) {
					foundLive = true
					break
				}
			}
		}
		if !foundLive {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
	}
	if p.Project == nil {
		if startRepo != "" {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
		return nil
	}
	if startRepo != "" {
		var rawRepos []json.RawMessage
		if err := json.Unmarshal(p.Project["repos"], &rawRepos); err != nil || len(rawRepos) == 0 {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
		matched := false
		for i, raw := range rawRepos {
			var spec struct {
				Remote string `json:"remote"`
				Forge  string `json:"forge"`
				Host   string `json:"host"`
			}
			if json.Unmarshal(raw, &spec) != nil {
				continue
			}
			if ref, ok := contract.ParseRepoRemote(spec.Remote, spec.Forge, spec.Host); ok {
				full := ref.Provider + ":" + ref.Host + "/" + ref.Slug
				if strings.EqualFold(full, startRepo) || (!strings.Contains(startRepo, ":") && strings.EqualFold(ref.Slug, startRepo)) {
					matched = true
					if i > 0 {
						reordered := make([]json.RawMessage, 0, len(rawRepos))
						reordered = append(reordered, rawRepos[i])
						reordered = append(reordered, rawRepos[:i]...)
						reordered = append(reordered, rawRepos[i+1:]...)
						p.Project["repos"] = jsonBytes(reordered)
					}
					break
				}
			}
		}
		if !matched {
			return fail(409, "The closed change's repository is no longer configured on this project")
		}
	}
	if baseBranch != "" {
		var repos []contract.ProjectRepo
		if baseBranch == "main" && json.Unmarshal(p.Project["repos"], &repos) == nil && len(repos) > 0 {
			baseBranch = firstString(deref(repos[0].DefaultBranch), baseBranch)
		}
		var wt contract.ProjectWorktree
		_ = json.Unmarshal(p.Project["worktree"], &wt)
		ref := "origin/" + baseBranch
		wt.BaseRef = &ref
		wt.StartFromOrigin = ptr(true)
		p.Project["worktree"] = jsonBytes(wt)
	}
	return nil
}

func textMentionsChangeKey(text, changeKey string) bool {
	if text == "" || changeKey == "" {
		return false
	}
	for start := 0; start < len(text); {
		i := strings.Index(text[start:], changeKey)
		if i < 0 {
			return false
		}
		end := start + i + len(changeKey)
		if end == len(text) || text[end] < '0' || text[end] > '9' {
			return true
		}
		start = end
	}
	return false
}

// closeDeliveryProblemForChange closes the task's delivery Problem only when it belongs to changeKey
// (or carries no change key and is not a legacy closed-change Problem for another change), so an
// older in-flight or merged PR cannot clear a newer PR's open decision.
func closeDeliveryProblemForChange(q *Request, taskID, changeKey string) error {
	cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var d map[string]string
	_ = json.Unmarshal(open.Data, &d)
	if d["code"] == string(deliveryUnread) && open.QuestionID != nil &&
		isForgeAuthorityObservationReason(firstString(d["reason"], open.Text)) {
		if qOpen, qerr := q.db().ProblemQuestionOpen(q.ctx(), *open.QuestionID); qerr != nil {
			return qerr
		} else if qOpen {
			return nil // Preserve an unresolved forge authority Problem so its open Question is not orphaned.
		}
	}
	if d["change"] != "" {
		if d["change"] != changeKey {
			return nil
		}
		return problemClose(q, cause)
	}

	if d["code"] == string(deliveryClosed) && !textMentionsChangeKey(open.Text, changeKey) {
		return nil
	}
	return problemClose(q, cause)
}

func isClosedChangeProblem(p db.Problem, kind string) bool {
	if kind != deliveryRecoveryCause {
		return false
	}
	var evidence struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(p.Data, &evidence) == nil && evidence.Code == string(deliveryClosed)
}

// An old closed change may clear only its own closure Problem.
func closeSupersededClosedChangeProblem(q *Request, taskID, changeKey string) error {
	cause := taskRecoveryCause(taskID, deliveryRecoveryCause)
	open, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || !isClosedChangeProblem(open, deliveryRecoveryCause) {
		return err
	}
	return closeDeliveryProblemForChange(q, taskID, changeKey)
}
