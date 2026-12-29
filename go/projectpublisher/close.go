package projectpublisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

const ClosePR = "close_pr"

const (
	RetireInspect = "inspect"
	RetireClose   = "close"
	RetireDelete  = "delete"
	RetireComment = "comment"

	PreviewClose         = "preview-close"
	PreviewBranchCleanup = "preview-branch-cleanup"
	ConfirmBranchCleanup = "confirm-branch-cleanup"
)

const RetirementFence = "close_pr fence: "

func refusedRetirement(reason string) error { return errors.New(RetirementFence + reason) }

var closureActorPending = refusedRetirement("current closure actor is unavailable")

// ForgeAPI uses the credential and fixed provider origin of the selected publishing route.
type ForgeAPI func(ctx context.Context, method, path string, payload, out any) error

func ManagedCloseBranch(branch, prefix, base string) bool {
	suffix, ok := strings.CutPrefix(branch, prefix+"/")
	return prefix != "" && ok && suffix != "" && branch != base &&
		!strings.Contains(branch, "..") && !strings.Contains(branch, "//") &&
		!strings.HasSuffix(branch, "/") && !strings.ContainsAny(branch, " ~^:?*[\\") &&
		strings.IndexFunc(branch, func(r rune) bool { return r < 32 || r == 127 }) == -1
}

type retirementRepository struct {
	ID      int64  `json:"id"`
	Default string `json:"default_branch"`
}

type retirementRequest struct {
	state, url, node, closedBy string
	closedAt                   time.Time
}

type retirementPull struct {
	Node     string    `json:"node_id"`
	ClosedAt time.Time `json:"closed_at"`
	Number   int64     `json:"number"`
	URL      string    `json:"html_url"`
	State    string    `json:"state"`
	Merged   *bool     `json:"merged"`
	Head     struct {
		Ref  string               `json:"ref"`
		SHA  string               `json:"sha"`
		Repo retirementRepository `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string               `json:"ref"`
		Repo retirementRepository `json:"repo"`
	} `json:"base"`
}

type retirementMR struct {
	ClosedAt time.Time `json:"closed_at"`
	ClosedBy struct {
		Username string `json:"username"`
	} `json:"closed_by"`
	Number        int64  `json:"iid"`
	URL           string `json:"web_url"`
	State         string `json:"state"`
	SourceProject int64  `json:"source_project_id"`
	TargetProject int64  `json:"target_project_id"`
	Source        string `json:"source_branch"`
	Target        string `json:"target_branch"`
	SHA           string `json:"sha"`
}

type retirementBranch struct {
	Name      string `json:"name"`
	Protected *bool  `json:"protected"`
	Default   bool   `json:"default"`
	Commit    struct {
		SHA string `json:"sha"`
		ID  string `json:"id"`
	} `json:"commit"`
}

// RetirementObservation is the provider readback for a single authorized step.
type RetirementObservation struct {
	State                string `json:"state"`
	URL                  string `json:"url"`
	ProviderRepositoryID int64  `json:"providerRepositoryId"`
	ClosedAt             string `json:"closedAt,omitempty"`
	ClosedBy             string `json:"closedBy,omitempty"`
	BranchAbsent         bool   `json:"branchAbsent"`
}

type retirementTarget struct {
	ctx                                      context.Context
	githubApp                                bool
	ref                                      contract.RepoRef
	op                                       Operation
	api                                      ForgeAPI
	repoPath, pullPath, branchPath, notePath string
	repo                                     retirementRepository
}

func newRetirementTarget(ctx context.Context, ref contract.RepoRef, op Operation, api ForgeAPI) (retirementTarget, error) {
	t := retirementTarget{ctx: ctx, ref: ref, op: op, api: api}
	if (ref.Provider != "github" && ref.Provider != "gitlab") || op.Number <= 0 || op.Base == "" ||
		!validSHA(op.Head) || !ManagedCloseBranch(op.Branch, op.Prefix, op.Base) {
		return t, refusedRetirement("requires a request number and exact head on a managed branch")
	}
	number, branch := strconv.FormatInt(op.Number, 10), url.PathEscape(op.Branch)
	t.repoPath = "/repos/" + ref.Slug
	t.pullPath, t.branchPath, t.notePath = "/pulls/"+number, "/branches/"+branch, "/issues/"+number+"/comments"
	if ref.Provider == "gitlab" {
		t.repoPath = "/projects/" + url.PathEscape(ref.Slug)
		t.pullPath, t.branchPath = "/merge_requests/"+number, "/repository/branches/"+branch
		t.notePath = t.pullPath + "/notes"
	}
	if err := api(ctx, http.MethodGet, t.repoPath, nil, &t.repo); err != nil {
		return t, err
	}
	if t.repo.ID <= 0 || t.repo.Default == "" ||
		(op.ProviderRepositoryID != 0 && t.repo.ID != op.ProviderRepositoryID) {
		return t, refusedRetirement("repository identity or non-default branch could not be verified")
	}
	return t, nil
}

func (t retirementTarget) request(ctx context.Context, close bool) (retirementRequest, error) {
	var out retirementRequest
	op, ref := t.op, t.ref
	number := strconv.FormatInt(op.Number, 10)
	method, path := http.MethodGet, t.repoPath+t.pullPath
	var body any
	if ref.Provider == "github" {
		if close {
			method, body = http.MethodPatch, map[string]string{"state": "closed"}
		}
		var pr retirementPull
		if err := t.api(ctx, method, path, body, &pr); err != nil {
			return out, err
		}
		if pr.Number != op.Number || pr.Head.Repo.ID != t.repo.ID || pr.Base.Repo.ID != t.repo.ID ||
			pr.Head.Ref != op.Branch || pr.Base.Ref != op.Base || pr.Head.SHA != op.Head || pr.Merged == nil ||
			pr.URL != "https://"+ref.Host+"/"+ref.Slug+"/pull/"+number {
			return out, refusedRetirement("pull request binding changed or is unverified")
		}
		state := pr.State
		if *pr.Merged {
			state = "merged"
		}
		return retirementRequest{state: state, url: pr.URL, node: pr.Node, closedAt: pr.ClosedAt}, nil
	}

	if close {
		method, body = http.MethodPut, map[string]string{"state_event": "close"}
	}
	var mr retirementMR
	if err := t.api(ctx, method, path, body, &mr); err != nil {
		return out, err
	}
	if mr.Number != op.Number || mr.SourceProject != t.repo.ID || mr.TargetProject != t.repo.ID ||
		mr.Source != op.Branch || mr.Target != op.Base || mr.SHA != op.Head ||
		mr.URL != "https://"+ref.Host+"/"+ref.Slug+"/-/merge_requests/"+number {
		return out, refusedRetirement("merge request binding changed or is unverified")
	}
	if mr.State == "opened" {
		mr.State = "open"
	}
	return retirementRequest{state: mr.State, url: mr.URL, closedAt: mr.ClosedAt, closedBy: mr.ClosedBy.Username}, nil
}

func (t retirementTarget) branchAbsent(eligible bool) (bool, error) {
	if eligible && t.op.Branch == t.repo.Default {
		return false, refusedRetirement("requires a non-default source branch")
	}
	var branch retirementBranch
	if err := t.api(t.ctx, http.MethodGet, t.repoPath+t.branchPath, nil, &branch); err != nil {
		if err.Error() == "publisher-provider-http-404" {
			return true, nil
		}
		return false, err
	}
	if branch.Name != t.op.Branch {
		return false, refusedRetirement("source branch identity changed")
	}
	if !eligible {
		return false, nil
	}
	if branch.Protected == nil || *branch.Protected || branch.Default {
		return false, refusedRetirement("source branch protection check refused")
	}
	head := branch.Commit.SHA
	if t.ref.Provider == "gitlab" {
		head = branch.Commit.ID
	}
	if head != t.op.Head {
		return false, refusedRetirement("source branch head changed")
	}
	return false, nil
}

func (t retirementTarget) requireEligibleSource() error {
	absent, err := t.branchAbsent(true)
	if err != nil {
		return err
	}
	if absent {
		return refusedRetirement("open request source branch is absent")
	}
	return nil
}

func (t retirementTarget) publishingActor(appActor string) (string, error) {
	if appActor != "" {
		return appActor, nil
	}
	var actor struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	}
	if err := t.api(t.ctx, http.MethodGet, "/user", nil, &actor); err != nil {
		return "", err
	}
	if t.ref.Provider == "gitlab" {
		actor.Login = actor.Username
	}
	if actor.Login == "" {
		return "", refusedRetirement("publishing identity could not be verified")
	}
	return actor.Login, nil
}

func (t retirementTarget) closureActor(ctx context.Context, observed retirementRequest) (string, error) {
	if t.ref.Provider == "gitlab" {
		return observed.closedBy, nil
	}
	if t.githubApp {
		return t.githubAppClosureActor(ctx, observed)
	}
	if observed.node == "" {
		return "", refusedRetirement("pull request node identity is unavailable")
	}
	const query = `query($id:ID!){node(id:$id){... on PullRequest{ id timelineItems(last:1,itemTypes:[CLOSED_EVENT,REOPENED_EVENT]){nodes{__typename ... on ClosedEvent{createdAt actor{__typename login}}}}}}}`
	var reply struct {
		Errors []json.RawMessage
		Data   struct {
			Node struct {
				ID            string
				TimelineItems struct {
					Nodes []struct {
						Type      string `json:"__typename"`
						CreatedAt time.Time
						Actor     struct {
							Type  string `json:"__typename"`
							Login string
						}
					}
				}
			}
		}
	}
	if err := t.api(ctx, http.MethodPost, "/graphql", map[string]any{"query": query, "variables": map[string]string{"id": observed.node}}, &reply); err != nil {
		return "", err
	}
	nodes := reply.Data.Node.TimelineItems.Nodes
	if len(reply.Errors) > 0 || reply.Data.Node.ID != observed.node || len(nodes) != 1 ||
		nodes[0].Type != "ClosedEvent" || !closeEventOf(nodes[0].CreatedAt, observed.closedAt) {
		return "", refusedRetirement("current closure event could not be attributed")
	}
	login := nodes[0].Actor.Login
	if nodes[0].Actor.Type == "Bot" && login != "" && !strings.HasSuffix(login, "[bot]") {
		login += "[bot]"
	}
	return login, nil
}

// closeEventOf: GitHub often stamps the close event one second after the pull request's own closing time.
func closeEventOf(event, closed time.Time) bool {
	late := event.Sub(closed)
	return late >= 0 && late <= 2*time.Second
}

// githubAppClosureActor reads who closed the pull request from its events: the App's pull request permission covers them,
// also in a private repository. The issue record with the closer would need the Issues permission.
func (t retirementTarget) githubAppClosureActor(ctx context.Context, observed retirementRequest) (string, error) {
	type event struct {
		Event     string    `json:"event"`
		CreatedAt time.Time `json:"created_at"`
		Actor     struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"actor"`
	}
	var last event
	for page := 1; ; page++ {
		var events []event
		path := fmt.Sprintf("%s/issues/%d/events?per_page=100&page=%d", t.repoPath, t.op.Number, page)
		if err := t.api(ctx, http.MethodGet, path, nil, &events); err != nil {
			return "", err
		}
		for _, e := range events {
			if e.Event == "closed" || e.Event == "reopened" {
				last = e
			}
		}
		if len(events) < 100 {
			break
		}
	}
	if last.Event != "closed" || !closeEventOf(last.CreatedAt, observed.closedAt) || last.Actor.Login == "" {
		return "", closureActorPending
	}
	// The events name the closer. The pull request read rechecks the repository, source, head and closure.
	fresh, err := t.request(ctx, false)
	if err != nil {
		return "", err
	}
	if observed.node == "" || fresh.state != "closed" || fresh.node != observed.node || !fresh.closedAt.Equal(observed.closedAt) {
		return "", refusedRetirement("pull request changed during closure attribution")
	}
	if last.Actor.Type != "Bot" {
		return "", refusedRetirement("provider closure actor differs from Fleet publishing identity")
	}
	return last.Actor.Login, nil
}

func (t retirementTarget) readClosureActor(observed retirementRequest) (string, error) {
	if !t.githubApp {
		return t.closureActor(t.ctx, observed)
	}
	readback, cancel := context.WithTimeout(t.ctx, 10*time.Second)
	defer cancel()
	deadline, _ := readback.Deadline()
	for readback.Err() == nil && time.Now().Before(deadline) {
		actor, err := t.closureActor(readback, observed)
		if readback.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		if !errors.Is(err, closureActorPending) {
			return actor, err
		}
		select {
		case <-readback.Done():
		case <-time.After(readbackPoll):
		}
	}
	return "", closureActorPending
}

func (t retirementTarget) close(appActor string) (RetirementObservation, error) {
	var out RetirementObservation
	actor, err := t.publishingActor(appActor)
	if err != nil {
		return out, err
	}
	if err := t.requireEligibleSource(); err != nil {
		return out, err
	}
	before, err := t.request(t.ctx, false)
	if err != nil {
		return out, err
	}
	if before.state != "open" {
		return out, refusedRetirement("request was no longer open and unmerged before close")
	}

	// The forge has no conditional close. Read back even after a failed reply, and
	// require the exact mutation receipt before using the timeline to attribute it.
	receipt, closeErr := t.request(t.ctx, true)
	after, readErr := t.request(t.ctx, false)
	if closeErr != nil || readErr != nil || receipt.state != "closed" || after.state != "closed" ||
		receipt.closedAt.IsZero() || !receipt.closedAt.Equal(after.closedAt) || before.node != receipt.node || before.node != after.node {
		return out, refusedRetirement(fmt.Sprintf("close outcome could not be attributed (observed state %q, close error %v, read error %v)", after.state, closeErr, readErr))
	}
	closedBy, err := t.readClosureActor(after)
	if err != nil {
		return out, err
	}
	if closedBy == "" || closedBy != actor {
		return out, refusedRetirement("provider closure actor differs from Fleet publishing identity")
	}
	return RetirementObservation{State: "closed", URL: after.url, ProviderRepositoryID: t.repo.ID,
		ClosedAt: after.closedAt.UTC().Format(time.RFC3339Nano), ClosedBy: closedBy}, nil
}

func (t retirementTarget) confirmedClosure() (retirementRequest, error) {
	request, err := t.request(t.ctx, false)
	if err != nil {
		return request, err
	}
	if request.state != "closed" || request.closedAt.IsZero() ||
		request.closedAt.UTC().Format(time.RFC3339Nano) != t.op.ClosedAt {
		return request, refusedRetirement("request no longer matches the confirmed Fleet closure")
	}
	actor, err := t.closureActor(t.ctx, request)
	if err != nil {
		return request, err
	}
	if actor == "" || actor != t.op.ClosedBy {
		return request, refusedRetirement("request closure is no longer attributable to Fleet")
	}
	return request, nil
}

func (t retirementTarget) delete(deleteBranch func(branch, head string) error) (RetirementObservation, error) {
	var out RetirementObservation
	request, err := t.confirmedClosure()
	if err != nil {
		return out, err
	}
	absent, err := t.branchAbsent(true)
	if err != nil {
		return out, err
	}
	if !absent {
		fresh, err := t.request(t.ctx, false)
		if err != nil {
			return out, err
		}
		if fresh.state != "closed" || !fresh.closedAt.Equal(request.closedAt) {
			return out, refusedRetirement("request changed before branch removal")
		}
		deleteErr := deleteBranch(t.op.Branch, t.op.Head)
		absent, err = t.branchAbsent(true)
		if err != nil {
			return out, err
		}
		if !absent {
			return out, fmt.Errorf("close_pr closed the request, but its branch still exists (delete error %v)", deleteErr)
		}
	}
	return RetirementObservation{State: "closed", URL: request.url, ProviderRepositoryID: t.repo.ID, BranchAbsent: true}, nil
}

func ManagedRetirementStep(ctx context.Context, ref contract.RepoRef, op Operation, api ForgeAPI, appActor string, deleteBranch func(branch, head string) error) (RetirementObservation, error) {
	var out RetirementObservation
	t, err := newRetirementTarget(ctx, ref, op, api)
	if err != nil {
		return out, err
	}
	t.githubApp = appActor != ""
	switch op.RetirementStep {
	case PreviewClose, PreviewBranchCleanup, ConfirmBranchCleanup:
		request, err := t.request(ctx, false)
		if err != nil {
			return out, err
		}
		if op.RetirementStep == PreviewClose {
			if request.state != "open" && request.state != "closed" {
				return out, refusedRetirement("close preview requires an unmerged request")
			}
		} else if request.state != "merged" && request.state != "closed" {
			return out, refusedRetirement("branch cleanup requires a merged or closed request")
		}
		if op.RetirementStep == ConfirmBranchCleanup &&
			(op.ProviderRepositoryID <= 0 || request.state != op.HygieneRequestState) {
			return out, refusedRetirement("branch cleanup state or repository changed since preview")
		}
		absent, err := t.branchAbsent(true)
		if err != nil {
			return out, err
		}
		if request.state == "open" && absent {
			return out, refusedRetirement("open request source branch is absent")
		}
		if op.RetirementStep == ConfirmBranchCleanup && !absent {
			fresh, err := t.request(ctx, false)
			if err != nil {
				return out, err
			}
			if fresh.state != request.state || fresh.node != request.node || !fresh.closedAt.Equal(request.closedAt) {
				return out, refusedRetirement("request changed before branch cleanup")
			}
			deleteErr := deleteBranch(op.Branch, op.Head)
			absent, err = t.branchAbsent(true)
			if err != nil {
				return out, err
			}
			if !absent {
				return out, fmt.Errorf("leased branch removal is unconfirmed: %v", deleteErr)
			}
		}
		return RetirementObservation{State: request.state, URL: request.url, ProviderRepositoryID: t.repo.ID, BranchAbsent: absent}, nil
	case RetireInspect:
		request, err := t.request(t.ctx, false)
		if err != nil {
			return out, err
		}
		if request.state != "open" && request.state != "closed" {
			return out, refusedRetirement("request must be open or already closed and unmerged")
		}
		observation := RetirementObservation{State: request.state, URL: request.url, ProviderRepositoryID: t.repo.ID}
		if request.state == "open" {
			return observation, t.requireEligibleSource()
		}
		observation.BranchAbsent, err = t.branchAbsent(false)
		return observation, err
	case RetireClose:
		if op.ProviderRepositoryID <= 0 {
			return out, refusedRetirement("missing verified repository identity for close")
		}
		return t.close(appActor)
	case RetireDelete, RetireComment:
		if op.ProviderRepositoryID <= 0 || op.ClosedAt == "" || op.ClosedBy == "" {
			return out, refusedRetirement("missing confirmed closure for retirement")
		}
		if op.RetirementStep == RetireDelete {
			return t.delete(deleteBranch)
		}
		if _, err := t.confirmedClosure(); err != nil {
			return out, err
		}
		return out, t.api(t.ctx, http.MethodPost, t.repoPath+t.notePath, map[string]string{"body": op.Body}, nil)
	default:
		return out, refusedRetirement("invalid retirement step")
	}
}

// RunPublishingHygiene performs a read-only preview or a branch-only cleanup.
func RunPublishingHygiene(ref contract.RepoRef, op Operation, provider func(Operation) (RetirementObservation, error)) (map[string]any, error) {
	observation, err := provider(op)
	if err != nil {
		return nil, err
	}
	state := "PREVIEW"
	if op.RetirementStep == ConfirmBranchCleanup {
		state = "BRANCH_ABSENT"
	}
	return map[string]any{
		"action": ClosePR, "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug,
		"number": op.Number, "branch": op.Branch, "headSha": op.Head, "url": observation.URL,
		"state": state, "branchAbsent": observation.BranchAbsent, "requestState": observation.State,
		"providerRepositoryId": observation.ProviderRepositoryID,
	}, nil
}

func IsHygieneStep(step string) bool {
	return step == PreviewClose || step == PreviewBranchCleanup || step == ConfirmBranchCleanup
}

// RunRetirement orders provider operations around committed coordinator checkpoints. A closing
// intent alone authorizes no replay. Only a durable, positively attributed closure permits deletion.
func RunRetirement(
	ref contract.RepoRef, op Operation,
	provider func(Operation) (RetirementObservation, error),
	checkpoint func(contract.PublishingRetirementRequest) (contract.PublishingRetirementReply, error),
) (map[string]any, error) {
	retirement, err := checkpoint(contract.PublishingRetirementRequest{Checkpoint: "lookup"})
	if err != nil {
		return nil, err
	}
	result := func(requestURL string, alreadyClosed, absent bool) map[string]any {
		kind := "pull_request"
		if ref.Provider == "gitlab" {
			kind = "merge_request"
		}
		return map[string]any{
			"action": ClosePR, "provider": ref.Provider, "host": ref.Host, "repo": ref.Slug,
			"kind": kind, "number": op.Number, "url": requestURL, "branch": op.Branch,
			"headSha": op.Head, "state": "CLOSED", "alreadyClosed": alreadyClosed, "branchAbsent": absent,
		}
	}
	block := func(cause error) error {
		_, err := checkpoint(contract.PublishingRetirementRequest{Checkpoint: "block", Reason: textPointer(cause.Error())})
		return errors.Join(cause, err)
	}
	switch retirement.State {
	case "done":
		if retirement.Reason != nil {
			return nil, errors.New(*retirement.Reason)
		}
		return result(retirementURL(ref, op.Number), true, !op.KeepBranch), nil
	case "closing":
		return nil, refusedRetirement("recorded close is unconfirmed; branch left intact")
	case "blocked":
		if retirement.Reason != nil {
			return nil, errors.New(*retirement.Reason)
		}
		return nil, refusedRetirement("recorded retirement is blocked; branch left intact")
	case "new":
		op.RetirementStep = RetireInspect
		observation, err := provider(op)
		if err != nil {
			return nil, err
		}
		if observation.State == "closed" {
			return result(observation.URL, true, observation.BranchAbsent), nil
		}
		if observation.State != "open" || observation.ProviderRepositoryID <= 0 || op.HygieneRequestState == "closed" {
			return nil, refusedRetirement("open request preflight is unconfirmed")
		}
		op.ProviderRepositoryID = observation.ProviderRepositoryID
		if _, err := checkpoint(contract.PublishingRetirementRequest{Checkpoint: "begin", ProviderRepositoryId: &op.ProviderRepositoryID}); err != nil {
			return nil, err
		}
		if op.KeepBranch { // keep-branch closes recheck desired state right before the provider close
			if _, err := checkpoint(contract.PublishingRetirementRequest{Checkpoint: "preclose"}); err != nil {
				return nil, err
			}
		}
		op.RetirementStep = RetireClose
		receipt, err := provider(op)
		if err != nil {
			return nil, block(err)
		}
		if receipt.State != "closed" || receipt.ProviderRepositoryID != op.ProviderRepositoryID || receipt.ClosedAt == "" || receipt.ClosedBy == "" {
			return nil, block(refusedRetirement("positive closure receipt is missing"))
		}
		retirement, err = checkpoint(contract.PublishingRetirementRequest{Checkpoint: "confirm", ClosedAt: &receipt.ClosedAt, ClosedBy: &receipt.ClosedBy})
		if err != nil {
			return nil, err
		}
	}
	if retirement.State != "closed" || retirement.ProviderRepositoryId == nil || retirement.ClosedAt == nil || retirement.ClosedBy == nil {
		return nil, refusedRetirement("durable closure proof is missing")
	}
	op.ProviderRepositoryID, op.ClosedAt, op.ClosedBy = *retirement.ProviderRepositoryId, *retirement.ClosedAt, *retirement.ClosedBy
	url, branchAbsent := retirementURL(ref, op.Number), false
	if !op.KeepBranch {
		op.RetirementStep = RetireDelete
		deleted, err := provider(op)
		if err != nil {
			if strings.HasPrefix(err.Error(), RetirementFence) {
				return nil, block(err)
			}
			return nil, err
		}
		if deleted.State != "closed" || !deleted.BranchAbsent || deleted.ProviderRepositoryID != op.ProviderRepositoryID {
			return nil, errors.New("close_pr branch removal is unconfirmed")
		}
		url, branchAbsent = deleted.URL, true
	}
	if _, err := checkpoint(contract.PublishingRetirementRequest{Checkpoint: "finish"}); err != nil {
		return nil, err
	}
	if strings.TrimSpace(op.Body) != "" {
		op.RetirementStep = RetireComment
		if _, err := provider(op); err != nil {
			if op.KeepBranch {
				return nil, fmt.Errorf("close_pr closed the request, but the comment is unconfirmed: %w", err)
			}
			return nil, fmt.Errorf("close_pr closed the request and removed the branch, but the comment is unconfirmed: %w", err)
		}
		if _, err := checkpoint(contract.PublishingRetirementRequest{Checkpoint: "comment_confirmed"}); err != nil {
			return nil, err
		}
	}
	return result(url, false, branchAbsent), nil
}

func textPointer(s string) *string { return &s }

func retirementURL(ref contract.RepoRef, number int64) string {
	path := "/pull/"
	if ref.Provider == "gitlab" {
		path = "/-/merge_requests/"
	}
	return "https://" + ref.Host + "/" + ref.Slug + path + strconv.FormatInt(number, 10)
}

// DeleteBranchArgs leases deletion against the exact head from the provider observation.
func DeleteBranchArgs(branch, head, remote string) []string {
	ref := "refs/heads/" + branch
	return []string{"push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease=" + ref + ":" + head, "--", remote, ":" + ref}
}
