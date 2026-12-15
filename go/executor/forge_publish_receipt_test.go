package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: a publish_draft receipt names the exact commit that was pushed, through project-publishing and through
// the legacy project-forge alias alike, so review admission (AuditBranchHeadPublished) finds the new head.
// Risk: GitLab refreshes an MR's sha asynchronously after a push; recording the forge view right after the push
// recorded the previous head, and session_start for the reviewer of the new head answered 409 (T-CBZ-169, Q-CBZ-493).
func TestPublishDraftReceiptRecordsPushedHead(t *testing.T) {
	staleSHA := strings.Repeat("a", 40)
	pushedSHA := strings.Repeat("b", 40)
	for _, server := range []string{"project-publishing", "project-forge"} {
		t.Run(server, func(t *testing.T) {
			binDir := t.TempDir()
			gitScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "config" ]; then
  exit 1
fi
if [ "$1" = "symbolic-ref" ] || ([ "$1" = "rev-parse" ] && [ "$2" = "--abbrev-ref" ]); then
  echo "fleet/t-cbz-169"
  exit 0
fi
if [ "$1" = "rev-parse" ]; then
  echo "%s"
  exit 0
fi
exit 0
`, pushedSHA)
			// The MR already exists; its sha still names the head before this push.
			glabScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "auth" ] && [ "$2" = "status" ]; then
  echo "Logged in to gitlab.ufobe.com as fleet-bot"
  exit 0
fi
printf '[{"iid":232,"web_url":"https://gitlab.ufobe.com/gradus/cyprusbz-next/-/merge_requests/232","state":"opened","source_branch":"fleet/t-cbz-169","target_branch":"main","sha":"%s","draft":true}]\n'
`, staleSHA)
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
			journal := filepath.Join(t.TempDir(), "journal.sqlite")
			noStale := int64(0)
			ctx := forgeContext{
				Repositories:     "gitlab.ufobe.com/gradus/cyprusbz-next",
				CredentialHome:   credDir,
				Store:            credDir,
				GlabStore:        filepath.Join(credDir, "glab-cli"),
				Workdir:          workDir,
				Repo:             "gradus/cyprusbz-next",
				Provider:         "gitlab",
				Host:             "gitlab.ufobe.com",
				Remote:           "https://gitlab.ufobe.com/gradus/cyprusbz-next.git",
				Branch:           "fleet/t-cbz-169",
				SessionBranch:    "fleet/t-cbz-169",
				Prefix:           "fleet",
				Base:             "main",
				MergeMethod:      "merge",
				StaleBaseDays:    &noStale,
				HostId:           "invented-host",
				CommandId:        "invented-start",
				ExecutionId:      "invented-execution",
				ProjectId:        "cbz",
				Journal:          journal,
				ReportPublishing: true,
			}
			args := M{"title": "fix: review findings", "body": "Fixes"}
			var err error
			if server == "project-forge" {
				_, err = forgeCall("publish_draft", args, ctx)
			} else {
				_, err = publishingCall("publish_draft", args, ctx)
			}
			if err != nil {
				t.Fatalf("publish_draft through %s: %v", server, err)
			}
			db, err := openJournal(journal)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var body string
			if err := db.QueryRow("SELECT body FROM outbox WHERE route=?", contract.RoutePublishingRecord.Path).Scan(&body); err != nil {
				t.Fatalf("%s publish_draft wrote no receipt: %v", server, err)
			}
			var rec contract.PublishingHostRecord
			if err := json.Unmarshal([]byte(body), &rec); err != nil {
				t.Fatal(err)
			}
			if rec.HeadSha != pushedSHA || rec.Branch != "fleet/t-cbz-169" || rec.Number != 232 || *rec.Action != "publish_draft" || rec.Error != nil {
				t.Fatalf("%s receipt does not name the pushed head: headSha=%s branch=%s number=%d action=%s",
					server, rec.HeadSha, rec.Branch, rec.Number, str0(rec.Action))
			}
		})
	}
}

// Requirement: publish_draft pushes the very commit its receipt names. Risk: in a checkout without private git the
// branch can move between reading HEAD and the push resolving HEAD again, so the receipt named X while Y was pushed.
func TestPublishDraftPushesTheRecordedCommit(t *testing.T) {
	readSHA := strings.Repeat("c", 40)
	movedSHA := strings.Repeat("d", 40)
	staleSHA := strings.Repeat("a", 40)
	for _, server := range []string{"project-publishing", "project-forge"} {
		t.Run(server, func(t *testing.T) {
			binDir, state := t.TempDir(), t.TempDir()
			headFile, pushedFile := filepath.Join(state, "head"), filepath.Join(state, "pushed")
			if err := os.WriteFile(headFile, []byte(readSHA), 0o600); err != nil {
				t.Fatal(err)
			}
			// Reading HEAD moves the branch afterwards (another commit lands). A push of HEAD or of the branch ref
			// resolves the current branch; a pinned SHA is pushed as is.
			gitScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "config" ]; then
  exit 1
fi
if [ "$1" = "symbolic-ref" ] || ([ "$1" = "rev-parse" ] && [ "$2" = "--abbrev-ref" ]); then
  echo "fleet/t-cbz-169"
  exit 0
fi
if [ "$1" = "rev-parse" ]; then
  cat "%[1]s"
  echo "%[2]s" > "%[1]s"
  exit 0
fi
for arg in "$@"; do last="$arg"; done
for arg in "$@"; do
  if [ "$arg" = "push" ]; then
    src="${last%%%%:*}"
    case "$src" in
      HEAD|refs/*) src=$(cat "%[1]s") ;;
    esac
    echo "$src" > "%[3]s"
    exit 0
  fi
done
exit 0
`, headFile, movedSHA, pushedFile)
			glabScript := fmt.Sprintf(`#!/bin/sh
printf '[{"iid":232,"web_url":"https://gitlab.ufobe.com/gradus/cyprusbz-next/-/merge_requests/232","state":"opened","source_branch":"fleet/t-cbz-169","target_branch":"main","sha":"%s","draft":true}]\n'
`, staleSHA)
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
			journal := filepath.Join(t.TempDir(), "journal.sqlite")
			noStale := int64(0)
			ctx := forgeContext{
				Repositories: "gitlab.ufobe.com/gradus/cyprusbz-next", CredentialHome: credDir, Store: credDir,
				GlabStore: filepath.Join(credDir, "glab-cli"), Workdir: workDir, Repo: "gradus/cyprusbz-next",
				Provider: "gitlab", Host: "gitlab.ufobe.com", Remote: "https://gitlab.ufobe.com/gradus/cyprusbz-next.git",
				Branch: "fleet/t-cbz-169", SessionBranch: "fleet/t-cbz-169", Prefix: "fleet", Base: "main",
				MergeMethod: "merge", StaleBaseDays: &noStale, HostId: "invented-host", CommandId: "invented-start",
				ExecutionId: "invented-execution", ProjectId: "cbz", Journal: journal, ReportPublishing: true,
			}
			args := M{"title": "fix: review findings", "body": "Fixes"}
			var err error
			if server == "project-forge" {
				_, err = forgeCall("publish_draft", args, ctx)
			} else {
				_, err = publishingCall("publish_draft", args, ctx)
			}
			if err != nil {
				t.Fatalf("publish_draft through %s: %v", server, err)
			}
			pushed, err := os.ReadFile(pushedFile)
			if err != nil {
				t.Fatalf("no push observed: %v", err)
			}
			db, err := openJournal(journal)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var body string
			if err := db.QueryRow("SELECT body FROM outbox WHERE route=?", contract.RoutePublishingRecord.Path).Scan(&body); err != nil {
				t.Fatalf("%s publish_draft wrote no receipt: %v", server, err)
			}
			var rec contract.PublishingHostRecord
			if err := json.Unmarshal([]byte(body), &rec); err != nil {
				t.Fatal(err)
			}
			// The push source is the pinned commit resolved as an object ("<sha>^{commit}").
			if got := strings.TrimSuffix(strings.TrimSpace(string(pushed)), "^{commit}"); got != readSHA || rec.HeadSha != got {
				t.Fatalf("%s receipt and push differ: pushed=%s receipt=%s (read %s, branch moved to %s)",
					server, got, rec.HeadSha, readSHA, movedSHA)
			}
		})
	}
}
