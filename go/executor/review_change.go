package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"fleet/contract"
)

// stageReviewChange: a Claude reviewer has no shell, so it cannot run git. Before it starts, the host checks that the
// checkout is at the head under review and writes the whole change (origin/<base>...head) into the session's input
// folder. Returns the lines for the launch context. The reviewer gets no new right.
func stageReviewChange(work, inputDir, base, head string) (string, error) {
	if actual, err := teardownGit(work, "rev-parse", "--verify", "HEAD^{commit}"); err != nil || actual != head {
		return "", errors.New("review-change-unavailable: the checkout is not at the review head " + head)
	}
	path := filepath.Join(inputDir, "review-change", head+".diff")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	c := hardenedGit("-C", work, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "refs/remotes/origin/"+base+"..."+head, "--")
	c.Stdout = f
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("review-change-unavailable: git diff origin/%s...%s failed: %w", base, head, err)
	}
	return "\n\n# Change under review\nFleet checked that this checkout is at commit " + head + ". Use it as head_sha. The full change, origin/" + base +
		"..." + head + ", is in this file (JSON string): " + enc(path) + "\nRead a long file in parts.", nil
}

// exactHeadReview: a read-only start whose detached checkout begins at an exact pushed head.
func exactHeadReview(sp contract.StartPayload, project contract.ProjectContext) bool {
	return sp.ReadOnly != nil && *sp.ReadOnly && sp.Branch != nil && !*sp.Branch &&
		project.Worktree != nil && validForgeHex40(str0(project.Worktree.BaseRef))
}
