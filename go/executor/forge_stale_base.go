package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"fleet/contract"
	"fleet/projectpublisher"
)

const (
	defaultStaleBaseDays      int64 = 7
	maxStaleBaseDays          int64 = 3650
	defaultBranchUpdateMethod       = "rebase"
)

type staleBaseUpdate struct {
	Updated         bool
	Method          string
	PreviousHeadSha string
	HeadSha         string
	BaseHeadSha     string
	AgeDays         int64
	ThresholdDays   int64
}

func clampStaleBaseDays(days int64) int64 {
	if days <= 0 {
		return 0
	}
	if days > maxStaleBaseDays {
		return maxStaleBaseDays
	}
	return days
}

func staleBaseDays(ctx forgeContext) int64 {
	if ctx.StaleBaseDays != nil {
		return clampStaleBaseDays(*ctx.StaleBaseDays)
	}
	return defaultStaleBaseDays
}

func projectStaleBaseDays(project contract.ProjectContext) int64 {
	if project.Integration != nil && project.Integration.StaleBaseDays != nil {
		return clampStaleBaseDays(*project.Integration.StaleBaseDays)
	}
	return defaultStaleBaseDays
}

func branchUpdateMethod(ctx forgeContext) string {
	// Fleet's own repository policy forbids merge commits on PR branches.
	if ref, ok := ctx.resolvedRef(); ok && projectpublisher.Required(ref) {
		return defaultBranchUpdateMethod
	}
	if strings.EqualFold(strings.TrimSpace(ctx.BranchUpdateMethod), "merge") {
		return "merge"
	}
	return defaultBranchUpdateMethod
}

// staleBaseAgeSeconds reports how many seconds older the merge base between baseRef and headRef
// is than baseRef. Fails closed if either ref, their merge base, or commit timestamps are missing.
func staleBaseAgeSeconds(dir, baseRef, headRef string) (baseHead, mergeBase string, ageSec int64, err error) {
	bOut, err := boundedOutput(hardenedGit("-C", dir, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}").Cmd, probeWait)
	if err != nil {
		return "", "", 0, fmt.Errorf("base ref %s unavailable", baseRef)
	}
	baseHead = strings.TrimSpace(string(bOut))
	hOut, err := boundedOutput(hardenedGit("-C", dir, "rev-parse", "--verify", "--quiet", headRef+"^{commit}").Cmd, probeWait)
	if err != nil {
		return baseHead, "", 0, fmt.Errorf("head ref %s unavailable", headRef)
	}
	head := strings.TrimSpace(string(hOut))
	mbOut, err := boundedOutput(hardenedGit("-C", dir, "merge-base", baseHead, head).Cmd, probeWait)
	if err != nil {
		return baseHead, "", 0, fmt.Errorf("no common merge base between %s and %s", baseRef, headRef)
	}
	mergeBase = strings.TrimSpace(string(mbOut))
	if mergeBase == baseHead {
		return baseHead, mergeBase, 0, nil
	}
	baseTS, err := gitCommitTimestamp(dir, baseHead)
	if err != nil {
		return baseHead, mergeBase, 0, err
	}
	mbTS, err := gitCommitTimestamp(dir, mergeBase)
	if err != nil {
		return baseHead, mergeBase, 0, err
	}
	if baseTS <= mbTS {
		return baseHead, mergeBase, 0, nil
	}
	return baseHead, mergeBase, baseTS - mbTS, nil
}

func gitCommitTimestamp(dir, sha string) (int64, error) {
	out, err := boundedOutput(hardenedGit("-C", dir, "show", "-s", "--format=%ct", sha).Cmd, probeWait)
	if err != nil {
		return 0, fmt.Errorf("read commit timestamp for %s: %w", sha, err)
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse commit timestamp for %s: %w", sha, err)
	}
	return ts, nil
}

func fetchStaleBaseRef(ctx forgeContext, baseBranch string) error {
	refspec := "+refs/heads/" + baseBranch + ":refs/remotes/origin/" + baseBranch
	remote := strings.TrimSpace(ctx.Remote)
	if remote == "" {
		if ref, ok := ctx.resolvedRef(); ok && ref.Host != "" && ref.Slug != "" {
			remote = "https://" + ref.Host + "/" + ref.Slug + ".git"
		} else {
			remote = "origin"
		}
	}
	if ctx.Connection == contract.FleetGitConnection {
		// The publishing tools hold no Fleet read token: they read with the login they push with, never with the host's SSH.
		ref, _ := ctx.resolvedRef()
		remote = "https://" + ref.Host + "/" + ref.Slug + ".git"
	} else if ctx.Connection != "" {
		repo := &contract.ProjectRepo{Connection: &ctx.Connection}
		env, err := gitEnv(contract.ProjectContext{}, repo, ctx.ConnectionsDir)
		if err != nil {
			return fmt.Errorf("prepare git credentials for %s: %w", baseBranch, err)
		}
		c := cleanCmd("git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-C", ctx.Workdir, "fetch", "--quiet", "--no-tags", remote, refspec)
		c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		c.Env = append(c.Env, env...)
		if _, err := boundedOutput(c.Cmd, probeWait); err != nil {
			return fmt.Errorf("fetch %s from remote failed: %w", baseBranch, err)
		}
		return nil
	}
	provider := strings.ToLower(strings.TrimSpace(ctx.Provider))
	if provider == "" {
		provider = "github"
	}
	if ctx.Store != "" && provider == "github" && strings.HasPrefix(remote, "https://") {
		c := forgeCommand(ctx, "git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential", "fetch", "--quiet", "--no-tags", remote, refspec)
		if _, err := boundedOutput(c, probeWait); err != nil {
			return fmt.Errorf("fetch %s from remote failed: %w", baseBranch, err)
		}
		return nil
	}
	c := cleanCmd("git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-C", ctx.Workdir, "fetch", "--quiet", "--no-tags", remote, refspec)
	c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if _, err := boundedOutput(c.Cmd, probeWait); err != nil {
		return fmt.Errorf("fetch %s from remote failed: %w", baseBranch, err)
	}
	return nil
}

func staleBaseGitIdentityEnv(ctx forgeContext) []string {
	name := strings.TrimSpace(ctx.AuthorName)
	email := strings.TrimSpace(ctx.AuthorEmail)
	if name == "" {
		name = "Fleet"
	}
	if email == "" {
		email = "fleet@users.noreply.github.com"
	}
	return []string{
		"GIT_AUTHOR_NAME=" + name,
		"GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + name,
		"GIT_COMMITTER_EMAIL=" + email,
	}
}

func conflictingFiles(dir string) []string {
	out, err := boundedOutput(hardenedGit("-C", dir, "diff", "--name-only", "--diff-filter=U").Cmd, probeWait)
	if err != nil {
		return nil
	}
	var files []string
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.TrimSpace(line)
		if f != "" && !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	slices.Sort(files)
	return files
}

func isBareGitDir(dir string) bool {
	out, err := boundedOutput(hardenedGit("-C", dir, "rev-parse", "--is-bare-repository").Cmd, probeWait)
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// ensureFreshBaseBeforePublish runs after privatePublishingCheckout so credentialed Git never
// touches a sandbox-writable private worktree. When the branch's merge base is more than
// staleBaseDays (default 7; 0 disables) older than origin/<base>, it updates the branch from
// origin/<base> using the repository policy (rebase or merge) with rerere disabled. Conflicts
// abort cleanly and return an error naming the conflicting files.
func ensureFreshBaseBeforePublish(ctx forgeContext, args publishingArgs) (publishingArgs, staleBaseUpdate, error) {
	days := staleBaseDays(ctx)
	if days <= 0 || ctx.SkipWorktreeHead || ctx.ReadOnly || ctx.Workdir == "" || ctx.Branch == "" || args.PackArtifactId != nil {
		return args, staleBaseUpdate{}, nil
	}
	baseBranch := strings.TrimPrefix(strings.TrimSpace(ctx.Base), "refs/heads/")
	if baseBranch == "" {
		baseBranch = "main"
	}
	if ctx.Branch == baseBranch || ctx.Branch == "main" {
		return args, staleBaseUpdate{}, nil
	}
	symOut, symErr := boundedOutput(hardenedGit("-C", ctx.Workdir, "symbolic-ref", "--short", "HEAD").Cmd, probeWait)
	if symErr != nil || strings.TrimSpace(string(symOut)) != ctx.Branch {
		return args, staleBaseUpdate{}, errors.New("execution branch changed")
	}
	headOut, err := boundedOutput(hardenedGit("-C", ctx.Workdir, "rev-parse", "--verify", "HEAD^{commit}").Cmd, probeWait)
	if err != nil {
		return args, staleBaseUpdate{}, errors.New("execution head unavailable")
	}
	curHead := strings.TrimSpace(string(headOut))
	if args.ExpectedHeadSha != nil && strings.TrimSpace(*args.ExpectedHeadSha) != "" && curHead != strings.TrimSpace(*args.ExpectedHeadSha) {
		return args, staleBaseUpdate{}, errors.New("local branch head does not match reviewed head_sha")
	}

	if err := fetchStaleBaseRef(ctx, baseBranch); err != nil {
		return args, staleBaseUpdate{}, fmt.Errorf("stale base check could not fetch origin/%s: %w", baseBranch, err)
	}
	baseRef := "refs/remotes/origin/" + baseBranch
	baseHead, _, ageSec, err := staleBaseAgeSeconds(ctx.Workdir, baseRef, "HEAD")
	if err != nil {
		return args, staleBaseUpdate{}, fmt.Errorf("stale base check against origin/%s failed: %w", baseBranch, err)
	}
	if ageSec <= days*86400 {
		return args, staleBaseUpdate{}, nil
	}
	ageDays := ageSec / 86400

	runDir := ctx.Workdir
	if isBareGitDir(ctx.Workdir) {
		wtDir, err := os.MkdirTemp("", "fleet-stale-base-wt-")
		if err != nil {
			return args, staleBaseUpdate{}, fmt.Errorf("stale base update: could not create staging worktree: %w", err)
		}
		if _, err := boundedOutput(hardenedGit("-C", ctx.Workdir, "worktree", "add", wtDir, ctx.Branch).Cmd, probeWait); err != nil {
			_ = removeTree(wtDir)
			return args, staleBaseUpdate{}, fmt.Errorf("stale base update: could not checkout branch in staging worktree: %w", err)
		}
		defer func() {
			_, _ = boundedOutput(hardenedGit("-C", ctx.Workdir, "worktree", "remove", "--force", wtDir).Cmd, probeWait)
			_ = removeTree(wtDir)
		}()
		runDir = wtDir
	} else {
		dirty, err := boundedOutput(hardenedGit("-C", ctx.Workdir, "status", "--porcelain", "--untracked-files=no").Cmd, probeWait)
		if err != nil {
			return args, staleBaseUpdate{}, fmt.Errorf("check worktree status before stale base update: %w", err)
		}
		if strings.TrimSpace(string(dirty)) != "" {
			return args, staleBaseUpdate{}, fmt.Errorf("stale base update from %s (%d days behind, threshold %d days) stopped: worktree has uncommitted changes; commit or discard them and retry", baseBranch, ageDays, days)
		}
	}

	method := branchUpdateMethod(ctx)
	var updateCmd = hardenedGit("-C", runDir, "-c", "rerere.enabled=false", "-c", "rerere.autoupdate=false", "rebase", baseHead)
	if method == "merge" {
		updateCmd = hardenedGit("-C", runDir, "-c", "rerere.enabled=false", "-c", "rerere.autoupdate=false", "merge", "--no-edit", baseHead)
	}
	updateCmd.Env = append(updateCmd.Env, staleBaseGitIdentityEnv(ctx)...)
	if _, err := boundedOutput(updateCmd.Cmd, probeWait); err != nil {
		conflicts := conflictingFiles(runDir)
		if method == "merge" {
			_, _ = boundedOutput(hardenedGit("-C", runDir, "merge", "--abort").Cmd, probeWait)
		} else {
			_, _ = boundedOutput(hardenedGit("-C", runDir, "rebase", "--abort").Cmd, probeWait)
		}
		if len(conflicts) > 0 {
			return args, staleBaseUpdate{}, fmt.Errorf("stale base update (%s from %s, %d days behind, threshold %d days) stopped due to conflicts in: %s; resolve conflicts manually", method, baseBranch, ageDays, days, strings.Join(conflicts, ", "))
		}
		return args, staleBaseUpdate{}, fmt.Errorf("stale base update (%s from %s, %d days behind, threshold %d days) failed: %v", method, baseBranch, ageDays, days, err)
	}

	newHeadOut, err := boundedOutput(hardenedGit("-C", runDir, "rev-parse", "--verify", "HEAD^{commit}").Cmd, probeWait)
	if err != nil {
		return args, staleBaseUpdate{}, fmt.Errorf("read updated branch head after stale base update: %w", err)
	}
	newHead := strings.TrimSpace(string(newHeadOut))
	if args.ExpectedHeadSha != nil && strings.TrimSpace(*args.ExpectedHeadSha) != "" {
		args.ExpectedHeadSha = &newHead
	}
	return args, staleBaseUpdate{
		Updated:         true,
		Method:          method,
		PreviousHeadSha: curHead,
		HeadSha:         newHead,
		BaseHeadSha:     baseHead,
		AgeDays:         ageDays,
		ThresholdDays:   days,
	}, nil
}

// syncUpdatedPrivateWorktree performs a local uncredentialed sync of newHead from the isolated
// publishing stage back into the verified private worktree after a successful push, only when
// the worktree is clean and still at ctx.privateHead.
func syncUpdatedPrivateWorktree(ctx forgeContext, newHead string) {
	if ctx.privateWorkdir == "" || ctx.privateHead == "" || newHead == "" || newHead == ctx.privateHead {
		return
	}
	repo, err := privateWorktreeGit(ctx.privateWorkdir)
	if err != nil {
		return
	}
	dirty, err := boundedOutput(hardenedGit("-C", ctx.privateWorkdir, "status", "--porcelain", "--untracked-files=no").Cmd, probeWait)
	if err != nil || strings.TrimSpace(string(dirty)) != "" {
		return
	}
	curOut, err := boundedOutput(hardenedGit("-C", ctx.privateWorkdir, "rev-parse", "--verify", "HEAD^{commit}").Cmd, probeWait)
	if err != nil || strings.TrimSpace(string(curOut)) != ctx.privateHead {
		return
	}
	if err := fetchLocalGit(repo, ctx.Workdir, newHead); err != nil {
		return
	}
	_, _ = boundedOutput(hardenedGit("-C", ctx.privateWorkdir, "reset", "--hard", newHead).Cmd, probeWait)
}

// reviewBaseBranch: the default branch a review compares its head with.
func reviewBaseBranch(project contract.ProjectContext, boundRepo *contract.ProjectRepo) string {
	if boundRepo != nil && boundRepo.DefaultBranch != nil && *boundRepo.DefaultBranch != "" {
		return *boundRepo.DefaultBranch
	} else if repos := project.Repos; len(repos) > 0 && repos[0].DefaultBranch != nil && *repos[0].DefaultBranch != "" {
		return *repos[0].DefaultBranch
	}
	return "main"
}

// checkReviewHeadStaleBase fetches fresh origin/<defaultBranch> and fails closed if freshness
// cannot be established or if head's merge base is older than staleBaseDays.
func checkReviewHeadStaleBase(top string, project contract.ProjectContext, boundRepo *contract.ProjectRepo, head string) error {
	days := projectStaleBaseDays(project)
	if days <= 0 {
		return nil
	}
	def := reviewBaseBranch(project, boundRepo)
	if err := fetchOriginBranch(top, project, def); err != nil {
		return errors.New(fetchRefusal("stale-base: could not fetch origin/"+def+" to verify review head "+head+" freshness", err))
	}
	_, _, ageSec, err := staleBaseAgeSeconds(top, "refs/remotes/origin/"+def, head)
	if err != nil {
		return fmt.Errorf("stale-base: could not verify review head %s against origin/%s: %w", head, def, err)
	}
	if ageSec > days*86400 {
		return fmt.Errorf("stale-base: review head %s merge base is %d days older than origin/%s (threshold %d days); update the branch from %s and republish before review", head, ageSec/86400, def, days, def)
	}
	return nil
}
