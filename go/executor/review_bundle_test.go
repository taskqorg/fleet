package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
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
	if err := os.WriteFile(filepath.Join(main, "tracked.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", main, "add", "tracked.txt")
	git("-C", main, "commit", "-m", "base")
	base := git("-C", main, "rev-parse", "HEAD")
	git("-C", main, "update-ref", "refs/remotes/origin/main", base)
	git("-c", "protocol.file.allow=always", "clone", "--no-local", main, writer)
	if err := os.WriteFile(filepath.Join(writer, "candidate.txt"), []byte("unpublished review candidate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git("-C", writer, "add", "candidate.txt")
	git("-C", writer, "commit", "-m", "unpublished change")
	head := git("-C", writer, "rev-parse", "HEAD")
	bundle := filepath.Join(root, "candidate.bundle")
	git("-C", writer, "bundle", "create", bundle, "HEAD", "^"+base)
	if err := reserveReviewBundleWorkspace(root, head); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "worktree")
	if err := makePrivateWorktree(main, work, base, "", false); err != nil {
		t.Fatal(err)
	}
	if err := checkoutReviewBundle(work, bundle, base); err == nil || git("-C", work, "rev-parse", "HEAD") != base {
		t.Fatal("mismatched bundle advanced the review checkout")
	}
	if err := os.WriteFile(filepath.Join(work, "tracked.txt"), []byte("interrupted checkout\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := recoverReviewBundleWorkspace(root); err != nil || exists(work) {
		t.Fatal("interrupted private review checkout was not released:", err)
	}
	if err := makePrivateWorktree(main, work, base, "", false); err != nil {
		t.Fatal(err)
	}
	privateRepo, err := privateWorktreeGit(work)
	if err != nil {
		t.Fatal(err)
	}
	git("-C", privateRepo, "worktree", "remove", "--force", "--", work)
	if err := recoverReviewBundleWorkspace(root); err != nil || exists(privateRepo) || exists(privateGitSourcePath(work)) {
		t.Fatal("interrupted release left a private repository or its source marker:", err)
	}
	if err := makePrivateWorktree(main, work, base, "", false); err != nil {
		t.Fatal(err)
	}
	bytes, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bytes)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/blob" {
			w.Write(bytes)
			return
		}
		w.Write([]byte(`{"url":"http://` + r.Host + `/blob"}`))
	}))
	defer server.Close()
	t.Setenv("FLEET_CF_ACCESS_FILE", filepath.Join(root, "none"))
	e := &executor{url: server.URL, token: "invented", host: "invented"}
	pin := &contract.ReviewBundleCheckout{ArtifactId: "invented", Sha256: hex.EncodeToString(sum[:]), Size: int64(len(bytes))}
	if err := reserveReviewBundleWorkspace(root, head); err != nil {
		t.Fatal("interrupted preparation could not reuse its reservation:", err)
	}
	if err := e.prepareReviewBundle(root, work, "invented", head, pin); err != nil {
		t.Fatal(err)
	}
	if err := recoverReviewBundleWorkspace(root); err != nil || !exists(work) {
		t.Fatal("completed review checkout was not retained:", err)
	}
	if seen, err := os.ReadFile(filepath.Join(work, "candidate.txt")); err != nil || string(seen) != "unpublished review candidate\n" {
		t.Fatalf("candidate contents %q: %v", seen, err)
	}
	if hardenedGit("-C", main, "cat-file", "-e", head).Run() == nil ||
		git("-C", main, "rev-parse", "HEAD") != base || git("-C", writer, "rev-parse", "HEAD") != head {
		t.Fatal("review modified the source checkout or shared Git")
	}
	result := teardownWith(root, "reviewer", main, contract.ProjectContext{},
		teardownOptions{detached: true, preserveSource: true, release: true, refSession: "reviewer"})
	if !result.Removed || result.KeptRef != nil || hardenedGit("-C", main, "cat-file", "-e", head).Run() == nil {
		t.Fatalf("release exported unpublished review data or failed to remove the checkout: %+v", result)
	}
}
