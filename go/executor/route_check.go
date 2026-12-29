package main

// The route test's own checks (docs/designs/fleet-route-health.md): what a run does before its agent starts, without an
// AI call or a push. A real fetch and a worktree added and removed in this host's checkout of the project.

import (
	"cmp"
	"context"
	"os"
	"os/exec"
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
	def := startBranch(project, repo)
	ctx, cancel := context.WithTimeout(e.baseCtx(), routeFetchWait)
	defer cancel()
	reason := ""
	run := func(c *exec.Cmd) error {
		var stderr tailBuf
		c.Stderr = &stderr
		err := boundedRunContext(ctx, c, routeFetchWait)
		if err != nil && reason == "" {
			reason = gitFailureReason(err, stderr.String())
		}
		return err
	}
	// The worktree is added at what was fetched, as a run's is.
	ref, fetch := routeFetch(run, top, project, repo, def)
	if fetch != "" {
		if reason != "" {
			fetch = reason
		}
		fetch = cmp.Or(readCause(fetch), contract.RouteFetchFailed+": "+fetch)
	}
	tree := routeWorktree(e.baseCtx(), top, e.sessions, ref, routeWorktreeWait)
	out := routeReport(top, fetch, tree)
	if tree == "worktree-root-readonly" {
		// The folder for worktrees is the host's, not this checkout's: one fault for every route that meets it.
		out[1].Target = e.host
	}
	return out
}

func routeFetch(run func(*exec.Cmd) error, top string, project contract.ProjectContext, repo *contract.ProjectRepo, branch string) (string, string) {
	if repo == nil {
		return "HEAD", "checkout repository binding is missing"
	}
	if want, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host)); ok {
		if err := verifyCheckoutOriginWith(run, top, want); err != nil {
			return "HEAD", err.Error()
		}
	}
	base, ok := gitFetchBaseWith(run, top, project, repo, false, branch)
	if ok {
		return base, ""
	} else if base != "" {
		return "HEAD", base
	}
	return "HEAD", "no repository access for this checkout"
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
