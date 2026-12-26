package main

// The route test's own checks (docs/designs/fleet-route-health.md): what a run does before its agent starts, without an
// AI call or a push. A real fetch of the configured remote and a temporary worktree in this host's checkout.

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"time"

	"fleet/contract"
)

const (
	routeFetchWait    = probeWait
	routeWorktreeWait = 3 * probeWait
)

// routeChecks reports route-fetch and route-worktree for every checkout of the project on this host. repair first
// prunes the checkout's stale worktree records, the one safe repair beside the fresh fetch and readiness every test makes.
func (e *executor) routeChecks(project contract.ProjectContext, repair bool) []contract.ReadinessCheck {
	if len(project.Repos) == 0 {
		return routeReport(e.host, "", "")
	}
	var out []contract.ReadinessCheck
	for _, env := range project.Environments {
		if str0(env.HostId) == e.host && str0(env.CheckoutPath) != "" {
			out = append(out, e.routeCheckout(project, str0(env.CheckoutPath), gitRepo(project, env.Repo), repair)...)
		}
	}
	if out == nil {
		return routeReport(e.host, "checkout-missing", "checkout-missing")
	}
	return out
}

func routeReport(target, fetch, tree string) []contract.ReadinessCheck {
	return []contract.ReadinessCheck{check(contract.RouteCheckFetch, target, fetch), check(contract.RouteCheckWorktree, target, tree)}
}

func (e *executor) routeCheckout(project contract.ProjectContext, top string, repo *contract.ProjectRepo, repair bool) []contract.ReadinessCheck {
	if resolved, err := canon(top); err != nil {
		return routeReport(top, "checkout-missing", "checkout-missing")
	} else if overlaps(resolved, e.forbidden()) {
		return routeReport(top, "checkout-forbidden", "checkout-forbidden")
	}
	if repair {
		// A failed prune shows in the worktree check below.
		_ = boundedRunContext(e.baseCtx(), hardenedGit("-C", top, "worktree", "prune").Cmd, routeFetchWait)
	}
	ref := "refs/fleet/route-test/" + rand.Text()
	fetch := routeFetch(e.baseCtx(), top, project, repo, ref)
	base := ref
	if fetch != "" {
		base = "HEAD"
	}
	tree := routeWorktree(e.baseCtx(), top, e.sessions, base, routeWorktreeWait)
	// The fetch may have written the ref just before cancellation. Give cleanup its own deadline.
	del := hardenedGit("-C", top, "update-ref", "-d", ref)
	var stderr tailBuf
	del.Stderr = &stderr
	if err := boundedRunContext(context.Background(), del.Cmd, routeFetchWait); err != nil && fetch == "" {
		fetch = contract.RouteFetchFailed + ": temporary ref cleanup: " + gitFailureReason(err, stderr.String())
	}
	out := routeReport(top, fetch, tree)
	if tree == "worktree-root-readonly" {
		// The folder for worktrees is the host's, not this checkout's: one fault for every route that meets it.
		out[1].Target = e.host
	}
	return out
}

func routeFetch(ctx context.Context, top string, project contract.ProjectContext, repo *contract.ProjectRepo, ref string) string {
	if repo == nil || !validRemote(str0(repo.Remote)) {
		return contract.RouteFetchFailed + ": invalid-remote"
	}
	access, err := gitEnv(project, repo, connectionsDir())
	if err != nil {
		return contract.RouteFetchFailed + ": " + err.Error()
	}
	// A private ref pins the tip across worktree creation without changing origin's refs or FETCH_HEAD.
	refspec := "refs/heads/" + startBranch(project, repo) + ":" + ref
	c := readinessRemoteGit(access, "-C", top, "fetch", "--quiet", "--no-tags", "--no-prune", "--no-prune-tags", "--no-write-fetch-head",
		"--no-auto-maintenance", "--recurse-submodules=no", "--refmap=", "--", *repo.Remote, refspec)
	var stderr tailBuf
	c.Stderr = &stderr
	if err := boundedRunContext(ctx, c, routeFetchWait); err != nil {
		return contract.RouteFetchFailed + ": " + gitFailureReason(err, stderr.String())
	}
	return ""
}

// routeWorktree adds a detached worktree of the checkout where runs get theirs and removes it; "" when both worked.
func routeWorktree(ctx context.Context, top, sessions, ref string, wait time.Duration) string {
	if sessions != "" {
		if err := os.MkdirAll(sessions, 0700); err != nil {
			return "worktree-root-readonly"
		}
	}
	dir, err := os.MkdirTemp(sessions, ".route-test-*")
	if err != nil {
		return "worktree-root-readonly"
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "worktree")
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	failed := ""
	if boundedRunContext(ctx, hardenedGit("-C", top, "worktree", "add", "--detach", work, ref).Cmd, wait) != nil {
		failed = "worktree-add-failed"
	}
	// Removed also after a failed add, which can leave a record behind.
	cleanup, done := context.WithTimeout(context.Background(), wait)
	defer done()
	if boundedRunContext(cleanup, hardenedGit("-C", top, "worktree", "remove", "--force", work).Cmd, wait) != nil && failed == "" {
		failed = "worktree-remove-failed"
	}
	return failed
}
