package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// Requirement: publication stays in the configured GitHub repository; risk: an input URL redirects credentials.
func TestForgeRepositoryBoundary(t *testing.T) {
	for _, remote := range []string{"https://evil.test/o/r", "https://github.com@evil.test/o/r", "https://github.com/o/r?redirect=x", "https://github.com/o/r/extra", "file:///tmp/repo", "https://github.com/../repo", "https://user@github.com/o/r"} {
		if forgeRepo(remote) != "" {
			t.Fatalf("accepted %s", remote)
		}
	}
	if forgeRepo("https://github.com/invented/project.git") != "invented/project" {
		t.Fatal("valid project refused")
	}
	_, err := forgeCall("publish_draft", M{"title": "diagnostic", "body": "fixture"}, M{"repo": "invented/project", "branch": "fleet/fixture", "prefix": "fleet", "repositories": "other/project"})
	if err == nil {
		t.Fatal("ungranted repository accepted")
	}
}

// requirement: push credentials and leased updates stay bound to the granted transport.
// risk: a URL named as a local remote redirects the push.
func TestForgeRejectsURLNamedRemote(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "remote.https://github.com/invented/project.git.url", "https://example.test/other.git"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := checkCleanTransportConfig(forgeContext{Workdir: dir, Home: dir}); err == nil {
		t.Fatal("accepted local remote override for a granted URL")
	}
}

// Requirement: readiness must release a hung external command; risk: a probe blocks dispatch forever.
func TestCodingProbeHung(t *testing.T) {
	c := exec.Command("/bin/sh", "-c", "sleep 30 & wait")
	started := time.Now()
	if _, err := boundedOutput(c, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("hung probe did not release")
	}
}

// Requirement: T-FLT-29 — ParseRepoRemote and ParseForgeRepoEntry detect GitHub and self-hosted GitLab (including nested subgroups) while rejecting mismatched or malformed hosts.
// Risk: an untrusted remote or mismatched host hint redirects credentials or rejects valid self-hosted GitLab repositories.
func TestPublishingProviderDetectionAndBoundary(t *testing.T) {
	ref, ok := contract.ParseRepoRemote("git@gitlab.ufobe.com:gradus/cyprusbz.git", "gitlab", "")
	if !ok || ref.Provider != "gitlab" || ref.Host != "gitlab.ufobe.com" || ref.Slug != "gradus/cyprusbz" {
		t.Fatalf("unexpected self-hosted gitlab ref: %+v ok=%v", ref, ok)
	}
	subRef, ok := contract.ParseRepoRemote("https://gitlab.example.com/org/team/app.git", "", "")
	if !ok || subRef.Provider != "gitlab" || subRef.Host != "gitlab.example.com" || subRef.Slug != "org/team/app" {
		t.Fatalf("unexpected subgroup gitlab ref: %+v ok=%v", subRef, ok)
	}
	// Explicit forge: gitlab works even when hostname does not start with "gitlab."
	customRef, ok := contract.ParseRepoRemote("https://code.internal.corp/platform/svc.git", "gitlab", "code.internal.corp")
	if !ok || customRef.Provider != "gitlab" || customRef.Host != "code.internal.corp" || customRef.Slug != "platform/svc" {
		t.Fatalf("unexpected explicit gitlab host ref: %+v ok=%v", customRef, ok)
	}
	if _, ok := contract.ParseRepoRemote("https://code.internal.corp/platform/svc.git", "gitlab", "other.corp"); ok {
		t.Fatal("mismatched host hint accepted")
	}
	if _, ok := contract.ParseRepoRemote("https://code.internal.corp/platform/svc.git", "", ""); ok {
		t.Fatal("ambiguous non-github/non-gitlab host accepted without explicit forge")
	}
	if !contract.ForgeRepoGranted("gitlab.ufobe.com/gradus/cyprusbz,taskqorg/fleet", ref) {
		t.Fatal("expected granted self-hosted gitlab repo")
	}
	if contract.ForgeRepoGranted("gitlab.other.com/gradus/cyprusbz", ref) {
		t.Fatal("grant on wrong host accepted")
	}
	// A group grant covers today's and future projects of the group, on its host only.
	if !contract.ForgeRepoGranted("gitlab.ufobe.com/gradus/*", ref) {
		t.Fatal("group grant did not cover a project of the group")
	}
	if contract.ForgeRepoGranted("gitlab.other.com/gradus/*", ref) || contract.ForgeRepoGranted("gitlab.ufobe.com/grad/*", ref) {
		t.Fatal("group grant on wrong host or group accepted")
	}
	if _, _, ok := contract.ParseForgeRepoEntry("gitlab.ufobe.com/*"); ok {
		t.Fatal("host-wide grant accepted")
	}
}

func TestGitLabRepublishDraftAfterRebase(t *testing.T) {
	oldSHA := strings.Repeat("a", 40)
	newSHA := strings.Repeat("b", 40)
	wrongSHA := strings.Repeat("c", 40)
	binDir := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "remote_sha")
	if err := os.WriteFile(stateFile, []byte(oldSHA), 0o600); err != nil {
		t.Fatal(err)
	}
	pushModeFile := filepath.Join(t.TempDir(), "push_mode")
	if err := os.WriteFile(pushModeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "config" ]; then
  exit 1
fi
if [ "$1" = "symbolic-ref" ] || ([ "$1" = "rev-parse" ] && [ "$2" = "--abbrev-ref" ]); then
  echo "fleet/t-cbz-145"
  exit 0
fi
if [ "$1" = "rev-parse" ]; then
  echo "%s"
  exit 0
fi
for arg in "$@"; do
  if [ "$arg" = "push" ]; then
    mode=$(cat "%s")
    if [ "$mode" = "protected" ]; then
      echo "remote: GitLab: You are not allowed to force push code to a protected branch on this project."
      exit 1
    fi
    echo "%s" > "%s"
    exit 0
  fi
done
exit 0
`, newSHA, pushModeFile, newSHA, stateFile)
	glabScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo "Logged in to gitlab.ufobe.com as fleet-bot"
  exit 0
fi
sha=$(cat "%s")
printf '[{"iid":131,"web_url":"https://gitlab.ufobe.com/gradus/cyprusbz-next/-/merge_requests/131","state":"opened","source_branch":"fleet/t-cbz-145","target_branch":"main","sha":"%%s","draft":false}]\n' "$sha"
`, stateFile)
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(gitScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "glab"), []byte(glabScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("FLEET_FORGE_REPOSITORIES", "gitlab.ufobe.com/gradus/cyprusbz-next")

	workDir := t.TempDir()
	t.Chdir(workDir)
	credDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(credDir, "glab-cli"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(credDir, "glab-cli", "config.yml"), []byte("hosts: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := forgeContext{
		Repositories:   "gitlab.ufobe.com/gradus/cyprusbz-next",
		CredentialHome: credDir,
		Store:          credDir,
		GlabStore:      filepath.Join(credDir, "glab-cli"),
		Workdir:        workDir,
		Repo:           "gradus/cyprusbz-next",
		Provider:       "gitlab",
		Host:           "gitlab.ufobe.com",
		Remote:         "https://gitlab.ufobe.com/gradus/cyprusbz-next.git",
		Branch:         "fleet/t-cbz-145",
		SessionBranch:  "fleet/t-cbz-145",
		Prefix:         "fleet",
		Base:           "main",
		MergeMethod:    "merge",
	}
	args := M{
		"requestId":             "req-republish-1",
		"title":                 "feat: rebased change",
		"body":                  "Updated after rebase",
		"expectedHeadSha":       newSHA,
		"expectedRemoteHeadSha": oldSHA,
		"number":                131,
		"artifactId":            "art_123456",
	}
	res, err := publishingCall("publish_draft", args, ctx)
	if err != nil {
		t.Fatalf("expected GitLab rebase recovery to succeed, got: %v", err)
	}
	resMap, ok := res.(M)
	if !ok {
		t.Fatalf("expected map result, got %T", res)
	}
	content := resMap["content"].([]any)[0].(M)["text"].(string)
	if !strings.Contains(content, newSHA) || !strings.Contains(content, `"number":131`) {
		t.Fatalf("unexpected republish response: %s", content)
	}

	// Stale remote lease should be rejected.
	args["expectedRemoteHeadSha"] = wrongSHA
	if _, err := publishingCall("publish_draft", args, ctx); err == nil || !strings.Contains(err.Error(), "stale remote lease") {
		t.Fatalf("expected stale remote lease error, got: %v", err)
	}

	// Protected branch rejection should name the missing GitLab project setting.
	if err := os.WriteFile(stateFile, []byte(oldSHA), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pushModeFile, []byte("protected"), 0o600); err != nil {
		t.Fatal(err)
	}
	args["expectedRemoteHeadSha"] = oldSHA
	if _, err := publishingCall("publish_draft", args, ctx); err == nil || !strings.Contains(err.Error(), "Allowed to force push") {
		t.Fatalf("expected GitLab protected branch setting error, got: %v", err)
	}
}
