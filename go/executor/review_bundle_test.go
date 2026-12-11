package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Requirement: a recovery reviewer checks out the exact unpublished bundle commit in private Git.
// Risk: a mismatched bundle silently reviews main, or import exposes unpublished objects in the shared repository.
func TestRecoveryReviewBundleCheckout(t *testing.T) {
	root, err := canon(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, writer := filepath.Join(root, "main"), filepath.Join(root, "writer")
	git := func(args ...string) string {
		t.Helper()
		out, err := hardenedGit(append([]string{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatal(args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main", main)
	git("-C", main, "commit", "--allow-empty", "-m", "base")
	base := git("-C", main, "rev-parse", "HEAD")
	git("-c", "protocol.file.allow=always", "clone", "--no-local", main, writer)
	if err := os.WriteFile(filepath.Join(writer, "candidate.txt"), []byte("unpublished review candidate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", writer, "add", "candidate.txt")
	git("-C", writer, "commit", "-m", "unpublished change")
	head := git("-C", writer, "rev-parse", "HEAD")
	bundle := filepath.Join(root, "candidate.bundle")
	git("-C", writer, "bundle", "create", bundle, "HEAD", "^"+base)
	work := filepath.Join(root, "worktree")
	if err := makePrivateWorktree(main, work, base, "", false); err != nil {
		t.Fatal(err)
	}
	if err := checkoutReviewBundle(work, bundle, base); err == nil || git("-C", work, "rev-parse", "HEAD") != base {
		t.Fatal("mismatched bundle advanced the review checkout")
	}
	if err := checkoutReviewBundle(work, bundle, head); err != nil {
		t.Fatal(err)
	}
	if seen, err := os.ReadFile(filepath.Join(work, "candidate.txt")); err != nil || string(seen) != "unpublished review candidate\n" {
		t.Fatalf("candidate contents %q: %v", seen, err)
	}
	if hardenedGit("-C", main, "cat-file", "-e", head).Run() == nil ||
		git("-C", main, "rev-parse", "HEAD") != base || git("-C", writer, "rev-parse", "HEAD") != head {
		t.Fatal("review modified the source checkout or shared Git")
	}
}
