package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"

	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"fleet/contract"
)

const checkoutOwnershipFile = "fleet-checkout-owner"

type checkoutOwnership struct {
	Command string `json:"command"`
	Project string `json:"project"`
	Device  uint64 `json:"device"`
	Inode   uint64 `json:"inode"`
}

// Written in Fleet's staged clone before it is installed. A pre-existing
// checkout never receives the ownership record.
func markFleetCheckout(checkout, project, command string) error {
	st, err := os.Lstat(checkout)
	if err != nil {
		return err
	}
	id := st.Sys().(*syscall.Stat_t)
	marker := checkoutOwnership{Command: command, Project: project, Device: uint64(id.Dev), Inode: uint64(id.Ino)}
	return os.WriteFile(filepath.Join(checkout, ".git", checkoutOwnershipFile), []byte(enc(marker)), 0600)
}

func (e *executor) runHostProjectCleanup(cmd contract.Command) error {
	e.cleanupMu.Lock()
	reason := e.cleanHostProject(cmd)
	e.cleanupMu.Unlock()
	receipt := contract.Receipt{HostId: e.host, CommandId: cmd.Id(), ExecutionId: cmd.ExecutionId(), Status: contract.ReceiptStatusCompleted}
	if reason == "" {
		receipt.CleanProjectBaseline = new(true)
	} else {
		receipt.Status, receipt.Error = contract.ReceiptStatusFailed, &reason
	}
	return e.inTx(func() error {
		if err := queueTo(e.ex, contract.RouteReceipts, receipt); err != nil {
			return err
		}
		_, err := e.ex.Exec("UPDATE commands SET terminal=1 WHERE id=?", cmd.Id())
		return err
	})
}

type hostCleanupWorkspace struct {
	session, key, execution, kind string
	project                       contract.ProjectContext
}

func (e *executor) cleanHostProject(cmd contract.Command) string {
	p := cmd.HostProjectCleanup.Payload
	if !checkoutProjectID.MatchString(p.ProjectId) {
		return "host-project-cleanup-invalid-project"
	}
	rows, err := e.db.QueryContext(e.baseCtx(), `SELECT body, terminal, script_staging_held FROM commands
		WHERE id<>? AND coalesce(json_extract(body,'$.payload.projectId'),json_extract(body,'$.payload.project.id'))=?
		ORDER BY rowid DESC`, cmd.Id(), p.ProjectId)
	if err != nil {
		return "host-project-cleanup-journal-unverified"
	}
	defer rows.Close()
	workspaces := map[string]hostCleanupWorkspace{}
	var runTemps []string
	for rows.Next() {
		var body []byte
		var terminal, held int
		if err := rows.Scan(&body, &terminal, &held); err != nil {
			return "host-project-cleanup-journal-unverified"
		}
		if terminal == 0 || held != 0 {
			return "host-project-cleanup-active-command"
		}
		var command struct {
			Kind, SessionId, ExecutionId string
			Payload                      struct {
				WorkspaceKey string
				Project      json.RawMessage
			}
		}
		if json.Unmarshal(body, &command) != nil || !inventorySessionID.MatchString(command.ExecutionId) {
			return "host-project-cleanup-journal-unverified"
		}
		if command.Kind == "start" || command.Kind == "script" {
			runTemps = append(runTemps, runTempDir(e.root, command.ExecutionId))
		}
		if command.Kind != "start" && command.Kind != "script" {
			continue
		}
		if command.SessionId == "" && command.Kind == "script" {
			command.SessionId = command.ExecutionId
		}
		if !inventorySessionID.MatchString(command.SessionId) {
			continue
		}
		dir := e.commandDir(command.SessionId, command.Payload.WorkspaceKey)
		if _, seen := workspaces[dir]; !seen {
			project, err := projectContext(command.Payload.Project)
			if err != nil {
				return "host-project-cleanup-workspace-context-unverified"
			}
			workspaces[dir] = hostCleanupWorkspace{command.SessionId, command.Payload.WorkspaceKey, command.ExecutionId, command.Kind, project}
		}
	}
	if err := rows.Err(); err != nil {
		return "host-project-cleanup-journal-unverified"
	}
	rows.Close()
	ledger := cleanupLedger{}
	defer func() { ledger.record("host-project-cleanup") }()
	for dir, workspace := range workspaces {
		if !exists(dir) {
			continue
		}
		if !e.ownsWorkspaceDirectory(dir) || e.sessionCleanupBlock(workspace.session) != "" {
			return "host-project-cleanup-workspace-busy-or-unverified"
		}
		if e.cleanProjectWorkspace(dir, workspace) != nil {
			return "host-project-cleanup-workspace-has-retained-work"
		}
	}
	for _, path := range runTemps {
		if removeProjectOwnedDirectory(e.root, path, &ledger) != nil {
			return "host-project-cleanup-run-temp-unverified"
		}
	}
	cache := filepath.Join(e.root, "go-cache", sha([]byte(p.ProjectId)))
	if removeProjectOwnedDirectory(e.root, cache, &ledger) != nil {
		return "host-project-cleanup-cache-unverified"
	}
	for _, checkout := range p.CheckoutPaths {
		shared, err := protectedHostCheckout(checkout, p.ProtectedCheckoutPaths)
		if err != nil {
			return "host-project-cleanup-shared-checkout-unverified"
		}
		if shared {
			continue
		}
		if err := e.cleanOwnedBaseCheckout(checkout, p.ProjectId, cmd.ExecutionId(), &ledger); err != nil {
			return "host-project-cleanup-base-checkout-unverified"
		}
	}
	return ""
}

func protectedHostCheckout(checkout string, paths []string) (bool, error) {
	for _, path := range paths {
		if checkout == path {
			return true, nil
		}
	}
	target, err := canon(checkout)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	targetInfo, err := os.Stat(target)
	if err != nil {
		return false, err
	}
	for _, path := range paths {
		other, err := canon(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		info, err := os.Stat(other)
		if err != nil {
			return false, err
		}
		if os.SameFile(targetInfo, info) {
			return true, nil
		}
		if runtime.GOOS == "darwin" {
			other, target = strings.ToLower(other), strings.ToLower(target)
		}
		if under(other, target) || under(target, other) {
			return true, nil
		}
	}
	return false, nil
}

func (e *executor) cleanProjectWorkspace(dir string, workspace hostCleanupWorkspace) error {
	w := filepath.Join(dir, "worktree")
	branch := contract.SessionBranch(workspace.project, workspaceSession(workspace.session, workspace.key))
	if marker, err := readDehydratedWorktree(dir); err != nil || marker != nil {
		return errors.New("workspace has a retained snapshot")
	}
	_, workErr := os.Lstat(w)
	_, sourceErr := os.Lstat(privateGitSourcePath(w))
	private := privateGitPathExists(dir)
	if errors.Is(workErr, os.ErrNotExist) && !private && errors.Is(sourceErr, os.ErrNotExist) {
		if hasWorktree(dir) && filepath.Base(filepath.Dir(dir)) == "workspaces" {
			return errors.New("workspace has a retained worktree")
		}
		return nil
	}
	// Keep the journal's original project attribution and reject a reused
	// direct workspace whose working area is now owned by another project.
	var latest string
	if err := e.db.QueryRowContext(e.baseCtx(), `SELECT coalesce(json_extract(body,'$.executionId'),'') FROM commands
		WHERE coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId'))=?
		AND json_extract(body,'$.kind') IN ('start','script')
		AND coalesce(json_extract(body,'$.payload.workspaceKey'),'')=?
		ORDER BY rowid DESC LIMIT 1`, workspace.session, workspace.key).Scan(&latest); err != nil || latest != workspace.execution {
		return errors.New("workspace owner changed")
	}
	if errors.Is(workErr, os.ErrNotExist) {
		if private {
			return e.cleanReleasedPrivateGit(dir, w, branch, workspace)
		}
		top, _ := repoPath(nil, workspace.project, e.host)
		top, err := canon(top)
		if err != nil || verifyPrivateGitSource(w, top) != nil {
			return errors.New("workspace has unfinished private Git cleanup")
		}
		if err := os.Remove(privateGitSourcePath(w)); err != nil {
			return err
		}
		return cleanupWorkspaceFiles(dir, false)
	}
	common, err := teardownGit(w, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || !filepath.IsAbs(common) {
		return errors.New("workspace has an unverified Git registration")
	}
	worktreeRepo, top := filepath.Dir(common), filepath.Dir(common)
	if private {
		var err error
		worktreeRepo, err = privateWorktreeGit(w)
		if err != nil {
			return err
		}
		top, _ = repoPath(nil, workspace.project, e.host)
		if top, err = canon(top); err != nil || verifyPrivateGitSource(w, top) != nil ||
			privateGitHasAdditionalWork(w, top, "refs/heads/"+branch, "refs/fleet-kept/"+workspaceSession(workspace.session, workspace.key), false) {
			return errors.New("private workspace has unverified data")
		}
	} else if filepath.Base(common) != ".git" {
		return errors.New("workspace Git ownership is unverified")
	}
	roots := projectRootsFor(workspace.project, e.host)
	if overlaps(top, e.forbidden()) || !withinProjectRoots(top, roots) || !ownsTeardownWorktree(worktreeRepo, w) {
		return errors.New("workspace Git ownership is unverified")
	}
	if err := projectCleanupTreeIsClean(w); err != nil {
		return err
	}
	ref, err := worktreeHeadRef(w)
	if err != nil || ref != "refs/heads/"+branch && !(workspace.kind == "script" && ref == "") {
		return errors.New("worktree branch ownership is unverified")
	}
	ahead, err := teardownGit(w, "rev-list", "-n", "1", "HEAD", "--not", "--remotes=origin")
	if err != nil || ahead != "" {
		return errors.New("workspace has unpublished commits")
	}
	if err := hardenedGit("-C", worktreeRepo, "worktree", "remove", "--force", "--", w).Run(); err != nil {
		return err
	}
	if _, err := os.Lstat(w); !errors.Is(err, os.ErrNotExist) {
		return errors.New("workspace absence is unverified")
	}
	if private {
		ledger := cleanupLedger{}
		defer ledger.record("host-project-cleanup")
		if err := removeProjectOwnedDirectory(dir, worktreeRepo, &ledger); err != nil {
			return err
		}
		if err := os.Remove(privateGitSourcePath(w)); err != nil {
			return err
		}
	}
	// Keep the local branch in any shared checkout. The base check below
	// independently verifies publication before removing a Fleet-owned clone.
	return cleanupWorkspaceFiles(dir, false)
}

func projectCleanupTreeIsClean(w string) error {
	entries, err := ordinaryTrackedEntries(w)
	if err != nil {
		return err
	}
	status, err := hardenedGit("-C", w, "status", "--porcelain=v1", "--untracked-files=all", "-z", "--ignored=matching").Output()
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(string(status), "\x00") {
		if entry == "" {
			continue
		}
		if !strings.HasPrefix(entry, "!! ") || !slices.Contains(rebuildable, filepath.Base(entry[3:])) {
			return errors.New("working tree has retained files")
		}
	}
	root, err := os.OpenRoot(w)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, entry := range entries {
		raw, err := matchesRawTrackedBlob(root, entry.path, entry.mode, entry.oid)
		if err != nil {
			return err
		}
		if !raw {
			converted, err := matchesCheckoutConversion(w, root, entry)
			if err != nil || !converted {
				return errors.New("working tree has retained files")
			}
		}
	}
	return nil
}

// A clean conversion can discard edits (for example inside an ident
// expansion). Compare with the checkout conversion, which produces the
// expected working bytes. Arbitrary external filters cannot prove this.
func matchesCheckoutConversion(w string, root *os.Root, entry trackedBlob) (bool, error) {
	info, err := root.Lstat(entry.path)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || entry.mode == "120000" ||
		(info.Mode().Perm()&0100 != 0) != (entry.mode == "100755") {
		return false, nil
	}
	attr, err := hardenedGit("-C", w, "check-attr", "-z", "filter", "--", entry.path).Output()
	if err != nil {
		return false, err
	}
	fields := bytes.Split(attr, []byte{0})
	if len(fields) != 4 || string(fields[2]) != "unspecified" && string(fields[2]) != "unset" {
		return false, nil
	}
	expected := sha256.New()
	// check-attr prints the same values for the built-in attribute states
	// and drivers with those names. Disable both possible external drivers
	// before asking Git to apply the built-in checkout conversions.
	cmd := hardenedGit("-C", w,
		"-c", "filter.unset.process=", "-c", "filter.unset.smudge=", "-c", "filter.unset.required=false",
		"-c", "filter.unspecified.process=", "-c", "filter.unspecified.smudge=", "-c", "filter.unspecified.required=false",
		"cat-file", "--filters", "--path="+entry.path, entry.oid)
	cmd.Stdout = expected
	if err := cmd.Run(); err != nil {
		return false, err
	}
	file, err := root.Open(entry.path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	actual := sha256.New()
	if _, err := io.Copy(actual, file); err != nil {
		return false, err
	}
	return bytes.Equal(actual.Sum(nil), expected.Sum(nil)), nil
}

func (e *executor) cleanReleasedPrivateGit(dir, w, branch string, workspace hostCleanupWorkspace) error {
	repo := filepath.Join(dir, privateGitName)
	top, _ := repoPath(nil, workspace.project, e.host)
	top, err := canon(top)
	if err != nil || overlaps(top, e.forbidden()) || !withinProjectRoots(top, projectRootsFor(workspace.project, e.host)) ||
		verifyPrivateGitSource(w, top) != nil || !realDirectory(repo) || verifyPrivateGitConfig(repo) != nil {
		return errors.New("released private repository ownership is unverified")
	}
	locations, err := teardownGit(repo, "worktree", "list", "--porcelain")
	if err != nil || locations != "worktree "+repo+"\nbare" {
		return errors.New("released private repository still has a worktree")
	}
	// All local refs, including the session branch and bare HEAD, must be
	// reachable through the repository's own published history.
	unpublished, err := teardownGit(repo, "rev-list", "-n", "1", "HEAD", "--all", "--not", "--remotes=origin")
	if err != nil || unpublished != "" {
		return errors.New("released private repository has unpublished commits")
	}
	refs, err := teardownGit(repo, "for-each-ref", "--format=%(refname)", "refs/fleet-kept", "refs/stash", "refs/notes")
	if err != nil || refs != "" || privateGitHasAdditionalWork(repo, top, "refs/heads/"+branch, "", false) {
		return errors.New("released private repository has retained refs")
	}
	ledger := cleanupLedger{}
	defer ledger.record("host-project-cleanup")
	if err := removeProjectOwnedDirectory(dir, repo, &ledger); err != nil {
		return err
	}
	if err := os.Remove(privateGitSourcePath(w)); err != nil {
		return err
	}
	return cleanupWorkspaceFiles(dir, false)
}

func removeProjectOwnedDirectory(root, path string, ledger *cleanupLedger) error {
	var err error
	root, err = canon(root)
	if err != nil || !under(path, root) || root == path {
		return errors.New("cleanup path outside executor root")
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !st.IsDir() || owner(st) != os.Geteuid() {
		return errors.New("cleanup path ownership is unverified")
	}
	if real, err := canon(path); err != nil || real != path {
		return errors.New("cleanup path is redirected")
	}
	if err := ledger.removeDir(path); err != nil {
		return err
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("cleanup path absence is unverified")
	}
	return nil
}

func (e *executor) cleanOwnedBaseCheckout(checkout, project, execution string, ledger *cleanupLedger) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	home, err = canon(home)
	if err != nil {
		return err
	}
	standard := filepath.Join(projectCheckoutRoot(home), project)
	// Other bindings are outside Fleet's clone installation directory.
	// Only the standard path can be a Fleet-owned base checkout.
	if checkout != standard {
		real, err := canon(checkout)
		if errors.Is(err, os.ErrNotExist) || err == nil && real != standard && (runtime.GOOS != "darwin" || !strings.EqualFold(real, standard)) {
			return nil
		}
		return errors.New("checkout aliases the standard project path")
	}
	parent := filepath.Dir(standard)
	if actual, err := canon(parent); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil || actual != parent {
		return errors.New("standard project root is unverified")
	}
	st, err := os.Lstat(checkout)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !st.IsDir() {
		return errors.New("checkout path unverified")
	}
	if real, err := canon(checkout); err != nil || real != checkout || !realDirectory(filepath.Join(checkout, ".git")) {
		return errors.New("standard checkout is redirected or its Git directory is unverified")
	}
	markerPath := filepath.Join(checkout, ".git", checkoutOwnershipFile)
	raw, err := readRegular(markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("standard checkout has no Fleet ownership proof")
	}
	var marker checkoutOwnership
	id := st.Sys().(*syscall.Stat_t)
	if err != nil || json.Unmarshal([]byte(raw), &marker) != nil || marker.Project != project ||
		marker.Device != uint64(id.Dev) || marker.Inode != uint64(id.Ino) {
		return errors.New("checkout ownership marker is unverified")
	}
	var body []byte
	err = e.db.QueryRowContext(e.baseCtx(), "SELECT body FROM commands WHERE id=? AND terminal=1", marker.Command).Scan(&body)
	if err != nil {
		return err
	}
	var original contract.Command
	if json.Unmarshal(body, &original) != nil || original.PrepareCheckout == nil ||
		original.PrepareCheckout.Payload.ProjectId != project || existingCheckout(checkout, original.PrepareCheckout.Payload.Repo, e.forbidden()) != "" {
		return errors.New("checkout ownership differs from its preparation")
	}
	locations, err := teardownGit(checkout, "worktree", "list", "--porcelain")
	if err != nil || strings.Count(locations, "worktree ") != 1 || !strings.HasPrefix(locations, "worktree "+checkout+"\n") {
		return errors.New("checkout has registered worktrees")
	}
	if err := projectCleanupTreeIsClean(checkout); err != nil {
		return err
	}
	if err := cleanFleetBaseRefs(checkout, original.PrepareCheckout.Payload.Repo, gitReadsFor(contract.ProjectContext{}, project, execution)); err != nil {
		return err
	}
	return removeProjectOwnedDirectory(parent, checkout, ledger)
}

func cleanFleetBaseRefs(checkout string, repo contract.ProjectRepo, project contract.ProjectContext) error {
	// Confirm ordinary refs against the remote immediately before removal.
	// Hidden refs, notes, stashes and any other local-only data keep the clone.
	access, err := gitEnv(project, &repo, connectionsDir())
	if err != nil {
		return err
	}
	if repo.Connection == nil {
		access = append(access, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	cmd := cleanCmd("git", "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
		"--git-dir=/dev/null", "ls-remote", "--refs", "--", str0(repo.Remote))
	gitApply(cmd.Cmd, access)
	raw, err := boundedOutput(cmd.Cmd, probeWait)
	if err != nil {
		return err
	}
	remote := map[string]string{}
	for row := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if head, ref, ok := strings.Cut(row, "\t"); ok {
			remote[ref] = head
		}
	}
	local, err := teardownGit(checkout, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return err
	}
	head, err := teardownGit(checkout, "symbolic-ref", "HEAD")
	if err != nil || !strings.HasPrefix(head, "refs/heads/") {
		return errors.New("checkout does not have a verified branch head")
	}
	for row := range strings.SplitSeq(local, "\n") {
		oid, ref, ok := strings.Cut(row, " ")
		if !ok {
			return errors.New("checkout refs are unverified")
		}
		if strings.HasPrefix(ref, "refs/remotes/origin/") {
			continue
		}
		if (!strings.HasPrefix(ref, "refs/heads/") && !strings.HasPrefix(ref, "refs/tags/")) || remote[ref] != oid {
			return errors.New("checkout has local-only refs")
		}
	}
	return nil
}
