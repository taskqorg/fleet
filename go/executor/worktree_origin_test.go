package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

const (
	fixtureOriginA = "https://forge.example.invalid/synthetic/alpha.git"
	fixtureOriginB = "https://forge.example.invalid/synthetic/bravo.git"
)

func originFixture(t *testing.T) (root, a, b, sha string) {
	t.Helper()
	root, err := canon(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b = filepath.Join(root, "alpha"), filepath.Join(root, "bravo")
	runGit(t, root, "init", "-q", "-b", "main", a)
	runGit(t, a, "commit", "-q", "--allow-empty", "-m", "base")
	runGit(t, root, "clone", "-q", a, b)
	runGit(t, a, "remote", "add", "origin", fixtureOriginA)
	runGit(t, b, "remote", "set-url", "origin", fixtureOriginB)
	for _, repo := range []string{a, b} {
		runGit(t, repo, "config", "--local", "protocol.https.allow", "never")
	}
	sha = runGit(t, a, "rev-parse", "HEAD")
	if runGit(t, b, "rev-parse", "HEAD") != sha {
		t.Fatal("fixture checkouts do not share the exact commit")
	}
	return root, a, b, sha
}

func TestStartCheckoutOriginRequiresBoundRepository(t *testing.T) {
	ok, off := true, false
	pinned := proj(M{"repos": []M{{"remote": fixtureOriginA, "forge": "gitlab"}}})
	invalid := proj(M{"repos": []M{{"remote": "/local/not-a-forge"}}})
	multiple := pinned
	multiple.Repos = append(slices.Clone(pinned.Repos), pinned.Repos[0])
	for _, tc := range []struct {
		name    string
		flag    *bool
		project contract.ProjectContext
		bundle  *contract.ReviewBundleCheckout
		want    string
		refused bool
	}{
		{name: "omitted", project: pinned},
		{name: "explicit false", flag: &off, project: invalid},
		{name: "exact", flag: &ok, project: pinned, want: "synthetic/alpha"},
		{name: "empty", flag: &ok, refused: true},
		{name: "ambiguous", flag: &ok, project: multiple, refused: true},
		{name: "invalid", flag: &ok, project: invalid, refused: true},
		{name: "flagged bundle", flag: &ok, project: pinned, bundle: &contract.ReviewBundleCheckout{}, refused: true},
		{name: "legacy bundle", project: pinned, bundle: &contract.ReviewBundleCheckout{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := startCheckoutOrigin(contract.StartPayload{VerifyCheckoutOrigin: tc.flag, ReviewBundle: tc.bundle}, tc.project)
			switch {
			case tc.refused:
				if err == nil || ref != nil {
					t.Fatal("invalid guarded start was accepted", ref, err)
				}
			case tc.want != "":
				if err != nil || ref == nil || ref.Slug != tc.want {
					t.Fatal("exact forge repository not bound", ref, err)
				}
			default:
				if err != nil || ref != nil {
					t.Fatal("legacy start acquired a new restriction", ref, err)
				}
			}
		})
	}
}

func TestNativeStartCheckoutOriginBeforeWorktreeOrHarness(t *testing.T) {
	root, a, b, sha := originFixture(t)
	e, executorRoot := scriptExecutor(t)
	defer e.db.Close()
	home := filepath.Join(executorRoot, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(executorRoot, "codex-fixture")
	marker := filepath.Join(executorRoot, "unexpected-start")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := mustWriteCleanup(t, filepath.Join(executorRoot, "accounts.json"), enc(M{"fixture": M{
		"harness": "codex", "home": home, "nativeHome": home, "executable": harness,
	}}))
	t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
	t.Setenv("FLEET_PROJECT_ROOTS", root)

	for _, tc := range []struct {
		name, repo, reason string
		flag               any
		explicitEmpty      bool
	}{
		{name: "wrong", repo: b, flag: true, reason: checkoutReadinessFailure + "checkout origin does not match requested repository gitlab:forge.example.invalid/synthetic/alpha"},
		{name: "missing", flag: true, reason: checkoutReadinessFailure + "no checkout for the requested repository"},
		{name: "empty path", flag: true, explicitEmpty: true, reason: checkoutReadinessFailure + "no checkout for the requested repository"},
		{name: "no Git checkout", repo: root, flag: true, reason: checkoutReadinessFailure + "no Git checkout for the requested repository"},
		{name: "exact", repo: a, flag: true, reason: "setup-failed"},
		{name: "legacy omitted", repo: b, reason: "setup-failed"},
		{name: "legacy false", repo: b, flag: false, reason: "setup-failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := M{"repos": []M{{"remote": fixtureOriginA, "forge": "gitlab"}},
				"worktree": M{"baseRef": sha}, "scripts": M{"setup": "exit 42"}}
			payload := M{"model": "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "fixture", "project": project}
			if tc.repo != "" || tc.explicitEmpty {
				payload["workingDirectory"] = tc.repo
			}
			if tc.flag != nil {
				payload["verifyCheckoutOrigin"] = tc.flag
			}
			id := strings.ReplaceAll(tc.name, " ", "-")
			if err := e.run(M{"id": id, "executionId": id, "sessionId": id, "kind": "start", "payload": payload}); err != nil {
				t.Fatal(err)
			}
			if got := failureReasons(t, e, id); !slices.Equal(got, []string{tc.reason}) || lastReceipt(e, id) != "failed" {
				t.Fatalf("want preparation failure %q, got %q receipt %q", tc.reason, got, lastReceipt(e, id))
			}
			workspace := filepath.Join(e.commandDir(id, ""), "worktree")
			if exists(workspace) != (tc.reason == "setup-failed") || len(e.live) != 0 || exists(marker) {
				t.Fatal("incorrect workspace or native launch after preparation")
			}
			if exists(workspace) {
				if runGit(t, workspace, "rev-parse", "HEAD") != sha || runGit(t, workspace, "symbolic-ref", "HEAD") != "refs/heads/fleet/"+id {
					t.Fatal("writer start lost its branch or base")
				}
			}
		})
	}
}

func TestWorktreeCheckoutOriginRetained(t *testing.T) {
	root, a, b, sha := originFixture(t)
	project := proj(M{"repos": []M{{"remote": fixtureOriginA, "forge": "gitlab"}}})
	check := true
	want, err := startCheckoutOrigin(contract.StartPayload{VerifyCheckoutOrigin: &check}, project)
	if err != nil || want == nil {
		t.Fatal(want, err)
	}
	t.Run("shared registration", func(t *testing.T) {
		dir, session := t.TempDir(), "shared-other-checkout"
		w, _, created, _, err := worktree(dir, session, b, true, []string{root}, nil, project, "", true, false, false)
		if err != nil || !created {
			t.Fatal(w, created, err)
		}
		runGit(t, b, "remote", "set-url", "origin", fixtureOriginA)
		t.Cleanup(func() { runGit(t, b, "remote", "set-url", "origin", fixtureOriginB) })
		_, _, _, _, err = worktreeWithCheckoutOrigin(dir, session, a, true, []string{root}, nil, project, "", true, false, false, want)
		if err == nil || err.Error() != "existing worktree belongs to a different Git checkout" {
			t.Fatal("same origin or commit bypassed registration:", err)
		}
		if runGit(t, w, "rev-parse", "HEAD") != sha {
			t.Fatal("refused retained worktree changed")
		}
	})
	for _, tc := range []struct {
		name    string
		private bool
	}{
		{name: "shared"},
		{name: "private", private: true},
	} {
		t.Run(tc.name+" retained effective origin", func(t *testing.T) {
			dir := t.TempDir()
			prepare := func() (string, bool, error) {
				w, _, created, _, err := worktreeWithCheckoutOrigin(dir, tc.name, a, true, []string{root}, nil, project, "", true, false, tc.private, want)
				return w, created, err
			}
			w, created, err := prepare()
			if err != nil || !created {
				t.Fatal(w, created, err)
			}
			local := filepath.Join(w, "retained.txt")
			mustWriteCleanup(t, local, "in-progress writer data")
			if got, created, err := prepare(); err != nil || created || got != w {
				t.Fatal("could not reuse authorized workspace:", got, created, err)
			}
			if tc.private {
				runGit(t, w, "remote", "set-url", "origin", fixtureOriginB)
			} else {
				runGit(t, a, "config", "extensions.worktreeConfig", "true")
				runGit(t, w, "config", "--worktree", "url."+fixtureOriginB+".insteadOf", fixtureOriginA)
				t.Cleanup(func() { runGit(t, a, "config", "--unset", "extensions.worktreeConfig") })
			}
			if runGit(t, a, "remote", "get-url", "origin") != fixtureOriginA || runGit(t, w, "remote", "get-url", "origin") != fixtureOriginB {
				t.Fatal("worktree origin fixture did not isolate its effective origin")
			}
			_, created, err = prepare()
			if err == nil || created || !strings.HasPrefix(err.Error(), "existing worktree: checkout origin does not match") {
				t.Fatal("worktree's wrong effective origin was not refused:", err)
			}
			content, err := os.ReadFile(local)
			if err != nil || string(content) != "in-progress writer data" ||
				runGit(t, w, "rev-parse", "HEAD") != sha || runGit(t, w, "symbolic-ref", "HEAD") != "refs/heads/fleet/"+tc.name {
				t.Fatal("origin refusal modified retained workspace")
			}
		})
	}
}

func TestNativeStartCheckoutOriginRechecksSuccessfulSetup(t *testing.T) {
	for _, tc := range []struct {
		name, origin string
	}{
		{name: "changed", origin: fixtureOriginB},
		{name: "matches", origin: fixtureOriginA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, a, _, _ := originFixture(t)
			e, executorRoot := scriptExecutor(t)
			defer e.db.Close()
			home := filepath.Join(executorRoot, "home")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			harness := filepath.Join(executorRoot, "codex-fixture")
			if err := os.WriteFile(harness, []byte("#!/bin/sh\nif [ -f .fixture-setup-ok ]; then touch .fixture-harness-started; fi\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			registry := mustWriteCleanup(t, filepath.Join(executorRoot, "accounts.json"), enc(M{"fixture": M{
				"harness": "codex", "home": home, "nativeHome": home, "executable": harness,
			}}))
			t.Setenv("FLEET_NATIVE_ACCOUNTS", registry)
			t.Setenv("FLEET_PROJECT_ROOTS", root)
			setup := "git remote set-url origin '" + tc.origin + "' && touch .fixture-setup-ok"
			payload := M{"model": "gpt-6.1-sol", "effort": "low", "account": "fixture", "text": "fixture",
				"workingDirectory": a, "verifyCheckoutOrigin": true, "project": M{
					"repos":   []M{{"remote": fixtureOriginA, "forge": "gitlab"}},
					"scripts": M{"setup": setup},
				}}
			id := "origin-setup-" + tc.name
			if err := e.run(M{"id": id, "executionId": id, "sessionId": id, "kind": "start", "payload": payload}); err != nil {
				t.Fatal(err)
			}
			settle(t, e, id)
			workspace := filepath.Join(e.commandDir(id, ""), "worktree")
			if !exists(filepath.Join(workspace, ".fixture-setup-ok")) || runGit(t, workspace, "remote", "get-url", "origin") != tc.origin {
				t.Fatal("setup did not succeed with the expected Git origin")
			}
			started := exists(filepath.Join(workspace, ".fixture-harness-started"))
			if tc.origin == fixtureOriginA {
				if !started {
					t.Fatalf("verified checkout did not reach the local harness: receipt=%q reasons=%q", lastReceipt(e, id), failureReasons(t, e, id))
				}
				return
			}
			want := "worktree after setup: checkout origin does not match requested repository gitlab:forge.example.invalid/synthetic/alpha"
			if reasons := failureReasons(t, e, id); started || lastReceipt(e, id) != "failed" || !slices.Equal(reasons, []string{want}) {
				t.Fatalf("changed origin reached native start: started=%t receipt=%q reasons=%q", started, lastReceipt(e, id), reasons)
			}
		})
	}
}
