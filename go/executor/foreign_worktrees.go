package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Worktrees made outside Fleet in a repository Fleet knows go once their commit is merged
// (docs/designs/fleet-host-cleanup.md#worktrees-made-outside-fleet). Anything unreadable keeps.

// rebuildable: ignored entries that a build or an install makes again.
var rebuildable = []string{"node_modules", "dist", ".next", ".turbo", ".vite", "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".DS_Store"}

func (e *executor) sweepForeignWorktrees(ctx context.Context, sessionRoots []string) cleanupLedger {
	c := cleanupLedger{worktreesKept: map[string]int{}}
	var owned []string // Fleet's own folders are teardown's
	for _, root := range slices.Concat(e.forbidden(), sessionRoots) {
		if p, err := canon(root); err == nil {
			owned = append(owned, p)
		}
	}
	for _, repo := range e.knownRepositories() {
		out, err := hardenedGit("-C", repo.top, "worktree", "list", "--porcelain", "-z").Output()
		if err != nil {
			continue
		}
		main := "" // the first record is the main checkout, never a candidate
		for field := range strings.SplitSeq(string(out), "\x00") {
			path, ok := strings.CutPrefix(field, "worktree ")
			if ok && main == "" {
				main = path
				continue
			}
			// A missing directory is git's to prune.
			if !ok || ctx.Err() != nil || !realDirectory(path) || slices.ContainsFunc(owned, func(o string) bool { return under(path, o) }) {
				continue
			}
			reason := keepReason(ctx, main, path)
			if reason == "" {
				reason = keepReason(ctx, main, path) // again, right before the removal
			}
			head, _ := teardownGit(path, "rev-parse", "HEAD")
			branch, _ := teardownGit(path, "symbolic-ref", "-q", "HEAD") // empty when detached
			if reason == "" && hardenedGit("-C", main, "worktree", "remove", "--", path).Run() != nil {
				reason = "remove-failed"
			}
			if reason != "" {
				c.worktreesKept[reason]++
				continue
			}
			c.worktreesRemoved++
			// The local branch goes only while its tip is the removed commit; git refuses one checked out elsewhere.
			name, local := strings.CutPrefix(branch, "refs/heads/")
			defaultRef, _ := teardownGit(main, "symbolic-ref", "refs/remotes/origin/HEAD")
			if tip, err := teardownGit(main, "rev-parse", "--verify", branch); local && err == nil && tip == head && "refs/remotes/origin/"+name != defaultRef {
				_ = hardenedGit("-C", main, "branch", "-D", "--", name).Run()
			}
		}
	}
	return c
}

// keepReason is the one decision: "" removes, anything else names why the worktree stays.
func keepReason(ctx context.Context, main, path string) string {
	if strings.Contains(path, "/.claude/worktrees/") {
		return "claude-session"
	}
	admin, err := teardownGit(path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "unknown"
	}
	if _, err := os.Lstat(filepath.Join(admin, "locked")); !os.IsNotExist(err) {
		return "locked"
	}
	// Times are read before any git command that could refresh the index.
	for _, name := range []string{"HEAD", "index", "logs/HEAD", "gitdir"} {
		if st, err := os.Lstat(filepath.Join(admin, name)); err != nil {
			return "unknown"
		} else if time.Since(st.ModTime()) < 48*time.Hour {
			return "recent"
		}
	}
	if inUse, err := programInside(ctx, path); err != nil {
		return "unknown"
	} else if inUse {
		return "in-use"
	}
	status, err := hardenedGit("-C", path, "--no-optional-locks", "status", "--porcelain", "-z", "--untracked-files=all").Output()
	// "H" is a plain tracked file; assume-unchanged and skip-worktree ones can hide edits from status.
	tracked, listErr := hardenedGit("-C", path, "ls-files", "-v", "-z").Output()
	ignored, ignoredErr := hardenedGit("-C", path, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory").Output()
	if err != nil || listErr != nil || ignoredErr != nil {
		return "unknown"
	}
	if len(status) != 0 || slices.ContainsFunc(strings.Split(string(tracked), "\x00"), func(l string) bool { return l != "" && l[0] != 'H' }) {
		return "changed"
	}
	for entry := range strings.SplitSeq(string(ignored), "\x00") {
		if entry == "" || slices.Contains(rebuildable, filepath.Base(entry)) {
			continue
		}
		// A folder or a link fails readRegular, so only a plain file identical in the main checkout passes.
		own, ownErr := readRegular(filepath.Join(path, entry))
		kept, keptErr := readRegular(filepath.Join(main, entry))
		if ownErr != nil || keptErr != nil || own != kept {
			return "ignored-files"
		}
	}
	const def = "refs/remotes/origin/HEAD"
	if hardenedGit("-C", path, "merge-base", "--is-ancestor", "HEAD", def).Run() == nil {
		return ""
	}
	// Squash-merged: the whole change since the merge base, as one commit, has its patch in the default branch.
	base, _ := teardownGit(path, "merge-base", "HEAD", def) // none fails the next command
	squash, err := teardownGit(path, "-c", "user.name=Fleet", "-c", "user.email=fleet@localhost", "commit-tree", "HEAD^{tree}", "-p", base, "-m", "squash probe")
	if err != nil {
		return "unknown"
	}
	if cherry, err := teardownGit(path, "cherry", def, squash); err != nil {
		return "unknown"
	} else if !strings.HasPrefix(cherry, "-") {
		return "unmerged"
	}
	return ""
}

// programInside: some process of this user has its working directory in the worktree.
func programInside(ctx context.Context, work string) (bool, error) {
	inside := func(cwd string) bool { return under(cwd, work) }
	if runtime.GOOS == "linux" {
		links, err := filepath.Glob("/proc/[0-9]*/cwd")
		return slices.ContainsFunc(links, func(link string) bool {
			cwd, err := os.Readlink(link)
			return err == nil && inside(cwd)
		}), err
	}
	out, err := boundedOutputContext(ctx, cleanCmd("/usr/sbin/lsof", "-w", "-d", "cwd", "-Fn").Cmd, probeWait)
	return slices.ContainsFunc(bytes.Split(out, []byte("\n")), func(line []byte) bool {
		cwd, ok := bytes.CutPrefix(line, []byte("n"))
		return ok && inside(string(cwd))
	}), err
}
