package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"fleet/contract"
	"fleet/projectpublisher"
)

func (e *executor) prepareRecoveryReview(dir, execution string, sp contract.StartPayload, project contract.ProjectContext) (string, error) {
	if str0(sp.ProjectId) != "fleet" || sp.ReadOnly == nil || !*sp.ReadOnly ||
		sp.Branch == nil || *sp.Branch || project.Worktree == nil || !validForgeHex40(str0(project.Worktree.BaseRef)) {
		return "", errors.New("recovery bundle requires a detached, read-only Fleet review at an exact head")
	}
	head := *project.Worktree.BaseRef
	work := filepath.Join(dir, "review-source")
	if info, err := os.Lstat(work); err == nil {
		if !info.IsDir() || !realDirectory(filepath.Join(work, ".git")) {
			return "", errors.New("recovery review has no isolated Git checkout")
		}
		return work, verifyRecoveryReviewHead(work, head)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	// The session owns the staging directory. A partial Git operation never
	// touches the shared checkout or becomes a launchable checkout on retry.
	staging, err := os.MkdirTemp(dir, ".review-source-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	const name = "candidate.bundle"
	bundle := sp.ReviewBundle
	pins := map[string]artifactInputPin{name: {max: bundle.Size, sha256: bundle.Sha256}}
	if err := e.stageArtifactInputs([]contract.InputArtifact{{ArtifactId: bundle.ArtifactId, Path: name}}, staging, execution, pins); err != nil {
		return "", err
	}
	candidate := filepath.Join(staging, "checkout")
	if err := checkoutRecoveryReview(candidate, filepath.Join(staging, name), head, "https://"+projectpublisher.Host+"/"+projectpublisher.Repo+".git"); err != nil {
		return "", err
	}
	if err := os.Rename(candidate, work); err != nil {
		return "", err
	}
	return work, nil
}

func checkoutRecoveryReview(work, bundle, head, remote string) error {
	if !validForgeHex40(head) {
		return errors.New("recovery review requires an exact commit")
	}
	listed, err := hardenedGit("bundle", "list-heads", bundle, "HEAD").Output()
	if err != nil || strings.TrimSpace(string(listed)) != head+" HEAD" {
		return errors.New("recovery bundle HEAD differs from requested commit")
	}
	if hardenedGit("init", "--quiet", "--template=", work).Run() != nil {
		return errors.New("could not initialize isolated recovery checkout")
	}
	fetchMain := func() error {
		return hardenedGit("-C", work, "fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance",
			"--", remote, "refs/heads/main:refs/remotes/origin/main").Run()
	}
	if fetchMain() != nil {
		fetchRetryPause()
		if fetchMain() != nil {
			return errors.New(remoteReadinessFailure + "could not fetch Fleet main for recovery review")
		}
	}
	if hardenedGit("-c", "fetch.fsckObjects=true", "-c", "protocol.file.allow=always", "-C", work,
		"fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--", bundle, "HEAD").Run() != nil {
		return errors.New("could not verify and import recovery bundle")
	}
	if hardenedGit("-C", work, "merge-base", "origin/main", head).Run() != nil ||
		hardenedGit("-C", work, "checkout", "--detach", head).Run() != nil {
		return errors.New("could not check out the exact recovery head against Fleet main")
	}
	return verifyRecoveryReviewHead(work, head)
}

func verifyRecoveryReviewHead(work, head string) error {
	actual, err := teardownGit(work, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || actual != head {
		return errors.New("recovery checkout differs from the requested commit")
	}
	ref, err := worktreeHeadRef(work)
	if err != nil || ref != "" {
		return errors.New("recovery checkout must be detached")
	}
	return nil
}
