package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

const (
	defaultStaleBaseDays      = 7
	defaultBranchUpdateMethod = "rebase"
)

type staleBaseUpdate struct {
	Updated         bool
	Method          string
	PreviousHeadSha string
	HeadSha         string
	BaseHeadSha     string
	AgeDays         int
	ThresholdDays   int
}

func staleBaseDays(ctx forgeContext) int {
	if ctx.StaleBaseDays != nil {
		return int(*ctx.StaleBaseDays)
	}
	return defaultStaleBaseDays
}

func projectStaleBaseDays(project contract.ProjectContext) int {
	if project.Integration != nil && project.Integration.StaleBaseDays != nil {
		return int(*project.Integration.StaleBaseDays)
	}
	return defaultStaleBaseDays
}

func branchUpdateMethod(ctx forgeContext) string {
	if strings.EqualFold(strings.TrimSpace(ctx.BranchUpdateMethod), "merge") {
		return "merge"
	}
	return defaultBranchUpdateMethod
}

// staleBaseAge reports how much older the merge base between baseRef and headRef is than baseRef.
// Returns ok=false when either ref or their merge base is unavailable in dir.
func staleBaseAge(dir, baseRef, headRef string) (baseHead, mergeBase string, age time.Duration, ok bool, err error) {
	bOut, bErr := boundedOutput(hardenedGit("-C", dir, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}"), probeWait)
	if bErr != nil {
		return "", "", 0, false, nil
	}
	baseHead = strings.TrimSpace(string(bOut))
	hOut, hErr := boundedOutput(hardenedGit("-C", dir, "rev-parse", "--verify", "--quiet", headRef+"^{commit}"), probeWait)
	if hErr != nil {
		return "", "", 0, false, nil
	}
	head := strings.TrimSpace(string(hOut))
	mbOut, mbErr := boundedOutput(hardenedGit("-C", dir, "merge-base", baseHead, head), probeWait)
	if mbErr != nil {
		return baseHead, "", 0, false, nil
	}
	mergeBase = strings.TrimSpace(string(mbOut))
	if mergeBase == baseHead {
		return baseHead, mergeBase, 0, true, nil
	}
	baseTS, err := gitCommitTimestamp(dir, baseHead)
	if err != nil {
		return baseHead, mergeBase, 0, false, err
	}
	mbTS, err := gitCommitTimestamp(dir, mergeBase)
	if err != nil {
		return baseHead, mergeBase, 0, false, err
	}
	if baseTS <= mbTS {
		return baseHead, mergeBase, 0, true, nil
	}
	return baseHead, mergeBase, time.Duration(baseTS-mbTS) * time.Second, true, nil
}

func gitCommitTimestamp(dir, sha string) (int64, error) {
	out, err := boundedOutput(hardenedGit("-C", dir, "show", "-s", "--format=%ct", sha), probeWait)
	if err != nil {
		return 0, fmt.Errorf("read commit timestamp for %s: %w", sha, err)
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse commit timestamp for %s: %w", sha, err)
	}
	return ts, nil
}

func fetchStaleBaseRef(ctx forgeContext, baseBranch string) {
	refspec := "refs/heads/" + baseBranch + ":refs/remotes/origin/" + baseBranch
	remote := strings.TrimSpace(ctx.Remote)
	if remote == "" {
		if ref, ok := ctx.resolvedRef(); ok && ref.Host != "" && ref.Slug != "" {
			remote = "https://" + ref.Host + "/" + ref.Slug + ".git"
		} else {
			remote = "origin"
		}
	}
	if ctx.Connection != "" {
		repo := &contract.ProjectRepo{Connection: &ctx.Connection}
		if env, err := gitEnv(contract.ProjectContext{}, repo, ctx.ConnectionsDir); err == nil {
			c := cleanCmd("git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-C", ctx.Workdir, "fetch", "--quiet", "--no-tags", remote, refspec)
			c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
			c.Env = append(c.Env, env...)
			_, _ = boundedOutput(c, probeWait)
			return
		}
	}
	provider := strings.ToLower(strings.TrimSpace(ctx.Provider))
	if provider == "" {
		provider = "github"
	}
	if ctx.Store != "" && provider == "github" && strings.HasPrefix(remote, "https://") {
		c := forgeCommand(ctx, "git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential", "fetch", "--quiet", "--no-tags", remote, refspec)
		_, _ = boundedOutput(c, probeWait)
		return
	}
	c := cleanCmd("git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-C", ctx.Workdir, "fetch", "--quiet", "--no-tags", remote, refspec)
	c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	_, _ = boundedOutput(c, probeWait)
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
	out, err := boundedOutput(hardenedGit("-C", dir, "diff", "--name-only", "--diff-filter=U"), probeWait)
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

// ensureFreshBaseBeforePublish checks whether the branch's merge base with origin/<base> is older
// than the configured staleBaseDays threshold (default 7; 0 disables). When stale, it updates the
// branch from origin/<base> using the repository policy (rebase or merge). Conflicts abort cleanly
// and return an error naming the conflicting files without automatic conflict resolution.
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
	if privateGitPathExists(filepath.Dir(ctx.Workdir)) {
		if _, err := privateWorktreeGit(ctx.Workdir); err != nil {
			return args, staleBaseUpdate{}, err
		}
	}
	symOut, symErr := boundedOutput(hardenedGit("-C", ctx.Workdir, "symbolic-ref", "--short", "HEAD"), probeWait)
	if symErr != nil || strings.TrimSpace(string(symOut)) != ctx.Branch {
		return args, staleBaseUpdate{}, nil
	}
	headOut, err := boundedOutput(hardenedGit("-C", ctx.Workdir, "rev-parse", "--verify", "HEAD^{commit}"), probeWait)
	if err != nil {
		return args, staleBaseUpdate{}, nil
	}
	curHead := strings.TrimSpace(string(headOut))
	if args.ExpectedHeadSha != nil && strings.TrimSpace(*args.ExpectedHeadSha) != "" && curHead != strings.TrimSpace(*args.ExpectedHeadSha) {
		return args, staleBaseUpdate{}, errors.New("local branch head does not match expectedHeadSha")
	}

	fetchStaleBaseRef(ctx, baseBranch)
	baseRef := "refs/remotes/origin/" + baseBranch
	baseHead, _, age, ok, err := staleBaseAge(ctx.Workdir, baseRef, "HEAD")
	if err != nil || !ok {
		return args, staleBaseUpdate{}, err
	}
	threshold := time.Duration(days) * 24 * time.Hour
	if age <= threshold {
		return args, staleBaseUpdate{}, nil
	}
	ageDays := int(age / (24 * time.Hour))

	dirty, err := boundedOutput(hardenedGit("-C", ctx.Workdir, "status", "--porcelain", "--untracked-files=no"), probeWait)
	if err != nil {
		return args, staleBaseUpdate{}, fmt.Errorf("check worktree status before stale base update: %w", err)
	}
	if strings.TrimSpace(string(dirty)) != "" {
		return args, staleBaseUpdate{}, fmt.Errorf("stale base update from %s (%d days behind, threshold %d days) stopped: worktree has uncommitted changes; commit or discard them and retry", baseBranch, ageDays, days)
	}

	method := branchUpdateMethod(ctx)
	var updateCmd = hardenedGit("-C", ctx.Workdir, "rebase", baseHead)
	if method == "merge" {
		updateCmd = hardenedGit("-C", ctx.Workdir, "merge", "--no-edit", baseHead)
	}
	updateCmd.Env = append(updateCmd.Env, staleBaseGitIdentityEnv(ctx)...)
	if _, err := boundedOutput(updateCmd, probeWait); err != nil {
		conflicts := conflictingFiles(ctx.Workdir)
		if method == "merge" {
			_, _ = boundedOutput(hardenedGit("-C", ctx.Workdir, "merge", "--abort"), probeWait)
		} else {
			_, _ = boundedOutput(hardenedGit("-C", ctx.Workdir, "rebase", "--abort"), probeWait)
		}
		if len(conflicts) > 0 {
			return args, staleBaseUpdate{}, fmt.Errorf("stale base update (%s from %s, %d days behind, threshold %d days) stopped due to conflicts in: %s; resolve conflicts manually", method, baseBranch, ageDays, days, strings.Join(conflicts, ", "))
		}
		return args, staleBaseUpdate{}, fmt.Errorf("stale base update (%s from %s, %d days behind, threshold %d days) failed: %v", method, baseBranch, ageDays, days, err)
	}

	newHeadOut, err := boundedOutput(hardenedGit("-C", ctx.Workdir, "rev-parse", "--verify", "HEAD^{commit}"), probeWait)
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

func checkReviewHeadStaleBase(top string, project contract.ProjectContext, boundRepo *contract.ProjectRepo, head string) error {
	days := projectStaleBaseDays(project)
	if days <= 0 {
		return nil
	}
	def := "main"
	if boundRepo != nil && boundRepo.DefaultBranch != nil && *boundRepo.DefaultBranch != "" {
		def = *boundRepo.DefaultBranch
	} else if repos := project.Repos; len(repos) > 0 && repos[0].DefaultBranch != nil && *repos[0].DefaultBranch != "" {
		def = *repos[0].DefaultBranch
	}
	_, _, age, found, err := staleBaseAge(top, "refs/remotes/origin/"+def, head)
	if err != nil || !found {
		return nil
	}
	if age > time.Duration(days)*24*time.Hour {
		return fmt.Errorf("stale-base: review head %s merge base is %d days older than origin/%s (threshold %d days); update the branch from %s and republish before review", head, int(age/(24*time.Hour)), def, days, def)
	}
	return nil
}
