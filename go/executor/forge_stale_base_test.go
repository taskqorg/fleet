package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func runGitAt(t *testing.T, dir string, when time.Time, args ...string) string {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	ts := when.UTC().Format(time.RFC3339)
	c.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_AUTHOR_DATE="+ts,
		"GIT_COMMITTER_DATE="+ts,
	)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupStaleBaseFixture(t *testing.T, ageDays int, conflict bool) (workDir, remoteDir, branchHead, mainHead string) {
	t.Helper()
	root := t.TempDir()
	remoteDir = filepath.Join(root, "remote.git")
	workDir = filepath.Join(root, "work")

	baseTime := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	mainTime := baseTime.Add(time.Duration(ageDays) * 24 * time.Hour)

	runGitAt(t, root, baseTime, "init", "--bare", "-b", "main", remoteDir)
	runGitAt(t, root, baseTime, "clone", remoteDir, workDir)
	if err := os.WriteFile(filepath.Join(workDir, "shared.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitAt(t, workDir, baseTime, "add", "shared.txt")
	runGitAt(t, workDir, baseTime, "commit", "-m", "base commit")
	runGitAt(t, workDir, baseTime, "push", "-u", "origin", "main")

	// Create PR branch from baseTime.
	runGitAt(t, workDir, baseTime, "checkout", "-b", "fleet/test-session")
	if conflict {
		if err := os.WriteFile(filepath.Join(workDir, "shared.txt"), []byte("branch change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitAt(t, workDir, baseTime.Add(time.Hour), "add", "shared.txt")
	} else {
		if err := os.WriteFile(filepath.Join(workDir, "feature.txt"), []byte("feature\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitAt(t, workDir, baseTime.Add(time.Hour), "add", "feature.txt")
	}
	runGitAt(t, workDir, baseTime.Add(time.Hour), "commit", "-m", "feature commit")
	branchHead = runGitAt(t, workDir, baseTime.Add(time.Hour), "rev-parse", "HEAD")

	// Advance main in a separate clone so remote origin/main moves ahead by ageDays.
	advDir := filepath.Join(root, "adv")
	runGitAt(t, root, mainTime, "clone", remoteDir, advDir)
	if conflict {
		if err := os.WriteFile(filepath.Join(advDir, "shared.txt"), []byte("main change\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitAt(t, advDir, mainTime, "add", "shared.txt")
	} else {
		if err := os.WriteFile(filepath.Join(advDir, "main-only.txt"), []byte("from main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitAt(t, advDir, mainTime, "add", "main-only.txt")
	}
	runGitAt(t, advDir, mainTime, "commit", "-m", "advance main")
	runGitAt(t, advDir, mainTime, "push", "origin", "main")
	mainHead = runGitAt(t, advDir, mainTime, "rev-parse", "HEAD")
	return workDir, remoteDir, branchHead, mainHead
}

// Requirement: T-FLT-1045 — PR branches whose merge base is >7 days older than main are updated
// before review or CI per repository policy (rebase or merge); conflicts stop naming files;
// the threshold is a configurable setting.
func TestEnsureFreshBaseBeforePublish(t *testing.T) {
	// The cases share nothing: they run in parallel, each on its own Git fixture.
	t.Run("fresh branch within default 7-day threshold is not updated", func(t *testing.T) {
		t.Parallel()
		workDir, remoteDir, branchHead, _ := setupStaleBaseFixture(t, 5, false)
		ctx := forgeContext{Workdir: workDir, Remote: remoteDir, Base: "main", Branch: "fleet/test-session"}
		args := publishingArgs{ExpectedHeadSha: &branchHead}

		gotArgs, upd, err := ensureFreshBaseBeforePublish(ctx, args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if upd.Updated {
			t.Fatalf("expected no update for 5-day-old base, got %+v", upd)
		}
		if *gotArgs.ExpectedHeadSha != branchHead {
			t.Fatalf("expected head unchanged (%s), got %s", branchHead, *gotArgs.ExpectedHeadSha)
		}
	})

	t.Run("stale branch (>7 days) rebases cleanly by default", func(t *testing.T) {
		t.Parallel()
		workDir, remoteDir, branchHead, mainHead := setupStaleBaseFixture(t, 10, false)
		ctx := forgeContext{Workdir: workDir, Remote: remoteDir, Base: "main", Branch: "fleet/test-session"}
		args := publishingArgs{ExpectedHeadSha: &branchHead}

		gotArgs, upd, err := ensureFreshBaseBeforePublish(ctx, args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !upd.Updated || upd.Method != "rebase" || upd.PreviousHeadSha != branchHead || upd.HeadSha == branchHead {
			t.Fatalf("expected rebase update, got %+v", upd)
		}
		if *gotArgs.ExpectedHeadSha != upd.HeadSha {
			t.Fatalf("expectedHeadSha not updated: got %s want %s", *gotArgs.ExpectedHeadSha, upd.HeadSha)
		}
		// Verify linear history (parent of new HEAD is mainHead, no merge commit).
		parents := strings.Fields(runGitAt(t, workDir, time.Now(), "rev-list", "--parents", "-n", "1", "HEAD"))
		if len(parents) != 2 || parents[1] != mainHead {
			t.Fatalf("expected single parent %s after rebase, got %v", mainHead, parents)
		}
		if _, err := os.Stat(filepath.Join(workDir, "main-only.txt")); err != nil {
			t.Fatalf("expected main-only.txt in rebased worktree: %v", err)
		}
	})

	t.Run("stale branch merges when repository policy is merge", func(t *testing.T) {
		t.Parallel()
		workDir, remoteDir, branchHead, mainHead := setupStaleBaseFixture(t, 10, false)
		ctx := forgeContext{
			Workdir: workDir, Remote: remoteDir, Base: "main", Branch: "fleet/test-session",
			BranchUpdateMethod: "merge",
		}
		args := publishingArgs{ExpectedHeadSha: &branchHead}

		gotArgs, upd, err := ensureFreshBaseBeforePublish(ctx, args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !upd.Updated || upd.Method != "merge" || upd.PreviousHeadSha != branchHead || upd.HeadSha == branchHead {
			t.Fatalf("expected merge update, got %+v", upd)
		}
		if *gotArgs.ExpectedHeadSha != upd.HeadSha {
			t.Fatalf("expectedHeadSha not updated: got %s want %s", *gotArgs.ExpectedHeadSha, upd.HeadSha)
		}
		parents := strings.Fields(runGitAt(t, workDir, time.Now(), "rev-list", "--parents", "-n", "1", "HEAD"))
		if len(parents) != 3 || parents[1] != branchHead || parents[2] != mainHead {
			t.Fatalf("expected merge commit with parents [%s %s], got %v", branchHead, mainHead, parents)
		}
	})

	for _, method := range []string{"rebase", "merge"} {
		t.Run("conflict stops with conflicting files named and aborts ("+method+")", func(t *testing.T) {
			t.Parallel()
			workDir, remoteDir, branchHead, _ := setupStaleBaseFixture(t, 10, true)
			ctx := forgeContext{
				Workdir: workDir, Remote: remoteDir, Base: "main", Branch: "fleet/test-session",
				BranchUpdateMethod: method,
			}
			args := publishingArgs{ExpectedHeadSha: &branchHead}

			_, upd, err := ensureFreshBaseBeforePublish(ctx, args)
			if err == nil {
				t.Fatalf("expected conflict error, got nil (update=%+v)", upd)
			}
			if !strings.Contains(err.Error(), "conflicts in: shared.txt") {
				t.Fatalf("expected conflicting file named in error, got: %v", err)
			}
			// Worktree must be aborted cleanly and still at original branchHead.
			curHead := runGitAt(t, workDir, time.Now(), "rev-parse", "HEAD")
			if curHead != branchHead {
				t.Fatalf("expected HEAD unchanged at %s after aborted conflict, got %s", branchHead, curHead)
			}
			status := runGitAt(t, workDir, time.Now(), "status", "--porcelain")
			if status != "" {
				t.Fatalf("expected clean worktree after aborted conflict, got: %q", status)
			}
		})
	}

	t.Run("custom staleBaseDays setting controls threshold and 0 disables", func(t *testing.T) {
		t.Parallel()
		workDir, remoteDir, branchHead, _ := setupStaleBaseFixture(t, 5, false)
		zero := int64(0)
		ctxOff := forgeContext{Workdir: workDir, Remote: remoteDir, Base: "main", Branch: "fleet/test-session", StaleBaseDays: &zero}
		if _, upd, err := ensureFreshBaseBeforePublish(ctxOff, publishingArgs{}); err != nil || upd.Updated {
			t.Fatalf("staleBaseDays=0 should disable update, got upd=%+v err=%v", upd, err)
		}

		three := int64(3)
		ctxThree := forgeContext{Workdir: workDir, Remote: remoteDir, Base: "main", Branch: "fleet/test-session", StaleBaseDays: &three}
		_, upd, err := ensureFreshBaseBeforePublish(ctxThree, publishingArgs{ExpectedHeadSha: &branchHead})
		if err != nil || !upd.Updated || upd.ThresholdDays != 3 {
			t.Fatalf("staleBaseDays=3 should update 5-day-old branch, got upd=%+v err=%v", upd, err)
		}
	})

	t.Run("reviewer checkout guard rejects stale reviewHeadSha", func(t *testing.T) {
		t.Parallel()
		workDir, remoteDir, branchHead, _ := setupStaleBaseFixture(t, 10, false)
		// Fetch origin/main into workDir so origin/main is present for checkReviewHeadStaleBase.
		runGitAt(t, workDir, time.Now(), "fetch", remoteDir, "refs/heads/main:refs/remotes/origin/main")
		err := checkReviewHeadStaleBase(workDir, contract.ProjectContext{}, nil, branchHead)
		if err == nil || !strings.Contains(err.Error(), "stale-base:") {
			t.Fatalf("expected stale-base error for 10-day-old reviewHeadSha, got: %v", err)
		}
		zero := int64(0)
		if err := checkReviewHeadStaleBase(workDir, contract.ProjectContext{Integration: &contract.ProjectIntegration{StaleBaseDays: &zero}}, nil, branchHead); err != nil {
			t.Fatalf("expected staleBaseDays=0 to allow reviewHeadSha, got: %v", err)
		}
	})

	t.Run("fetch failure fails closed", func(t *testing.T) {
		t.Parallel()
		workDir, _, branchHead, _ := setupStaleBaseFixture(t, 5, false)
		ctx := forgeContext{
			Workdir: workDir,
			Remote:  filepath.Join(t.TempDir(), "missing-remote.git"),
			Base:    "main",
			Branch:  "fleet/test-session",
		}
		if _, _, err := ensureFreshBaseBeforePublish(ctx, publishingArgs{ExpectedHeadSha: &branchHead}); err == nil || !strings.Contains(err.Error(), "could not fetch") {
			t.Fatalf("expected fetch failure to fail closed, got: %v", err)
		}
	})

	t.Run("large staleBaseDays threshold does not overflow", func(t *testing.T) {
		t.Parallel()
		workDir, remoteDir, branchHead, _ := setupStaleBaseFixture(t, 10, false)
		huge := int64(106752)
		ctx := forgeContext{Workdir: workDir, Remote: remoteDir, Base: "main", Branch: "fleet/test-session", StaleBaseDays: &huge}
		_, upd, err := ensureFreshBaseBeforePublish(ctx, publishingArgs{ExpectedHeadSha: &branchHead})
		if err != nil || upd.Updated {
			t.Fatalf("expected large threshold to not overflow or update 10-day-old branch, got upd=%+v err=%v", upd, err)
		}
	})

	t.Run("Fleet repository policy always enforces rebase over merge", func(t *testing.T) {
		t.Parallel()
		ctx := forgeContext{Provider: "github", Host: "github.com", Repo: "taskqorg/fleet", BranchUpdateMethod: "merge"}
		if got := branchUpdateMethod(ctx); got != "rebase" {
			t.Fatalf("expected Fleet repo policy to force rebase, got %q", got)
		}
	})

	t.Run("isolated bare staging repo rebases cleanly", func(t *testing.T) {
		t.Parallel()
		workDir, remoteDir, branchHead, mainHead := setupStaleBaseFixture(t, 10, false)
		bare := filepath.Join(t.TempDir(), "stage.git")
		runGitAt(t, filepath.Dir(bare), time.Now(), "clone", "--bare", workDir, bare)
		runGitAt(t, bare, time.Now(), "symbolic-ref", "HEAD", "refs/heads/fleet/test-session")
		ctx := forgeContext{Workdir: bare, Remote: remoteDir, Base: "main", Branch: "fleet/test-session"}
		gotArgs, upd, err := ensureFreshBaseBeforePublish(ctx, publishingArgs{ExpectedHeadSha: &branchHead})
		if err != nil || !upd.Updated || upd.Method != "rebase" || *gotArgs.ExpectedHeadSha != upd.HeadSha {
			t.Fatalf("bare stage rebase failed: upd=%+v err=%v", upd, err)
		}
		parents := strings.Fields(runGitAt(t, bare, time.Now(), "rev-list", "--parents", "-n", "1", "refs/heads/fleet/test-session"))
		if len(parents) != 2 || parents[1] != mainHead {
			t.Fatalf("expected single parent %s in bare stage after rebase, got %v", mainHead, parents)
		}
	})
}
