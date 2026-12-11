package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const (
	gcCancelled  = "owning task cancelled"
	gcDeleted    = "owning task deleted"
	gcSuperseded = "owning task completed via a different merged request"
	gcStaleDraft = "stale unowned draft"
	gcDraftAge   = 72 * time.Hour
)

type publishingGCObservation struct {
	ref                contract.RepoRef
	number             int64
	branch, head, base string
	url, state         string
	open, sameRepo     bool
	draft, active      bool
	created, updated   time.Time
	commitCount        int
}

func publishingGCObserveGitHub(ref contract.RepoRef, pr ghPull, g ghRepo) publishingGCObservation {
	o := publishingGCObservation{
		ref: ref, number: pr.Number, branch: pr.Head.Ref, base: pr.Base.Ref, head: pr.Head.SHA, url: pr.URL, state: pr.State,
		open: pr.State == "open" && pr.MergedAt == nil, draft: pr.Draft, active: pr.AutoMerge != nil,
		sameRepo: strings.EqualFold(pr.Head.Repo.FullName, ref.Slug) && strings.EqualFold(pr.Base.Repo.FullName, ref.Slug),
		created:  publishingGCTime(pr.CreatedAt), updated: publishingGCTime(pr.UpdatedAt), commitCount: pr.Commits,
	}
	for _, run := range g.runs {
		if run.HeadSHA == o.head {
			o.active = true
		}
	}
	for _, run := range g.finished {
		if at := publishingGCTime(run.UpdatedAt); run.HeadSHA == o.head && !o.updated.IsZero() && at.After(o.updated) {
			o.updated = at
		}
	}
	return o
}

func publishingGCObserveGitLab(ref contract.RepoRef, mr glMR, g glRepo) publishingGCObservation {
	o := publishingGCObservation{
		ref: ref, number: mr.IID, branch: mr.SourceBranch, base: mr.TargetBranch, head: mr.SHA, url: mr.WebURL, state: mr.State,
		open: mr.State == "opened" && mr.MergedAt == nil, draft: mr.Draft || mr.WorkInProgress,
		sameRepo: mr.SourceProjectID > 0 && mr.SourceProjectID == mr.TargetProjectID,
		active:   mr.MergeWhenPipelineSucceeds, created: publishingGCTime(mr.CreatedAt), updated: publishingGCTime(mr.UpdatedAt),
	}
	for _, runs := range [][]glPipeline{g.running, g.pending} {
		for _, run := range runs {
			if run.SHA == o.head {
				o.active = true
			}
		}
	}
	if p := mr.HeadPipeline; p != nil && p.SHA == o.head {
		if at := publishingGCTime(p.UpdatedAt); !o.updated.IsZero() && at.After(o.updated) {
			o.updated = at
		}
		o.active = o.active || p.Status == "running" || p.Status == "pending"
	}
	return o
}

func publishingGCTime(s string) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, s)
	return at
}

func (o publishingGCObservation) managed(prefix, base string) bool {
	return o.open && o.sameRepo && o.number > 0 && o.url != "" && o.base == base &&
		contract.ValidPublishingSHA(o.head) && branchSession(o.branch) != "" &&
		projectpublisher.ManagedCloseBranch(o.branch, prefix, base)
}

func (o publishingGCObservation) staleDraft(now time.Time) bool {
	before := now.Add(-gcDraftAge)
	return o.draft && !o.active && strings.HasPrefix(o.branch, "fleet/") &&
		!o.created.IsZero() && !o.updated.IsZero() && o.created.Before(before) && o.updated.Before(before)
}

type publishingGCTask struct {
	id, code, state string
	deleted         bool
	merged          deliveryMergedPR
}

func (t publishingGCTask) reason(requestURL string) string {
	switch {
	case t.id == "":
		return ""
	case t.deleted:
		return gcDeleted
	case t.state == string(db.TaskStateCancelled):
		return gcCancelled
	case t.state == string(db.TaskStateCompleted) && t.merged.Number > 0 && t.merged.URL != "" &&
		!strings.EqualFold(t.merged.URL, requestURL) && !publishingGCTime(t.merged.MergedAt).IsZero() &&
		t.merged.Stage != "ambiguous":
		return gcSuperseded
	default:
		return ""
	}
}

func (t publishingGCTask) retirementReason(q *Request, ref contract.RepoRef, number int64, branch string) (string, error) {
	reason := t.reason(publishingGCURL(ref, number))
	if reason == "" || ref != fleetDeliveryRepo {
		return reason, nil
	}
	preserved, err := q.db().DeliveryRecoveryBranchPreserved(q.ctx(), db.DeliveryRecoveryBranchPreservedParams{
		TaskID: t.id, Number: strconv.FormatInt(number, 10), Branch: branch,
	})
	if err != nil || preserved {
		return "", err
	}
	return reason, nil
}

// publishingGCWithDeleted temporarily reads retained ownership records. Current project and repository grants
// are always read in the caller's live scope.
func publishingGCWithDeleted[T any](q *Request, read func() (T, error)) (_ T, err error) {
	var zero T
	scope, err := q.db().TxVisibility(q.ctx())
	if err != nil {
		return zero, err
	}
	if scope.Deleted != "on" {
		if err := showDeleted(q); err != nil {
			return zero, err
		}
		defer func() {
			err = errors.Join(err, q.db().TxShowDeleted(q.ctx(), scope.Deleted))
		}()
	}
	return read()
}

type publishingGCOwners struct {
	session agentSession
	task    publishingGCTask
}

func publishingGCOwnership(q *Request, project, prefix, branch string, ref contract.RepoRef) (publishingGCOwners, error) {
	return publishingGCWithDeleted(q, func() (publishingGCOwners, error) {
		var out publishingGCOwners
		execution, session, err := publishingCloseOwner(q, project, prefix, branch, ref)
		if err != nil {
			return out, err
		}
		out.session = session
		// Delivery-bound sessions and executions still have an owning task.
		t := &out.task
		sessionTask := firstString(session.TaskID, session.DeliveryID)
		runTask := firstString(execution.TaskID, execution.DeliveryID)
		if sessionTask != "" && runTask != "" && sessionTask != runTask {
			return out, fail(403, "Publishing GC workspace has conflicting task ownership")
		}
		t.id = firstString(sessionTask, runTask)
		if t.id == "" {
			return out, nil
		}
		row, err := q.db().TaskGet(q.ctx(), t.id)
		if errors.Is(err, pgx.ErrNoRows) {
			t.deleted = true // the verified workspace retained the identifier after the task was purged
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if deref(row.ProjectID) != project {
			return out, fail(403, "Publishing GC task belongs to a different project")
		}
		t.code, t.state, t.deleted = deref(row.Code), string(row.State), row.TombstonedAt != nil
		if !t.deleted && row.State == db.TaskStateCompleted {
			proof, err := q.db().TaskDeliveryProof(q.ctx(), t.id)
			if errors.Is(err, pgx.ErrNoRows) {
				return out, nil
			}
			if err != nil {
				return out, err
			}
			if err := json.Unmarshal(proof.Proof, &t.merged); err != nil {
				return out, err
			}
		}
		return out, nil
	})
}

type publishingGCCandidate struct {
	publishingGCObservation
	project, connection, session, task, reason string
}

func publishingGCRepo(settings publishingProjectSettings, ref contract.RepoRef) (projectRepo, bool) {
	for _, repo := range settings.Repos {
		if bound, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host); ok && bound == ref {
			return repo, true
		}
	}
	return projectRepo{}, false
}

func publishingGCCandidates(q *Request, state deliveryState, now time.Time) ([]publishingGCCandidate, error) {
	var candidates []publishingGCCandidate
	for _, r := range state.repos {
		if r.problem != "" || len(r.gcOpen) == 0 {
			continue
		}
		for _, project := range r.projects {
			settings, prefix, err := loadPublishingSettings(q, project)
			if publishingGCRefused(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if settings.Execution == nil || !settings.Execution.Forge {
				continue
			}
			repo, granted := publishingGCRepo(settings, r.gcOpen[0].ref)
			if !granted {
				continue
			}
			for _, o := range r.gcOpen {
				if !o.managed(prefix, firstString(repo.DefaultBranch, "main")) {
					continue
				}
				owners, err := publishingGCOwnership(q, project, prefix, o.branch, o.ref)
				if publishingGCRefused(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
				reason, err := owners.task.retirementReason(q, o.ref, o.number, o.branch)
				if err != nil {
					return nil, err
				}
				if owners.task.id == "" && o.staleDraft(now) {
					active, err := q.db().PublishingGCSessionActive(q.ctx(), owners.session.ID)
					if err != nil {
						return nil, err
					}
					if !active {
						reason = gcStaleDraft
					}
				}
				if reason != "" {
					candidates = append(candidates, publishingGCCandidate{
						publishingGCObservation: o, project: project, connection: repo.Connection,
						session: owners.session.ID, task: owners.task.id, reason: reason,
					})
				}
			}
		}
	}
	return candidates, nil
}

func publishingGCRefused(err error) bool {
	var refusal *HTTPError
	return errors.Is(err, errNotFound) || errors.As(err, &refusal) && (refusal.Code == 403 || refusal.Code == 404)
}

func enqueuePublishingGC(ctx context.Context, a *App, state deliveryState, now time.Time, read publishingGCReader) error {
	var candidates []publishingGCCandidate
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		candidates, err = publishingGCCandidates(q, state, now)
		return err
	}); err != nil {
		return err
	}
	var eligible []publishingGCCandidate
	var readErr error
	for _, c := range candidates {
		if c.reason == gcStaleDraft {
			proven, err := publishingGCCommitProof(ctx, a, c, read)
			if err != nil {
				readErr = errors.Join(readErr, fmt.Errorf("%s: %w", c.url, err))
			}
			if !proven {
				continue
			}
		}
		eligible = append(eligible, c)
	}
	if len(eligible) == 0 {
		return readErr
	}
	err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		inserted := false
		for _, c := range eligible {
			n, err := q.db().PublishingGCEnqueue(q.ctx(), db.PublishingGCEnqueueParams{
				ID: publishingGCKey(c.project, c.ref, c.number), ProjectID: c.project, Provider: c.ref.Provider,
				Host: c.ref.Host, Repo: c.ref.Slug, Number: c.number, Branch: c.branch, HeadSha: c.head,
				TaskID: c.task, Reason: c.reason,
			})
			if err != nil {
				return err
			}
			inserted = inserted || n > 0
		}
		if inserted {
			return kitNotify(q, publishingGCQueue)
		}
		return nil
	})
	return errors.Join(readErr, err)
}

type publishingGCReader func(context.Context, *App, string, string, contract.RepoRef, int64, string, int) ([]byte, error)

func publishingGCRead(ctx context.Context, a *App, project, connection string, ref contract.RepoRef, number int64, tool string, page int) ([]byte, error) {
	args := map[string]string{"number": strconv.FormatInt(number, 10)}
	if page > 0 {
		args["page"] = strconv.Itoa(page)
	}
	owner, repo, _ := strings.Cut(ref.Slug, "/")
	if ref.Provider == "gitlab" {
		args["project_id"] = url.PathEscape(ref.Slug)
		return gitlabRead(ctx, a, project, ref.Host, owner, connection, tool, args)
	}
	args["owner"], args["repo"] = owner, repo
	return githubReadKeyed(ctx, a, project, tool, args)
}

func publishingGCRequest(ctx context.Context, a *App, project, connection string, ref contract.RepoRef, number int64, read publishingGCReader) (publishingGCObservation, error) {
	var none publishingGCObservation
	raw, err := read(ctx, a, project, connection, ref, number, "publishing_gc_request", 0)
	if err != nil {
		return none, err
	}
	if ref.Provider == "gitlab" {
		var mr glMR
		err = json.Unmarshal(raw, &mr)
		return publishingGCObserveGitLab(ref, mr, glRepo{}), err
	}
	var pr ghPull
	err = json.Unmarshal(raw, &pr)
	return publishingGCObserveGitHub(ref, pr, ghRepo{}), err
}

func publishingGCCommitProof(ctx context.Context, a *App, c publishingGCCandidate, read publishingGCReader) (bool, error) {
	live, err := publishingGCRequest(ctx, a, c.project, c.connection, c.ref, c.number, read)
	if err != nil {
		return false, err
	}
	if !c.sameRequest(live) || !live.staleDraft(time.Now()) {
		return false, nil
	}
	// GitHub's PR-commit API provides at most 250 commits. An incomplete result cannot prove ownership.
	const githubCommitLimit = 250
	if c.ref.Provider == "github" && (live.commitCount <= 0 || live.commitCount > githubCommitLimit) {
		return false, nil
	}
	var heads []string
	seen := map[string]bool{}
	for page := 1; ; page++ {
		raw, err := read(ctx, a, c.project, c.connection, c.ref, c.number, "publishing_gc_commits", page)
		if err != nil {
			return false, err
		}
		var commits []struct {
			SHA string `json:"sha"`
			ID  string `json:"id"`
		}
		if err := json.Unmarshal(raw, &commits); err != nil {
			return false, err
		}
		for _, c := range commits {
			sha := firstString(c.SHA, c.ID)
			if !contract.ValidPublishingSHA(sha) || seen[sha] {
				return false, nil
			}
			seen[sha] = true
			heads = append(heads, sha)
		}
		if len(commits) < 100 {
			break
		}
	}
	if !seen[c.head] || c.ref.Provider == "github" && len(heads) != live.commitCount {
		return false, nil
	}
	var published int32
	err = a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		published, err = q.db().PublishingGCPublishedCommits(q.ctx(), db.PublishingGCPublishedCommitsParams{
			ProjectID: &c.project, SessionID: &c.session, Repo: c.ref.Slug, Provider: c.ref.Provider,
			Host: c.ref.Host, Number: c.number, Branch: c.branch, Heads: heads,
		})
		return err
	})
	return int(published) == len(heads), err
}

func (o publishingGCObservation) sameRequest(live publishingGCObservation) bool {
	return live.open && live.sameRepo && o.number == live.number && o.head == live.head &&
		o.branch == live.branch && o.base == live.base && o.url == live.url
}
