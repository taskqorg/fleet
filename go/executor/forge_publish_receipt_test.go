package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fleet/contract"
)

// A review is bound to the commit in the receipt: when the branch moves during publish_draft, the pushed commit is still
// the one the receipt names.
func TestPublishDraftPushesTheRecordedCommit(t *testing.T) {
	read, moved := strings.Repeat("c", 40), strings.Repeat("d", 40)
	dir := t.TempDir()
	head, pushed, path := write(t, filepath.Join(dir, "head"), read), filepath.Join(dir, "pushed"), filepath.Join(dir, "journal.sqlite")
	// Reading HEAD moves the branch. A push of HEAD or of a ref sends the moved branch, a pinned commit goes as it is.
	git := fmt.Sprintf(`#!/bin/sh
case "$1 $2" in
  "config "*) exit 1 ;;
  "symbolic-ref "*|"rev-parse --abbrev-ref") echo fleet/invented; exit ;;
  "rev-parse "*) cat %[1]q; echo %[2]s > %[1]q; exit ;;
esac
for last in "$@"; do [ "$last" = push ] && push=1; done
[ -z "$push" ] && exit
src=${last%%%%:*}
case "$src" in HEAD|refs/*) src=$(cat %[1]q) ;; esac
echo "$src" > %[3]q
`, head, moved, pushed)
	glab := `#!/bin/sh
echo '[{"iid":7,"state":"opened","source_branch":"fleet/invented","target_branch":"main","sha":"` + strings.Repeat("a", 40) + `","draft":true}]'
`
	for name, body := range map[string]string{"git": git, "glab": glab} {
		noErr(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700))
	}
	noErr(t, os.MkdirAll(filepath.Join(dir, "glab-cli"), 0o700))
	write(t, filepath.Join(dir, "glab-cli", "config.yml"), "hosts: {}\n")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FLEET_FORGE_REPOSITORIES", "gitlab.example.test/invented/project")
	t.Chdir(t.TempDir())
	_, err := publishingCall("publish_draft", M{"title": "Invented", "body": "Invented"}, forgeContext{
		Provider: "gitlab", Host: "gitlab.example.test", Repo: "invented/project", Remote: "https://gitlab.example.test/invented/project.git",
		Repositories: "gitlab.example.test/invented/project", CredentialHome: dir, Store: dir, GlabStore: filepath.Join(dir, "glab-cli"), Workdir: dir,
		Branch: "fleet/invented", SessionBranch: "fleet/invented", Prefix: "fleet", Base: "main", MergeMethod: "merge", StaleBaseDays: new(int64(0)),
		HostId: "host", CommandId: "command", ExecutionId: "execution", ProjectId: "invented", Journal: path, ReportPublishing: true})
	noErr(t, err)
	db, err := openJournal(path)
	noErr(t, err)
	defer db.Close()
	var receipt string
	noErr(t, db.QueryRow("SELECT json_extract(body,'$.headSha') FROM outbox WHERE route=?", contract.RoutePublishingRecord.Path).Scan(&receipt))
	got, err := os.ReadFile(pushed)
	noErr(t, err)
	if sent := strings.TrimSuffix(strings.TrimSpace(string(got)), "^{commit}"); sent != read || receipt != read {
		t.Fatalf("read %s, pushed %s, receipt %s", read, sent, receipt)
	}
}
