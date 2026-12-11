package main

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const privateGitName = "worktree.git"

func privateGitPathExists(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, privateGitName))
	return !os.IsNotExist(err)
}

func privateGitSourcePath(work string) string {
	return filepath.Join(filepath.Dir(work), privateGitName+"-source")
}

func verifyPrivateGitSource(work, top string) error {
	marker := privateGitSourcePath(work)
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || owner(info) != os.Geteuid() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("private Git source checkout is unverified")
	}
	source, err := readRegular(marker)
	if err != nil || source != top {
		return errors.New("private Git source checkout is unverified")
	}
	return nil
}

// Check the fixed workspace-owned directory before trusting any path from Git.
// Verify both sides of the single linked registration before granting writes.
func privateWorktreeGit(work string) (string, error) {
	unverified := errors.New("private Git worktree registration is unverified")
	dir, err := canon(filepath.Dir(work))
	if err != nil || !realDirectory(work) {
		return "", unverified
	}
	work = filepath.Join(dir, filepath.Base(work))
	repo := filepath.Join(dir, privateGitName)
	info, err := os.Lstat(repo)
	if err != nil || !info.IsDir() || owner(info) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
		return "", unverified
	}
	adminRoot := filepath.Join(repo, "worktrees")
	if !realDirectory(adminRoot) {
		return "", unverified
	}
	entries, err := os.ReadDir(adminRoot)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return "", unverified
	}
	admin := filepath.Join(adminRoot, entries[0].Name())
	back, err := readRegular(filepath.Join(admin, "gitdir"))
	if err != nil || back != filepath.Join(work, ".git") {
		return "", unverified
	}
	link, err := readRegular(filepath.Join(work, ".git"))
	if err != nil || link != "gitdir: "+admin {
		return "", unverified
	}
	roots, err := nativeGitRoots(repo, work)
	if err != nil || len(roots) != 2 || roots[0] != repo || roots[1] != admin {
		return "", unverified
	}
	return repo, nil
}

func fetchLocalGit(dst, source string, refs ...string) error {
	args := []string{"--no-replace-objects", "-c", "protocol.file.allow=always", "-C", dst,
		"fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--", source}
	return hardenedGit(append(args, refs...)...).Run()
}

func makePrivateWorktree(top, work, base, branchRef string, existing bool) error {
	dir, err := canon(filepath.Dir(work))
	if err != nil {
		return err
	}
	work = filepath.Join(dir, filepath.Base(work))
	if existing {
		// Transfer only a clean, published shared worktree. Scan ignored
		// files too so migration never drops local material.
		if !ownsTeardownWorktree(top, work) {
			return errors.New("existing shared Antigravity worktree ownership is unverified")
		}
		ref, refErr := worktreeHeadRef(work)
		status, statusErr := hardenedGit("-C", work, "status", "--porcelain", "-z", "--untracked-files=all", "--ignored").Output()
		ahead, aheadErr := teardownGit(work, "rev-list", "-n", "1", "HEAD", "--not", "--remotes")
		if refErr != nil || ref != branchRef ||
			statusErr != nil || len(status) != 0 || aheadErr != nil || ahead != "" {
			return errors.New("existing shared Antigravity worktree retained: clean, published source could not be verified")
		}
		base, err = teardownGit(work, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return errors.New("existing shared Antigravity worktree head could not be verified")
		}
	}
	head, err := teardownGit(top, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
	if err != nil {
		return errors.New("private Git worktree base could not be resolved")
	}
	format, err := teardownGit(top, "rev-parse", "--show-object-format")
	if err != nil {
		return errors.New("private Git worktree object format could not be resolved")
	}
	repo := filepath.Join(dir, privateGitName)
	if err := os.Mkdir(repo, 0700); err != nil {
		return errors.New("private Git repository creation refused")
	}
	attemptedAdd := false
	markerCreated := false
	// If Git left a worktree during an interrupted add, preserve its backing repo.
	defer func() {
		if _, err := os.Lstat(work); !attemptedAdd || os.IsNotExist(err) {
			_ = removeTree(repo)
			if markerCreated {
				_ = os.Remove(privateGitSourcePath(work))
			}
		}
	}()
	if hardenedGit("init", "--bare", "--template=", "--object-format="+format, repo).Run() != nil ||
		fetchLocalGit(repo, top, head, "+refs/remotes/origin/*:refs/remotes/origin/*", "+refs/tags/*:refs/tags/*") != nil ||
		hardenedGit("-C", repo, "update-ref", "--no-deref", "HEAD", head).Run() != nil {
		return errors.New("private Git worktree could not import its base")
	}
	if origin, err := teardownGit(top, "remote", "get-url", "origin"); err == nil {
		remote, parseErr := url.Parse(origin)
		if parseErr == nil && remote.User != nil && (remote.Scheme == "http" || remote.Scheme == "https") {
			// Embedded HTTP credentials belong to the source checkout.
			remote.User = nil
			origin = remote.String()
		}
		if hardenedGit("-C", repo, "remote", "add", "--", "origin", origin).Run() != nil {
			return errors.New("private Git worktree could not configure origin")
		}
	}
	marker, err := os.OpenFile(privateGitSourcePath(work), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("private Git source checkout could not be recorded")
	}
	markerCreated = true
	_, err = marker.WriteString(top + "\n")
	if err := errors.Join(err, marker.Close()); err != nil {
		return errors.New("private Git source checkout could not be recorded")
	}
	if existing && hardenedGit("-C", top, "worktree", "remove", "--", work).Run() != nil {
		return errors.New("existing shared Antigravity worktree could not be released")
	}
	args := []string{"-C", repo, "worktree", "add", "--detach", work, head}
	if branchRef != "" {
		args = []string{"-C", repo, "worktree", "add", "--no-track", "-b", strings.TrimPrefix(branchRef, "refs/heads/"), work, head}
	}
	attemptedAdd = true
	if hardenedGit(args...).Run() != nil {
		return errors.New("private Git worktree could not be checked out")
	}
	_, err = privateWorktreeGit(work)
	return err
}

// Copy the exact commit locally and update only a ref that still matches the
// readback. A divergent owner ref protects both versions from replacement.
func retainPrivateGitRef(dst, source, ref string) error {
	head, err := teardownGit(source, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return err
	}
	old, err := teardownGit(dst, "rev-parse", "--verify", "--quiet", ref)
	if old == head && err == nil {
		return nil
	}
	if old == "" {
		old = strings.Repeat("0", len(head))
	}
	if err := fetchLocalGit(dst, source, head); err != nil {
		return err
	}
	if strings.Trim(old, "0") != "" && hardenedGit("-C", dst, "merge-base", "--is-ancestor", old, head).Run() != nil {
		return errors.New("private Git recovery ref diverged")
	}
	if strings.HasPrefix(ref, "refs/heads/") {
		if err := worktreeRegistrationBlock(dst, "", ref, ""); err != nil {
			return err
		}
	}
	if _, err = teardownGit(dst, "update-ref", "--no-deref", ref, head, old); err != nil {
		return err
	}
	actual, err := teardownGit(dst, "rev-parse", "--verify", ref)
	if err != nil || actual != head {
		return errors.New("private Git recovery ref could not be verified")
	}
	return nil
}
