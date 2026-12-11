package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"
)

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
