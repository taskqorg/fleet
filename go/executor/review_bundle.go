package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"
)

const reviewBundleMarker = "review-bundle-head"
const reviewBundleReady = "review-bundle-ready"

// The executor owns this marker from before worktree creation through teardown.
func reviewBundleWorkspace(dir string) (string, error) {
	path := filepath.Join(dir, reviewBundleMarker)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || owner(info) != os.Geteuid() {
		return "", errors.New("review bundle workspace ownership is unverified")
	}
	head, err := readRegular(path)
	if err != nil || !validForgeHex40(head) {
		return "", errors.New("review bundle workspace head is unverified")
	}
	return head, nil
}

func reserveReviewBundleWorkspace(dir, head string) error {
	existing, err := reviewBundleWorkspace(dir)
	if err != nil || existing != "" && existing != head {
		return errors.New("review bundle workspace binding changed")
	}
	if existing == head {
		return nil
	}
	if privateGitPathExists(dir) || exists(filepath.Join(dir, "worktree", ".git")) {
		return errors.New("review bundle cannot reuse a different workspace")
	}
	file, err := os.OpenFile(filepath.Join(dir, reviewBundleMarker), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(head + "\n")
	return errors.Join(err, file.Close())
}

func (e *executor) prepareReviewBundle(dir, work, execution, head string, bundle *contract.ReviewBundleCheckout) error {
	if realDirectory(filepath.Join(dir, reviewBundleReady)) {
		return verifyReviewBundleHead(work, head)
	}
	path, err := e.stageReviewBundle(dir, execution, bundle)
	if err != nil {
		return err
	}
	defer os.RemoveAll(filepath.Dir(path))
	if err := checkoutReviewBundle(work, path, head); err != nil {
		return err
	}
	return os.Mkdir(filepath.Join(dir, reviewBundleReady), 0700)
}

// A review cannot launch before ready is written. A verified private worktree
// without it is disposable preparation state, even if Git stopped mid-checkout.
func recoverReviewBundleWorkspace(dir string) error {
	head, err := reviewBundleWorkspace(dir)
	if err != nil || head == "" {
		return errors.New("review bundle workspace recovery is unverified")
	}
	ready := filepath.Join(dir, reviewBundleReady)
	if _, err := os.Lstat(ready); err == nil {
		if !realDirectory(ready) {
			return errors.New("review bundle completion marker is unverified")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	work := filepath.Join(dir, "worktree")
	repo := filepath.Join(dir, privateGitName)
	if _, err := os.Lstat(filepath.Join(work, ".git")); err == nil {
		privateRepo, err := privateWorktreeGit(work)
		if err != nil {
			return err
		}
		if hardenedGit("-C", privateRepo, "worktree", "remove", "--force", "--", work).Run() != nil {
			return errors.New("could not release interrupted review preparation")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// Worktree removal can finish one turn before repository removal. These
	// fixed paths belong to the reserved, never-launched review workspace.
	if info, err := os.Lstat(repo); err == nil {
		if !info.IsDir() || info.Mode().Perm()&0o022 != 0 || owner(info) != os.Geteuid() {
			return errors.New("interrupted review repository ownership is unverified")
		}
		if err := removeTree(repo); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(privateGitSourcePath(work)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (e *executor) stageReviewBundle(dir, execution string, bundle *contract.ReviewBundleCheckout) (string, error) {
	// Stage outside the checkout and agent input tree. Only the executor imports Git objects.
	staging, err := os.MkdirTemp(dir, ".review-bundle-")
	if err != nil {
		return "", err
	}
	const name = "candidate.bundle"
	pins := map[string]artifactInputPin{name: {max: bundle.Size, sha256: bundle.Sha256}}
	if err := e.stageArtifactInputs([]contract.InputArtifact{{ArtifactId: bundle.ArtifactId, Path: name}}, staging, execution, pins); err != nil {
		_ = os.RemoveAll(staging)
		return "", err
	}
	return filepath.Join(staging, name), nil
}

func checkoutReviewBundle(work, path, head string) error {
	if !validForgeHex40(head) {
		return errors.New("review bundle requires an exact commit")
	}
	repo, err := privateWorktreeGit(work)
	if err != nil {
		return err
	}
	listed, err := hardenedGit("-C", repo, "bundle", "list-heads", path, "HEAD").Output()
	if err != nil || strings.TrimSpace(string(listed)) != head+" HEAD" {
		return errors.New("review bundle HEAD differs from the requested commit")
	}
	if hardenedGit("--no-replace-objects", "-c", "fetch.fsckObjects=true", "-c", "protocol.file.allow=always", "-C", repo,
		"fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--", path, "HEAD").Run() != nil {
		return errors.New("review bundle could not be imported against the project base")
	}
	if hardenedGit("--no-replace-objects", "-C", work, "checkout", "--detach", head).Run() != nil {
		return errors.New("review bundle could not be checked out at the requested commit")
	}
	return verifyReviewBundleHead(work, head)
}

func verifyReviewBundleHead(work, head string) error {
	actual, err := teardownGit(work, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || actual != head {
		return errors.New("review checkout differs from the requested commit")
	}
	ref, err := worktreeHeadRef(work)
	if err != nil || ref != "" {
		return errors.New("review checkout must be detached")
	}
	return nil
}
