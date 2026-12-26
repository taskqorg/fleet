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

var rebuildable = []string{"node_modules", "dist", ".next", ".turbo", ".vite", "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".DS_Store"}

func (e *executor) sweepForeignWorktrees(ctx context.Context, sessionRoots []string, repos []knownRepository) cleanupLedger {
	c := cleanupLedger{worktreesKept: map[string]int{}}
	var owned []string // Fleet's own folders are teardown's
	for _, root := range slices.Concat(e.forbidden(), sessionRoots) {
		if p, err := canon(root); err == nil {
			owned = append(owned, p)
		}
	}
	for _, repo := range repos {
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
			if !ok || ctx.Err() != nil || !realDirectory(path) || slices.ContainsFunc(owned, func(o string) bool { return under(path, o) }) {
				continue
			}
			head, _ := teardownGit(path, "rev-parse", "HEAD")
			branch, _ := teardownGit(path, "symbolic-ref", "-q", "HEAD") // empty when detached
			reason := keepReason(ctx, main, path, head, branch)
			var size int64 // what the removal frees; measured before the second judgment, not between it and the removal
			if reason == "" {
				size = treeSize(path)
				reason = keepReason(ctx, main, path, head, branch) // again, right before the removal
			}
			if now, err := teardownGit(path, "rev-parse", "HEAD"); reason == "" && (err != nil || now != head) {
				reason = "unknown" // HEAD moved since it was judged
			}
			if reason == "" && hardenedGit("-C", main, "worktree", "remove", "--", path).Run() != nil {
				reason = "remove-failed"
			}
			if reason != "" {
				c.worktreesKept[reason]++
				continue
			}
			c.worktreesRemoved++
			c.bytes += size
			// update-ref deletes only a tip that is still head. A branch checked out elsewhere stays.
			defaultRef, _ := teardownGit(main, "symbolic-ref", "refs/remotes/origin/HEAD")
			used, err := teardownGit(main, "for-each-ref", "--format=%(worktreepath)", branch)
			if name, local := strings.CutPrefix(branch, "refs/heads/"); local && err == nil && used == "" && "refs/remotes/origin/"+name != defaultRef {
				_ = hardenedGit("-C", main, "update-ref", "-d", branch, head).Run()
			}
		}
	}
	return c
}

// keepReason is the one decision: "" removes, anything else names why the worktree stays.
func keepReason(ctx context.Context, main, path, head, branch string) string {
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
		// Only a plain file with the same bytes as a plain file in the main checkout passes; nothing else is read.
		a, b := filepath.Join(path, entry), filepath.Join(main, entry)
		own, ownErr := os.Lstat(a)
		kept, keptErr := os.Lstat(b)
		if ownErr != nil || keptErr != nil || !own.Mode().IsRegular() || !kept.Mode().IsRegular() {
			return "ignored-files"
		}
		left, leftErr := os.ReadFile(a)
		right, rightErr := os.ReadFile(b)
		if leftErr != nil || rightErr != nil || !bytes.Equal(left, right) {
			return "ignored-files"
		}
	}
	const def = "refs/remotes/origin/HEAD"
	if hardenedGit("-C", path, "merge-base", "--is-ancestor", head, def).Run() == nil {
		return ""
	}
	// Squash-merged: merging the branch would change nothing. A detached head has to be an ancestor.
	tree, _ := teardownGit(path, "rev-parse", def+"^{tree}") // unread, it equals no merge result
	if merged, err := teardownGit(path, "merge-tree", "--write-tree", def, head); branch != "" && err == nil && merged == tree {
		return ""
	}
	return "unmerged"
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
