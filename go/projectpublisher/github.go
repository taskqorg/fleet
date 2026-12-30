package projectpublisher

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

var pushUnconfirmed = errors.New("project-push-unconfirmed; inspect remote branch before retry")

func validSHA(s string) bool {
	if len(s) != 40 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

type github struct {
	*installation
	token token
}

// repoPath: the API path of the repository that the token opens.
func (g github) repoPath() string { return "/repos/" + g.token.repo.Name }

func (g github) rest(ctx context.Context, method, path string, payload, out any) error {
	err := g.installation.api(ctx, g.token.value, method, path, payload, out)
	if err != nil && err.Error() == "publisher-provider-http-401" {
		g.invalidate(g.token.value)
	}
	return err
}

func (g github) graph(ctx context.Context, query string, vars map[string]any, out any) error {
	var reply struct {
		Data   json.RawMessage   `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := g.rest(ctx, http.MethodPost, "/graphql", map[string]any{"query": query, "variables": vars}, &reply); err != nil {
		return err
	}
	for _, providerError := range reply.Errors {
		if GitHubRateLimited("", "", string(providerError)) {
			return errors.New("publisher-provider-rate-limited")
		}
	}
	if len(reply.Errors) != 0 || len(reply.Data) == 0 || string(reply.Data) == "null" ||
		(out != nil && json.Unmarshal(reply.Data, out) != nil) {
		return errors.New("publisher-provider-graphql-unconfirmed")
	}
	return nil
}

type pull struct {
	ID     string  `json:"node_id"`
	Number int64   `json:"number"`
	URL    string  `json:"html_url"`
	Title  string  `json:"title"`
	Body   *string `json:"body"`
	Draft  bool    `json:"draft"`
	State  string  `json:"state"`
	User   struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA  string     `json:"sha"`
		Ref  string     `json:"ref"`
		Repo repository `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string     `json:"ref"`
		Repo repository `json:"repo"`
	} `json:"base"`
}

func (p pull) matches(op Operation, repo repository) bool {
	return p.ID != "" && p.Number > 0 && p.URL == fmt.Sprintf("https://github.com/%s/pull/%d", repo.Name, p.Number) &&
		(op.Branch == "" || p.Head.Ref == op.Branch) && validSHA(p.Head.SHA) &&
		(p.Head.Repo == repo || op.Action == "cancel_merge_request") &&
		p.Base.Ref == op.Base && p.Base.Repo == repo &&
		(op.Number == 0 || p.Number == op.Number)
}

func (g github) lookup(ctx context.Context, op Operation, state string) (pull, error) {
	var pr pull
	if op.Number > 0 {
		err := g.rest(ctx, http.MethodGet, g.repoPath()+"/pulls/"+strconv.FormatInt(op.Number, 10), nil, &pr)
		if err != nil {
			return pr, err
		}
		if !pr.matches(op, g.token.repo) {
			return pull{}, errors.New("publisher-pull-request-binding-mismatch")
		}
		return pr, nil
	}
	var listed []pull
	endpoint := g.repoPath() + "/pulls?state=" + state + "&head=" + url.QueryEscape(Owner+":"+op.Branch)
	if err := g.rest(ctx, http.MethodGet, endpoint, nil, &listed); err != nil {
		return pr, err
	}
	if listed == nil {
		return pull{}, errors.New("publisher-pull-request-list-invalid")
	}
	for _, candidate := range listed {
		if !candidate.matches(op, g.token.repo) {
			return pull{}, errors.New("publisher-pull-request-binding-mismatch")
		}
		if pr.Number == 0 || candidate.State == "open" {
			pr = candidate
		}
		if pr.State == "open" {
			break
		}
	}
	return pr, nil
}

type queueEntry struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	Position int    `json:"position"`
}

type pullStatus struct {
	ID                  string
	State               string
	HeadRefOid          string
	IsDraft             bool
	Mergeable           string
	MergeStateStatus    string
	IsMergeQueueEnabled *bool
	AutoMergeRequest    json.RawMessage
	MergeQueueEntry     *queueEntry
	Commits             struct {
		Nodes []struct {
			Commit struct {
				OID               string
				StatusCheckRollup *struct {
					Contexts struct {
						Nodes    []json.RawMessage
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
					}
				}
			}
		}
	}
}

const prQuery = `query($repo:String!,$number:Int!,$after:String){repository(owner:"taskqorg",name:$repo){
	pullRequest(number:$number){id state headRefOid isDraft mergeable mergeStateStatus isMergeQueueEnabled
	autoMergeRequest{enabledAt}
	mergeQueueEntry{id state position}
	commits(last:1){nodes{commit{oid statusCheckRollup{contexts(first:100,after:$after){
	pageInfo{hasNextPage endCursor} nodes{
	__typename ... on CheckRun{name status conclusion detailsUrl startedAt completedAt }
	... on StatusContext{context state targetUrl createdAt}
	}}}}}}}}}`

func (g github) status(ctx context.Context, pr pull, withChecks bool) (pullStatus, []json.RawMessage, error) {
	var outcome pullStatus
	checks := []json.RawMessage{}
	var after *string
	for {
		var reply struct {
			Repository struct{ PullRequest pullStatus }
		}
		query := prQuery
		vars := map[string]any{"repo": strings.TrimPrefix(g.token.repo.Name, Owner+"/"), "number": pr.Number, "after": after}
		if !withChecks {
			query = `query($repo:String!,$number:Int!){repository(owner:"taskqorg",name:$repo){pullRequest(number:$number){
				id state headRefOid isDraft mergeable mergeStateStatus isMergeQueueEnabled
				autoMergeRequest{enabledAt} mergeQueueEntry{id state position}}}}`
			delete(vars, "after")
		}
		if err := g.graph(ctx, query, vars, &reply); err != nil {
			return outcome, nil, err
		}
		outcome = reply.Repository.PullRequest
		if outcome.ID != pr.ID || outcome.HeadRefOid != pr.Head.SHA || outcome.State == "" {
			return outcome, nil, errors.New("pull request head changed; read the current head before continuing")
		}
		if !withChecks || len(outcome.Commits.Nodes) == 0 {
			return outcome, checks, nil
		}
		commit := outcome.Commits.Nodes[0].Commit
		if commit.OID != pr.Head.SHA {
			return outcome, nil, errors.New("publisher-check-rollup-head-mismatch")
		}
		if commit.StatusCheckRollup == nil {
			return outcome, checks, nil
		}
		contexts := commit.StatusCheckRollup.Contexts
		checks = append(checks, contexts.Nodes...)
		if !contexts.PageInfo.HasNextPage {
			return outcome, checks, nil
		}
		next := contexts.PageInfo.EndCursor
		if next == "" || (after != nil && *after == next) {
			return outcome, nil, errors.New("publisher-check-rollup-page-invalid")
		}
		after = &next
	}
}

func (s pullStatus) autoMerge() bool {
	return len(s.AutoMergeRequest) != 0 && string(s.AutoMergeRequest) != "null"
}

const draftReadbackTime = 10 * time.Second

// readbackPoll: the pause between provider reads while a readback waits for the provider to show a change.
const readbackPoll = time.Second

var publicationHeadUnconfirmed = errors.New("pull request is not open on the reviewed head")

func (g github) draft(ctx context.Context, op Operation, push func(context.Context) error) (map[string]any, error) {
	pr, err := g.lookup(ctx, op, "open")
	if err != nil {
		return nil, err
	}
	if pr.Number != 0 && pr.State != "open" {
		return nil, publicationHeadUnconfirmed
	}
	branch, err := g.branchHead(ctx, op.Branch)
	if err != nil {
		return nil, err
	}
	if branch != op.Head {
		if pr.Number != 0 && pr.Head.SHA != branch {
			return nil, errors.New("pull request and branch heads disagree; read status before retrying")
		}
		if err := pushDraftPack(ctx, push); err != nil {
			if !errors.Is(err, pushUnconfirmed) {
				return nil, err
			}
			observed, readErr := g.branchHead(ctx, op.Branch)
			if readErr != nil || observed != op.Head {
				return nil, err
			}
		}
	}
	if pr.Number != 0 {
		return g.readUpdatedPull(ctx, op, pr)
	}
	return g.publication(ctx, op)
}

func pushDraftPack(ctx context.Context, push func(context.Context) error) error {
	// Git can time out after updating the ref. Reserve part of the operation
	// deadline for provider readback and, if necessary, draft creation.
	if deadline, ok := ctx.Deadline(); ok {
		child, cancel := context.WithDeadline(ctx, deadline.Add(-draftReadbackTime))
		defer cancel()
		return push(child)
	}
	return push(ctx)
}

func (g github) branchHead(ctx context.Context, branch string) (string, error) {
	var ref struct {
		Ref    string
		Object struct{ SHA, Type string }
	}
	err := g.rest(ctx, http.MethodGet, g.repoPath()+"/git/ref/heads/"+url.PathEscape(branch), nil, &ref)
	if err != nil {
		if err.Error() == "publisher-provider-http-404" {
			return "", nil
		}
		return "", err
	}
	if ref.Ref != "refs/heads/"+branch || ref.Object.Type != "commit" || !validSHA(ref.Object.SHA) {
		return "", errors.New("publisher-branch-binding-mismatch")
	}
	return ref.Object.SHA, nil
}

// republish checks the existing PR before pushing. Git enforces the branch lease at the ref update.
func (g github) republish(ctx context.Context, op Operation, push func(context.Context) error) (map[string]any, error) {
	pr, err := g.lookup(ctx, op, "open")
	if err != nil {
		return nil, fmt.Errorf("rebase recovery could not bind the existing PR; read status or contact the orchestrator: %w", err)
	}
	if pr.State != "open" {
		return nil, errors.New("rebase recovery needs an open PR; contact the orchestrator about the closed PR")
	}
	recovering := op.DraftOnly && op.RecoverDraftReceipt && pr.Head.SHA == op.Head
	if pr.Head.SHA != op.Lease && !recovering {
		return nil, fmt.Errorf("stale remote lease: PR #%d is on %s; read status and reconcile the branch before retrying", op.Number, pr.Head.SHA)
	}
	state, _, err := g.status(ctx, pr, false)
	if err != nil {
		return nil, err
	}
	if state.State != "OPEN" || state.autoMerge() || state.MergeQueueEntry != nil {
		return nil, errors.New("rebase recovery requires an open PR with no active merge request; contact the orchestrator")
	}
	if op.DraftOnly && (!pr.Draft || !state.IsDraft) {
		return nil, errors.New("managed draft rebase requires a draft PR; a ready PR requires a passing review before rebasing")
	}
	var refusal map[string]any
	if recovering {
		refusal = map[string]any{"error": "earlier managed draft rebase receipt requires readback", "headSha": op.Lease}
	} else if err := pushDraftPack(ctx, push); err != nil {
		if !op.DraftOnly || !errors.Is(err, pushUnconfirmed) {
			return nil, fmt.Errorf("rebase recovery push refused or unconfirmed; read status before retrying: %w", err)
		}
		refusal = map[string]any{"error": err.Error(), "headSha": op.Lease, "observedAt": time.Now().UTC()}
	}
	out, err := g.readUpdatedPullAfter(ctx, op, pr, refusal)
	if err != nil {
		return nil, fmt.Errorf("rebase recovery readback unconfirmed; read the existing PR status before retrying the same candidate and lease with a new requestId: %w", err)
	}
	out["expectedRemoteHeadSha"] = op.Lease
	if op.DraftOnly {
		out["draftRebase"] = true
	}
	return out, nil
}

// readUpdatedPull stays on the ticket's original PR. Only the preflight head
// may lag. The receipt for a delayed read includes the refusal and branch proof.
func (g github) readUpdatedPull(ctx context.Context, op Operation, before pull) (map[string]any, error) {
	return g.readUpdatedPullAfter(ctx, op, before, nil)
}

func (g github) readUpdatedPullAfter(ctx context.Context, op Operation, before pull, refusal map[string]any) (map[string]any, error) {
	op.Number = before.Number
	readback, cancel := context.WithTimeout(ctx, draftReadbackTime)
	defer cancel()
	for {
		pr, err := g.lookup(readback, op, "open")
		if err != nil {
			if refusal != nil {
				return nil, fmt.Errorf("%w: %v", publicationHeadUnconfirmed, err)
			}
			return nil, err
		}
		if pr.ID != before.ID || pr.State != "open" {
			return nil, publicationHeadUnconfirmed
		}
		if pr.Head.SHA == op.Head {
			out, err := g.publicationForPull(readback, op, pr)
			if err != nil || refusal == nil {
				return out, err
			}
			branch, err := g.branchHead(readback, op.Branch)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", publicationHeadUnconfirmed, err)
			}
			if branch != op.Head {
				return nil, fmt.Errorf("%w: remote branch does not match the reviewed head", publicationHeadUnconfirmed)
			}
			out["publicationReadback"] = map[string]any{
				"initialRefusal": refusal, "pullRequestId": pr.ID, "branchHeadSha": branch, "confirmedAt": time.Now().UTC(),
			}
			return out, nil
		}
		if pr.Head.SHA != before.Head.SHA {
			return nil, publicationHeadUnconfirmed
		}
		if refusal == nil {
			refusal = map[string]any{"error": publicationHeadUnconfirmed.Error(), "headSha": pr.Head.SHA, "observedAt": time.Now().UTC()}
		}
		select {
		case <-readback.Done():
			return nil, publicationHeadUnconfirmed
		case <-time.After(readbackPoll):
		}
	}
}

func (g github) publication(ctx context.Context, op Operation) (map[string]any, error) {
	state := "open"
	if op.Action == "status" {
		state = "all"
	}
	pr, err := g.lookup(ctx, op, state)
	if err != nil {
		return nil, err
	}
	return g.publicationForPull(ctx, op, pr)
}

func (g github) publicationForPull(ctx context.Context, op Operation, pr pull) (map[string]any, error) {
	out := map[string]any{
		"provider": "github", "host": Host, "repo": g.token.repo.Name, "kind": "pull_request", "branch": op.Branch,
		"providerActor": Actor, "publicationIdentity": Mode,
	}
	if op.Action == ResolveMergeTarget {
		if pr.Number == 0 || pr.State != "open" || (op.Head != "" && pr.Head.SHA != op.Head) {
			return nil, errors.New(MergeTargetConflict)
		}
		return map[string]any{"number": pr.Number, "branch": pr.Head.Ref, "headSha": pr.Head.SHA}, nil
	}

	if op.Action == "publish_draft" {
		out["existing"] = pr.Number != 0
		if pr.Number == 0 {
			body := map[string]any{"head": op.Branch, "base": op.Base, "title": op.Title, "body": op.Body, "draft": true}
			if err := g.rest(ctx, http.MethodPost, g.repoPath()+"/pulls", body, &pr); err != nil {
				observed, readErr := g.lookup(ctx, op, "open")
				if readErr != nil || observed.Head.SHA != op.Head || observed.User.Login != Actor {
					return nil, err
				}
				pr = observed
				out["existing"] = true
			}
			if !pr.matches(op, g.token.repo) || pr.User.Login != Actor || !pr.Draft || pr.State != "open" {
				return nil, errors.New("publisher-draft-creation-unconfirmed")
			}
		}
	}
	if pr.Number == 0 {
		if op.Action != "status" {
			return nil, errors.New("pull request is not open")
		}
		out["state"], out["published"] = "UNPUBLISHED", false
		if op.Head != "" {
			out["expectedHeadSha"], out["headMatchesExpected"] = op.Head, false
		}
		return out, nil
	}
	out["branch"] = pr.Head.Ref
	out["number"], out["url"], out["title"] = pr.Number, pr.URL, pr.Title
	out["headSha"], out["headRefOid"], out["headRefName"] = pr.Head.SHA, pr.Head.SHA, pr.Head.Ref
	out["baseBranch"], out["baseRefName"], out["isDraft"], out["pullRequestAuthor"] = pr.Base.Ref, pr.Base.Ref, pr.Draft, pr.User.Login
	// A closed or merged pull request has no merge left to cancel, so a cancel of one is answered, not refused.
	ended := op.Action == "cancel_merge_request" && pr.State != "open"
	if op.Action != "status" && !ended && (pr.State != "open" || (op.Head != "" && pr.Head.SHA != op.Head)) {
		return nil, publicationHeadUnconfirmed
	}
	if op.Action == RepublishDraft {
		out["existing"] = true
	}
	if PushAction(op.Action) {
		return out, nil
	}
	s, checks, err := g.status(ctx, pr, op.Action == "status")
	if err != nil {
		return nil, err
	}
	if op.Action == "status" {
		out["state"], out["published"], out["isDraft"] = s.State, true, s.IsDraft
		out["mergeable"], out["mergeStateStatus"], out["statusCheckRollup"] = s.Mergeable, s.MergeStateStatus, checks
		out["autoMergeRequest"], out["autoMergeEnabled"] = s.AutoMergeRequest, s.autoMerge() || s.MergeQueueEntry != nil
		if s.MergeQueueEntry != nil {
			out["mergeQueueEntry"] = s.MergeQueueEntry
		}
		if op.Head != "" {
			out["expectedHeadSha"], out["headMatchesExpected"] = op.Head, pr.Head.SHA == op.Head
		}
		if op.Head == pr.Head.SHA && pr.User.Login == Actor && pr.State == "open" && pr.Draft &&
			s.State == "OPEN" && s.IsDraft && !s.autoMerge() && s.MergeQueueEntry == nil && pr.Body != nil {
			out["draftBody"] = *pr.Body
		}
		return out, nil
	}
	out["action"], out["prNumber"], out["prUrl"] = op.Action, pr.Number, pr.URL
	if op.Action == "cancel_merge_request" && (s.State == "CLOSED" || s.State == "MERGED") {
		out["state"], out["alreadyInactive"], out["cancelled"], out["autoMergeEnabled"] = s.State, true, false, false
		return out, nil
	}
	if s.State != "OPEN" {
		return nil, errors.New("pull request is not open")
	}
	switch op.Action {
	case "record_code_review":
		return out, g.review(ctx, op, out)
	case "mark_ready":
		if s.IsDraft {
			review, reviewErr := g.latestCodeReview(ctx, pr.Head.SHA)
			if reviewErr != nil {
				return nil, reviewErr
			}
			if review.State != "success" || review.Creator != Actor {
				return nil, errors.New("record an independent Pass for the current head before marking ready")
			}
			err = g.graph(ctx, `mutation($id:ID!){markPullRequestReadyForReview(input:{pullRequestId:$id}){pullRequest{id}}}`, map[string]any{"id": pr.ID}, nil)
		}
		out["requested"], out["alreadyReady"], out["isDraft"] = true, !s.IsDraft, false
		if err == nil && op.ReleaseNow {
			err = g.rest(ctx, http.MethodPost, g.repoPath()+"/issues/"+strconv.FormatInt(pr.Number, 10)+"/labels", map[string]any{"labels": []string{releaseNowLabel}}, nil)
			if err != nil {
				return nil, fmt.Errorf("the request is ready, but its label %s is not confirmed; repeat the call: %w", releaseNowLabel, err)
			}
			out["releaseNow"] = true
		}
	case EditBody:
		if pr.User.Login != Actor || pr.Body == nil || s.autoMerge() || s.MergeQueueEntry != nil {
			return nil, errors.New("only a description that Fleet wrote can be changed, before its merge is requested; nothing was changed")
		}
		return out, g.editBody(ctx, op, pr)
	case "request_merge":
		if s.IsDraft {
			return nil, errors.New("pull request is still a draft")
		}
		if s.MergeQueueEntry == nil && !s.autoMerge() {
			op.Head = pr.Head.SHA
			err = g.requestMerge(ctx, op, s)
		}
		out["requested"], out["autoMergeEnabled"], out["mergeMethod"] = true, true, op.MergeMethod
	case "cancel_merge_request":
		err = g.cancelMerge(ctx, s)
		active := s.autoMerge() || s.MergeQueueEntry != nil
		out["alreadyInactive"], out["cancelled"], out["autoMergeEnabled"] = !active, active, false
	}
	return out, err
}

// releaseNowLabel makes the batch that holds the request an immediate release (deploy/release-urgency.sh).
const releaseNowLabel = "release:now"

// ReleasePausedTitle is the title that release.yml gives a run of the App while FLEET_RELEASE_PAUSE is set.
const ReleasePausedTitle = "release (paused)"

// startRelease starts Fleet's release workflow on main and answers its run. It starts none while main is the newest
// release, or while a run that this function started still waits: that run takes the head of main when its turn comes. Two
// starts at the same moment are harmless, because the runs go one after another and the second finds nothing new.
func (g github) startRelease(ctx context.Context) (map[string]any, error) {
	if g.token.permissions["actions"] != "write" {
		return nil, errors.New("publisher_actions_write_missing")
	}
	var latest struct {
		Tag string `json:"tag_name"`
	}
	if err := g.rest(ctx, http.MethodGet, g.repoPath()+"/releases/latest", nil, &latest); err != nil {
		return nil, err
	}
	var main struct {
		Ahead *int `json:"ahead_by"`
	}
	// The second page has the count without the changed files.
	if err := g.rest(ctx, http.MethodGet, g.repoPath()+"/compare/"+url.PathEscape(latest.Tag)+"...main?per_page=1&page=2", nil, &main); err != nil {
		return nil, err
	}
	if main.Ahead == nil {
		return nil, errors.New("publisher-provider-reply-invalid")
	}
	out := map[string]any{"state": "nothing", "release": latest.Tag}
	if *main.Ahead == 0 {
		return out, nil
	}
	workflow := g.repoPath() + "/actions/workflows/release.yml"
	var runs struct {
		Runs []struct {
			ID     int64  `json:"id"`
			URL    string `json:"html_url"`
			Status string `json:"status"`
			Branch string `json:"head_branch"`
			Title  string `json:"display_title"`
			Actor  struct {
				Login string `json:"login"`
			} `json:"actor"`
		} `json:"workflow_runs"`
	}
	if err := g.rest(ctx, http.MethodGet, workflow+"/runs?event=workflow_dispatch&per_page=20", nil, &runs); err != nil {
		return nil, err
	}
	for _, r := range runs.Runs {
		if r.Actor.Login == Actor && r.Branch == "main" && slices.Contains([]string{"queued", "pending", "waiting", "requested"}, r.Status) {
			out["state"], out["runId"], out["url"] = "waiting", r.ID, r.URL
			if r.Title == ReleasePausedTitle {
				out["state"] = "paused"
			}
			return out, nil
		}
	}
	var run struct {
		ID  int64  `json:"workflow_run_id"`
		URL string `json:"html_url"`
	}
	err := g.rest(ctx, http.MethodPost, workflow+"/dispatches", map[string]any{"ref": "main", "return_run_details": true}, &run)
	if err == nil && run.ID == 0 {
		err = errors.New("publisher-provider-reply-invalid")
	}
	if err != nil {
		if e := err.Error(); strings.HasPrefix(e, "publisher-provider-http-4") && e != "publisher-provider-http-408" || e == "publisher-provider-rate-limited" {
			return nil, err // GitHub refused the start
		}
		return nil, fmt.Errorf("%s: %w", ReleaseUnconfirmed, err) // never repeated here: GitHub may have started the run
	}
	out["state"], out["runId"], out["url"] = "started", run.ID, run.URL
	// The App may not read the variable FLEET_RELEASE_PAUSE. The run reads it, says so in its title and publishes nothing.
	var started struct {
		Title string `json:"display_title"`
	}
	if g.rest(ctx, http.MethodGet, g.repoPath()+"/actions/runs/"+strconv.FormatInt(run.ID, 10), nil, &started) == nil && started.Title == ReleasePausedTitle {
		out["state"] = "paused"
	}
	return out, nil
}

// editBody: GitHub cannot make the write conditional on the text that was read, so the write follows the read at once
// and the readback proves it. GitHub keeps every earlier text in the history of the description.
func (g github) editBody(ctx context.Context, op Operation, pr pull) error {
	body, err := ReplacePassage(*pr.Body, op.Replaces, op.Body)
	if err != nil || body == *pr.Body {
		return err
	}
	err = g.rest(ctx, http.MethodPatch, g.repoPath()+"/pulls/"+strconv.FormatInt(pr.Number, 10), map[string]any{"body": body}, nil)
	op.Number = pr.Number
	after, readErr := g.lookup(ctx, op, "open")
	if readErr != nil || after.Body == nil || *after.Body != body {
		return errors.Join(errors.New("the changed description is unconfirmed; read the request before another change"), err, readErr)
	}
	return nil
}

func (g github) review(ctx context.Context, op Operation, out map[string]any) error {
	// The target URL names the review artifact: without it the readback could not prove which review it is.
	if op.TargetURL == "" {
		return errors.New("publisher-code-review-artifact-url-missing")
	}
	base := map[string]any{"state": "success", "context": "code-review", "description": op.Description, "target_url": op.TargetURL}
	if err := g.rest(ctx, http.MethodPost, g.repoPath()+"/statuses/"+op.Head, base, nil); err != nil {
		return err
	}
	v, err := g.readbackCodeReview(ctx, op)
	if err != nil {
		return err
	}
	out["action"], out["context"], out["state"] = "code_review", "code-review", "success"
	out["description"], out["targetUrl"] = op.Description, op.TargetURL
	out["readbackVerified"], out["statusCreator"], out["updatedAt"] = true, v.Creator, v.Updated
	return nil
}

// reviewReadbackTime bounds the wait for GitHub to show the status that was just written.
const reviewReadbackTime = 10 * time.Second

// readbackCodeReview re-reads until the latest code-review status is exactly the one written. The refusal
// names what the last read found instead.
func (g github) readbackCodeReview(ctx context.Context, op Operation) (githubCommitStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, reviewReadbackTime)
	defer cancel()
	differs := ""
	for {
		v, err := g.latestCodeReview(ctx, op.Head)
		switch {
		case err != nil && (ctx.Err() == nil || differs == ""):
			return v, fmt.Errorf("publisher-code-review-readback-unconfirmed: %w", err)
		case err != nil: // the window closed during a read; keep what the previous one found
		case v.State == "":
			differs = "status absent"
		case v.State != "success":
			differs = "state is " + v.State
		case v.Description != op.Description:
			differs = "description differs"
		case v.Target != op.TargetURL:
			differs = "target URL differs"
		case v.Creator != Actor:
			differs = "creator is " + v.Creator
		default:
			return v, nil
		}
		select {
		case <-ctx.Done():
			return v, errors.New("publisher-code-review-readback-unconfirmed: " + differs)
		case <-time.After(readbackPoll):
		}
	}
}

type githubCommitStatus struct {
	State, Description, Target, Updated, Creator string
}

// latestCodeReview reads through GraphQL, like the pull request's check rollup: GitHub's REST status lists
// have stayed empty for minutes after a status was written (T-FLT-1385). No status reads as the zero value.
func (g github) latestCodeReview(ctx context.Context, head string) (githubCommitStatus, error) {
	const query = `query($repo:String!,$head:GitObjectID!){repository(owner:"taskqorg",name:$repo){object(oid:$head){
		... on Commit{oid status{context(name:"code-review"){state description targetUrl createdAt creator{__typename login}}}}}}}`
	var reply struct {
		Repository struct {
			Object struct {
				OID    string
				Status struct {
					Context struct {
						State, Description, TargetURL, CreatedAt string
						Creator                                  struct {
							Type  string `json:"__typename"`
							Login string
						}
					}
				}
			}
		}
	}
	if err := g.graph(ctx, query, map[string]any{"repo": strings.TrimPrefix(g.token.repo.Name, Owner+"/"), "head": head}, &reply); err != nil {
		return githubCommitStatus{}, err
	}
	commit := reply.Repository.Object
	v := commit.Status.Context
	if commit.OID != head || v.State == "" {
		return githubCommitStatus{}, nil
	}
	login := v.Creator.Login
	// GraphQL names an App's bot without the suffix that Actor carries.
	if v.Creator.Type == "Bot" && login != "" && !strings.HasSuffix(login, "[bot]") {
		login += "[bot]"
	}
	return githubCommitStatus{State: strings.ToLower(v.State), Description: v.Description, Target: v.TargetURL, Updated: v.CreatedAt, Creator: login}, nil
}

// Classify only failures of the merge mutation. Status or policy read failures
// cannot establish that GitHub refused the merge.
func (g github) requestMerge(ctx context.Context, op Operation, s pullStatus) error {
	err := g.merge(ctx, op, s)
	if err == nil {
		return nil
	}
	var status int
	switch err.Error() {
	case "publisher-provider-http-401":
		status = 401
	case "publisher-provider-http-403":
		status = 403
	default:
		return err
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return contract.MergePermissionError(status, op.Base, g.mergePermission(probe, op.Base))
}

func (g github) merge(ctx context.Context, op Operation, s pullStatus) error {
	if s.IsMergeQueueEnabled == nil {
		return errors.New("publisher-merge-policy-unverified")
	}
	query, args := GitHubMergeMutation(s.ID, op.Head, op.MergeMethod, s.MergeStateStatus, *s.IsMergeQueueEnabled)
	return g.graph(ctx, query, args, nil)
}

// GitHubMergeMutation keeps the CLI and App adapters on the same exact-head
// provider mutation, selected only after the pull request and policy reads.
func GitHubMergeMutation(id, head, method, state string, queue bool) (string, map[string]any) {
	args := map[string]any{"id": id, "head": head}
	mergeable := state == "CLEAN" || state == "HAS_HOOKS" || state == "UNSTABLE"
	if queue && mergeable {
		return `mutation($id:ID!,$head:GitObjectID!){enqueuePullRequest(input:{pullRequestId:$id,expectedHeadOid:$head}){mergeQueueEntry{id}}}`, args
	}
	if queue {
		return `mutation($id:ID!,$head:GitObjectID!){enablePullRequestAutoMerge(input:{pullRequestId:$id,expectedHeadOid:$head}){pullRequest{id}}}`, args
	}
	args["method"] = strings.ToUpper(method)
	if mergeable {
		return `mutation($id:ID!,$head:GitObjectID!,$method:PullRequestMergeMethod!){mergePullRequest(input:{pullRequestId:$id,expectedHeadOid:$head,mergeMethod:$method}){pullRequest{id state headRefOid baseRefName}}}`, args
	}
	return `mutation($id:ID!,$head:GitObjectID!,$method:PullRequestMergeMethod!){enablePullRequestAutoMerge(input:{pullRequestId:$id,expectedHeadOid:$head,mergeMethod:$method}){pullRequest{id}}}`, args
}

func (g github) cancelMerge(ctx context.Context, s pullStatus) error {
	if s.MergeQueueEntry != nil {
		if err := g.graph(ctx, `mutation($id:ID!){dequeuePullRequest(input:{id:$id}){mergeQueueEntry{id}}}`, map[string]any{"id": s.ID}, nil); err != nil {
			return err
		}
	}
	if s.autoMerge() {
		return g.graph(ctx, `mutation($id:ID!){disablePullRequestAutoMerge(input:{pullRequestId:$id}){pullRequest{id}}}`, map[string]any{"id": s.ID}, nil)
	}
	return nil
}
