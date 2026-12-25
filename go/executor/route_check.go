package main

// The route test's own checks (docs/designs/fleet-route-health.md): what a run does before its agent starts, without an
// AI call or a push. A real fetch and a worktree added and removed in this host's checkout of the project.

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"fleet/contract"
)

const (
	routeFetchWait    = 2 * probeWait
	routeWorktreeWait = 3 * probeWait
)

// routeChecks reports route-fetch and route-worktree. repair first prunes the checkout's stale worktree records, the one
// safe repair beside the fresh fetch and readiness every test makes.
func (e *executor) routeChecks(project contract.ProjectContext, repair bool) []contract.ReadinessCheck {
	report := func(target, fetch, tree string) []contract.ReadinessCheck {
		return []contract.ReadinessCheck{check(contract.RouteCheckFetch, target, fetch), check(contract.RouteCheckWorktree, target, tree)}
	}
	if len(project.Repos) == 0 {
		return report(e.host, "", "")
	}
	env, repo := hostEnvironment(project, e.host)
	if env == nil || str0(env.CheckoutPath) == "" {
		return report(e.host, "checkout-missing", "checkout-missing")
	}
	top := str0(env.CheckoutPath)
	if resolved, err := canon(top); err != nil {
		return report(top, "checkout-missing", "checkout-missing")
	} else if overlaps(resolved, e.forbidden()) {
		return report(top, "checkout-forbidden", "checkout-forbidden")
	}
	if repair {
		ctx, cancel := context.WithTimeout(e.baseCtx(), routeFetchWait)
		defer cancel()
		// A failed prune shows in the worktree check below.
		_ = boundedRunContext(ctx, hardenedGit("-C", top, "worktree", "prune"), routeFetchWait)
	}
	def := ""
	if repo != nil {
		def = str0(repo.DefaultBranch)
	}
	ctx, cancel := context.WithTimeout(e.baseCtx(), routeFetchWait)
	defer cancel()
	fetch := ""
	if _, ok := gitFetchBaseContext(ctx, top, project, repo, false, def); !ok {
		fetch = "fetch-failed"
	}
	return report(top, fetch, routeWorktree(e.baseCtx(), top, e.sessions, routeWorktreeWait))
}

// routeWorktree adds a detached worktree of the checkout where runs get theirs and removes it; "" when both worked.
func routeWorktree(ctx context.Context, top, sessions string, wait time.Duration) string {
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
	if boundedRunContext(ctx, hardenedGit("-C", top, "worktree", "add", "--detach", work, "HEAD"), wait) != nil {
		failed = "worktree-add-failed"
	}
	// Removed also after a failed add, which can leave a record behind.
	cleanup, done := context.WithTimeout(context.Background(), wait)
	defer done()
	if boundedRunContext(cleanup, hardenedGit("-C", top, "worktree", "remove", "--force", work), wait) != nil && failed == "" {
		failed = "worktree-remove-failed"
	}
	return failed
}
