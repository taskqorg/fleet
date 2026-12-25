package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"
	"fleet/obs"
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
	repo, admin, err := privateWorktreeRegistration(work)
	if err != nil {
		return "", err
	}
	if err := verifyPrivateGitConfig(repo); err != nil {
		return "", err
	}
	roots, err := nativeGitRoots(repo, work)
	if err != nil || len(roots) != 2 || roots[0] != repo || roots[1] != admin {
		return "", errors.New("private Git worktree registration is unverified")
	}
	return repo, nil
}

func privateWorktreeRegistration(work string) (string, string, error) {
	unverified := errors.New("private Git worktree registration is unverified")
	dir, err := canon(filepath.Dir(work))
	if err != nil || !realDirectory(work) {
		return "", "", unverified
	}
	work = filepath.Join(dir, filepath.Base(work))
	repo := filepath.Join(dir, privateGitName)
	info, err := os.Lstat(repo)
	if err != nil || !info.IsDir() || owner(info) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
		return "", "", unverified
	}
	adminRoot := filepath.Join(repo, "worktrees")
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", "", unverified
	}
	defer root.Close()
	entries, err := readPrivateGitDir(root, filepath.Join(privateGitName, "worktrees"))
	if err != nil || len(entries) != 1 {
		return "", "", unverified
	}
	admin := filepath.Join(adminRoot, entries[0])
	adminRel := filepath.Join(privateGitName, "worktrees", entries[0])
	back, err := readPrivateGitRegular(root, filepath.Join(adminRel, "gitdir"))
	if err != nil || strings.TrimSuffix(string(back), "\n") != filepath.Join(work, ".git") {
		return "", "", unverified
	}
	link, err := readPrivateGitRegular(root, filepath.Join(filepath.Base(work), ".git"))
	if err != nil || strings.TrimSuffix(string(link), "\n") != "gitdir: "+admin {
		return "", "", unverified
	}
	commonLink, err := readPrivateGitRegular(root, filepath.Join(adminRel, "commondir"))
	if err != nil || strings.TrimSuffix(string(commonLink), "\n") != "../.." {
		return "", "", unverified
	}
	return repo, admin, nil
}

// The sandbox can edit the private Git directory. Before host Git reads it,
// parse the config as data without includes and accept only inert settings.
func verifyPrivateGitConfig(repo string) error {
	unverified := errors.New("private Git config is unverified")
	config := filepath.Join(repo, "config")
	info, err := os.Lstat(config)
	if err != nil || !info.Mode().IsRegular() {
		return unverified
	}
	raw, err := hardenedGit("config", "--no-includes", "--file", config, "--null", "--list").Output()
	if err != nil {
		return unverified
	}
	for record := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\x00"), "\x00") {
		key, value, ok := strings.Cut(record, "\n")
		if !ok {
			return unverified
		}
		switch key {
		case "core.repositoryformatversion", "core.filemode", "core.bare", "core.logallrefupdates", "core.precomposeunicode", "core.ignorecase",
			"extensions.objectformat", "remote.origin.url", "remote.origin.fetch", "remote.origin.pushurl",
			"user.name", "user.email":
			continue
		}
		section, _, _ := strings.Cut(key, ".")
		if section != "branch" || (!strings.HasSuffix(key, ".remote") && !strings.HasSuffix(key, ".merge")) || value == "" {
			return unverified
		}
	}
	// Alternates and grafts can redirect object reads outside this repository
	// or make an ancestry check cover a different history.
	objects := filepath.Join(repo, "objects")
	if !realDirectory(objects) || !realDirectory(filepath.Join(objects, "info")) {
		return unverified
	}
	for _, name := range []string{".git", "objects/info/alternates", "objects/info/http-alternates", "info/grafts"} {
		if _, err := os.Lstat(filepath.Join(repo, name)); !os.IsNotExist(err) {
			return unverified
		}
	}
	return nil
}

func fetchLocalGit(dst, source string, refs ...string) error {
	args := []string{"--no-replace-objects", "-c", "protocol.file.allow=always", "-C", dst,
		"fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--", source}
	return hardenedGit(append(args, refs...)...).Run()
}

// Transfer only a clean, published shared worktree. Scan ignored files too
// so migration never drops local material.
func sharedWorktreeHead(top, work, branchRef string, project contract.ProjectContext, host string, explicit bool) (string, error) {
	if !ownsTeardownWorktree(top, work) {
		return "", errors.New("existing shared Antigravity worktree ownership is unverified")
	}
	ref, err := worktreeHeadRef(work)
	if err != nil || ref != branchRef {
		return "", fmt.Errorf("existing shared Antigravity worktree retained: HEAD points to %q, expected %q", ref, branchRef)
	}
	status, err := hardenedGit("-C", work, "status", "--porcelain", "-z", "--untracked-files=all", "--ignored").Output()
	if err != nil || len(status) != 0 {
		return "", errors.New("existing shared Antigravity worktree retained: clean source could not be verified")
	}
	head, err := teardownGit(work, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", errors.New("existing shared Antigravity worktree retained: HEAD could not be verified")
	}
	if branchRef == "" {
		ahead, err := teardownGit(work, "rev-list", "-n", "1", head, "--not", "--remotes")
		if err != nil || ahead != "" {
			return "", errors.New("existing shared Antigravity worktree retained: detached HEAD could not be verified against remote-tracking refs")
		}
		return head, nil
	}
	remoteRef := "origin:" + branchRef
	_, repo := hostEnvironmentForCheckout(project, host, top, explicit)
	if err := verifyPublishedWorktreeHead(project, repo, top, branchRef, head); err != nil {
		return "", fmt.Errorf("existing shared Antigravity worktree retained: cannot verify %s at %s against %s: %w", branchRef, head, remoteRef, err)
	}
	return head, nil
}

// Use the project remote and a fresh Git directory so a worker's checkout
// cannot supply transport configuration to a host-side fetch.
func verifyPublishedWorktreeHead(project contract.ProjectContext, repo *contract.ProjectRepo, top, branchRef, head string) error {
	if repo == nil || repo.Remote == nil {
		return errors.New("checkout has no bound repository")
	}
	want, ok := contract.ParseRepoRemote(*repo.Remote, str0(repo.Forge), str0(repo.Host))
	if !ok {
		return errors.New("bound repository remote is unverified")
	}
	origin, err := teardownGit(top, "remote", "get-url", "origin")
	got, ok := contract.ParseRepoRemote(origin, str0(repo.Forge), str0(repo.Host))
	if err != nil || !ok || got.Provider != want.Provider || !strings.EqualFold(got.Host, want.Host) || !strings.EqualFold(got.Slug, want.Slug) {
		return errors.New("checkout origin does not match the bound repository")
	}
	access, err := gitEnv(project, repo, connectionsDir())
	if err != nil {
		return err
	}
	format, err := teardownGit(top, "rev-parse", "--show-object-format")
	if err != nil {
		return errors.New("source Git object format could not be resolved")
	}
	stage, err := os.MkdirTemp("", "fleet-published-worktree-")
	if err != nil {
		return errors.New("publication verification repository could not be created")
	}
	defer removeTree(stage)
	if hardenedGit("-C", stage, "init", "--bare", "--template=", "--object-format="+format, ".").Run() != nil {
		return errors.New("publication verification repository could not be initialized")
	}
	remoteGit := func(args ...string) *obs.Cmd {
		c := cleanCmd("git", append([]string{"-C", stage, "-c", "protocol.allow=never",
			"-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
			"-c", "http.followRedirects=false"}, args...)...)
		gitApply(c.Cmd, access)
		return c
	}
	out, err := remoteGit("ls-remote", "--exit-code", "--refs", "--", *repo.Remote, branchRef).Output()
	if err != nil {
		return errors.New("could not read the published branch")
	}
	fields := strings.Fields(string(out))
	if len(fields) == 2 && fields[0] == head && fields[1] == branchRef {
		return nil
	}
	if remoteGit("fetch", "--no-tags", "--recurse-submodules=no", "--", *repo.Remote, branchRef+":"+branchRef).Run() != nil {
		return errors.New("could not fetch the published branch")
	}
	published, err := teardownGit(stage, "rev-parse", "--verify", branchRef+"^{commit}")
	if err != nil {
		return errors.New("published commit could not be read")
	}
	if hardenedGit("-C", stage, "merge-base", "--is-ancestor", head, published).Run() != nil {
		return fmt.Errorf("checkout commit could not be verified in the history of published commit %s", published)
	}
	return nil
}

func makePrivateWorktree(top, work, base, branchRef string, existing bool) error {
	dir, err := canon(filepath.Dir(work))
	if err != nil {
		return err
	}
	work = filepath.Join(dir, filepath.Base(work))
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
	for _, key := range []string{"user.name", "user.email"} {
		value, err := hardenedGit("-C", top, "config", "--get", key).Output()
		if err == nil && hardenedGit("-C", repo, "config", "--local", key, strings.TrimSuffix(string(value), "\n")).Run() != nil {
			return errors.New("private Git worktree could not configure commit identity")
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

func privateGitHasAdditionalWork(work, top, sessionRef, keptRef string, discard bool) bool {
	refs, err := teardownGit(work, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return true
	}
	for row := range strings.SplitSeq(refs, "\n") {
		ref, head, ok := strings.Cut(row, " ")
		if ref == "refs/stash" {
			return true
		}
		if ref == "" || ref == sessionRef || strings.HasPrefix(ref, "refs/remotes/") {
			continue
		}
		if ref == keptRef {
			// A clean retry can follow a failed export of a dirty snapshot.
			// Retain or verify that snapshot before deleting its repository.
			if !discard && retainPrivateGitRef(top, work, ref) != nil {
				return true
			}
			continue
		}
		actual, err := teardownGit(top, "show-ref", "--hash", "--verify", ref)
		if !ok || err != nil || actual != head {
			return true
		}
	}
	return false
}
