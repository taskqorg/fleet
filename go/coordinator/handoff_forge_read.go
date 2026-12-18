package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

// handoffGitHubObservation is an evidence candidate, not authority to publish or suppress a question.
type handoffGitHubObservation struct {
	Project, Repository, Branch, Head string
	Number                            int64
	ObservedAt                        time.Time
}

type handoffGitHubReader func(context.Context, string, string, map[string]string, time.Duration) ([]byte, error)

// observeHandoffGitHubPR resolves one PR through the active project connection without the shared forge cache.
// ObservedAt is taken before the request, a conservative lower bound on when the response was fetched.
func observeHandoffGitHubPR(ctx context.Context, a *App, project, owner, repo, branch string, number int64) (handoffGitHubObservation, error) {
	return observeHandoffGitHubPRWith(ctx, func(ctx context.Context, project, tool string, args map[string]string, ttl time.Duration) ([]byte, error) {
		return readGitHubKeyed(ctx, a, project, tool, args, ttl)
	}, time.Now, project, owner, repo, branch, number)
}

func observeHandoffGitHubPRWith(ctx context.Context, read handoffGitHubReader, now func() time.Time, project, owner, repo, branch string, number int64) (handoffGitHubObservation, error) {
	var none handoffGitHubObservation
	if project == "" || owner == "" || repo == "" || branch == "" || number <= 0 {
		return none, fmt.Errorf("handoff PR identity incomplete")
	}
	started := now().UTC()
	body, err := read(ctx, project, "pull_get", map[string]string{"owner": owner, "repo": repo, "number": strconv.FormatInt(number, 10)}, 0)
	if err != nil {
		return none, err
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	var pr ghPull
	if err := json.Unmarshal(body, &pr); err != nil {
		return none, fmt.Errorf("handoff PR response invalid: %w", err)
	}
	name := owner + "/" + repo
	if pr.Number != number || pr.State != "open" || pr.MergedAt != nil ||
		pr.Head.Ref != branch || !strings.EqualFold(pr.Head.Repo.FullName, name) ||
		!strings.EqualFold(pr.Base.Repo.FullName, name) || !contract.ValidPublishingSHA(pr.Head.SHA) {
		return none, fmt.Errorf("handoff PR response does not establish the expected open change")
	}
	return handoffGitHubObservation{Project: project, Repository: name, Branch: branch, Head: pr.Head.SHA, Number: number, ObservedAt: started}, nil
}
