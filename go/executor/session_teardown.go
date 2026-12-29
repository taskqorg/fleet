package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"fleet/contract"
	"fleet/obs"
	"golang.org/x/sys/unix"
)

func (e *executor) teardownSession(cmd contract.Command, cid, session string) (result contract.Teardown) {
	if cmd.Teardown == nil || cmd.Teardown.Payload == nil {
		return refusedTeardown("cleanup-context-unknown")
	}
	p := cmd.Teardown.Payload
	dehydrate := p.Dehydrate != nil && *p.Dehydrate
	if dehydrate {
		e.cleanupMu.Lock()
		defer e.cleanupMu.Unlock()
	}
	probeOutput := false
	if e.url != "" && projectPersonal(p.Project) {
		dir := e.commandDir(session, workspaceKey(cmd))
		defer func() { e.recordPersonalTeardown(cmd, dir, result, probeOutput) }()
	}
	if p.RetentionTeardown == nil || !*p.RetentionTeardown {
		return refusedTeardown("legacy-teardown-unverified")
	}
	if block := e.sessionCleanupBlockExcept(session, cid); block != "" {
		return refusedTeardown(string(block))
	}
	key := workspaceKey(cmd)
	dir := e.commandDir(session, key)
	w := filepath.Join(dir, "worktree")
	defer func() {
		if str0(result.Reason) == "worktree-ownership-unknown" {
			result.Evidence = new(worktreeEvidence(w))
		}
	}()
	release := p.ReleaseWorkspace != nil && *p.ReleaseWorkspace
	discard := release && p.DiscardSource != nil && *p.DiscardSource
	defer func() { // a worktree of another workspace keeps the session directory, and with it this native session
		if release && str0(result.Reason) == "no-worktree" && exists(dir) {
			result.Detail = new("directory-kept")
		}
	}()
	if p.BotConversation != nil && *p.BotConversation {
		if !e.insideDirs(dir) {
			return refusedTeardown("no-worktree")
		}
		if err := cleanupWorkspaceFiles(dir, true); err != nil {
			return refusedTeardown("teardown-failed")
		}
		return refusedTeardown("bot-retained")
	}
	hasGit := exists(filepath.Join(w, ".git"))
	if exists(dir) && !e.insideDirs(dir) {
		return unownedTeardown("session-directory-outside-roots")
	}
	if !hasGit && (!release || !discard) {
		if release {
			if err := e.releaseSessionDirectory(session, cid); err != nil {
				return refusedTeardown("workspace-release-unverified")
			}
		} else if e.insideDirs(dir) && !hasWorktree(dir) {
			if err := cleanupWorkspaceFiles(dir, false); err != nil {
				return refusedTeardown("teardown-failed")
			}
		}
		return refusedTeardown("no-worktree")
	}
	project, err := projectContext(p.Project)
	if err != nil {
		return refusedTeardown("cleanup-context-unknown")
	}
	repo, hasRepo := repoPath(typedRaw[*string](p.Rest["workingDirectory"]), project, e.host)
	if !hasRepo {
		return unownedTeardown("checkout-unresolved")
	}
	top, err := teardownGit(repo, "rev-parse", "--show-toplevel")
	allowed := projectRootsFor(project, e.host)
	if err != nil || overlaps(top, e.forbidden()) || !withinProjectRoots(top, allowed) {
		return unownedTeardown("checkout-unreadable-or-outside-roots")
	}
	branch := contract.SessionBranch(project, workspaceSession(session, key))
	detached := p.Branch != nil && !*p.Branch
	if !hasGit {
		if hasWorktree(dir) {
			return unownedTeardown("worktree-without-git-link")
		}
		return e.finishWorkspaceRelease(session, cid, top, branch, detached, discard, refusedTeardown("no-worktree"))
	}
	if privateGitPathExists(dir) {
		if _, err := privateWorktreeGit(w); err != nil {
			return unownedTeardown("private-git-registration")
		}
		common, err := teardownGit(top, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return unownedTeardown("checkout-common-dir-unreadable")
		}
		common, err = canon(common)
		if err != nil || overlaps(common, e.forbidden()) || !withinProjectRoots(common, allowed) {
			return unownedTeardown("checkout-common-dir-outside-roots")
		}
	} else {
		roots, err := nativeGitRoots(top, w)
		if err != nil {
			return unownedTeardown("worktree-git-roots")
		}
		for _, root := range roots {
			path := root.(string)
			if overlaps(path, e.forbidden()) || !withinProjectRoots(path, allowed) {
				return unownedTeardown("worktree-git-roots-outside-project")
			}
		}
	}
	if !detached {
		ref, err := worktreeHeadRef(w)
		if err != nil {
			return refusedTeardown("worktree-branch-probe-failed")
		}
		if ref != "refs/heads/"+branch {
			return refusedTeardown("worktree-branch-mismatch")
		}
	}

	var proof []contract.TeardownOutput
	if p.OutputsStored != nil && *p.OutputsStored {
		proof = p.OutputProof
	}
	if dehydrate {
		if !inventorySessionID.MatchString(session) || !hasGit || !e.ownsWorkspaceDirectory(dir) {
			return refusedTeardown("dehydrate-workspace-unverified")
		}
		// Every launch makes output/. Empty folders go; any file in it outside Git keeps the worktree.
		if removeRetainedOutput(w, nil) != nil {
			return refusedTeardown("dehydrate-output-kept")
		}
		return dehydrateWorkspace(dir, w, top, workspaceSession(session, key), project, detached, func(mark dehydratedWorktree) error {
			_, err := e.db.ExecContext(e.baseCtx(), `INSERT INTO dehydrated_workspaces(session,workspace,repo,snapshot) VALUES(?,?,?,?)
				ON CONFLICT(session,workspace) DO UPDATE SET repo=excluded.repo,snapshot=excluded.snapshot`, session, key, mark.Repo, mark.Commit)
			return err
		})
	}
	probeOutput = true
	data := teardownWith(dir, workspaceSession(session, key), top, project, teardownOptions{
		deleteBranch: p.DeleteBranch != nil && *p.DeleteBranch,
		detached:     detached,
		release:      release, keepBranch: p.KeepBranch != nil && *p.KeepBranch, discardSource: discard,
		preserveSource: p.PreserveSource != nil && *p.PreserveSource, outputProof: proof, mergedHead: str0(p.MergedHead), refSession: session,
	})
	if str0(data.Reason) == "unpushed" {
		data.MergedHead = p.MergedHead
	}
	if data.Removed {
		if release {
			return e.finishWorkspaceRelease(session, cid, top, branch, detached, discard, data)
		}
		if cleanupWorkspaceFiles(dir, false) != nil {
			data.Reason = new("teardown-failed")
		}
	}
	return data
}

// A cancellation can retry after worktree removal and delete only the refs
// named by the original workspace. Git's branch command protects other worktrees.
func (e *executor) finishWorkspaceRelease(session, command, repo, branch string, detached, discard bool, result contract.Teardown) contract.Teardown {
	if discard {
		if !detached {
			ref := "refs/heads/" + branch
			_, err := teardownGit(repo, "show-ref", "--verify", "--quiet", ref)
			var exit *exec.ExitError
			if err == nil {
				_, err = teardownGit(repo, "branch", "-D", "--", branch)
			} else if errors.As(err, &exit) && exit.ExitCode() == 1 {
				err = nil // already absent
			}
			if err != nil {
				result.Reason = new("branch-release-failed")
				return result
			}
			result.BranchDeleted = new(true)
		}
		if _, err := teardownGit(repo, "update-ref", "-d", "refs/fleet-kept/"+session); err != nil {
			result.Reason = new("branch-release-failed")
			return result
		}
	}
	if err := e.releaseSessionDirectory(session, command); err != nil {
		result.Reason = new("workspace-release-unverified")
	}
	return result
}

func (e *executor) releaseSessionDirectory(session, command string) error {
	dir := e.sessionDir(session)
	gone := filepath.Join(filepath.Dir(dir), ".sweep-"+session)
	e.cleanupMu.Lock()
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) || err == nil && hasWorktree(dir) {
		e.cleanupMu.Unlock()
		return nil
	}
	if err != nil || !e.insideDirs(dir) {
		e.cleanupMu.Unlock()
		return errors.New("session directory ownership is unknown")
	}
	if _, protected := recent(dir, info, 2); protected || e.sessionCleanupBlockExcept(session, command) != "" {
		e.cleanupMu.Unlock()
		return errors.New("session directory is protected")
	}
	if err = e.proveSessionOutputs(dir, session); err == nil {
		err = e.baseCtx().Err()
	}
	if err == nil {
		if reason := quarantineSweepDir(dir, info, gone); reason != "" {
			err = errors.New(reason)
		}
	}
	e.cleanupMu.Unlock()
	if err != nil {
		return err
	}
	var ledger cleanupLedger
	if err := ledger.removeDir(gone); err != nil {
		return err
	}
	ledger.record("teardown")
	return nil
}

// Git exits 1 for a detached HEAD and reports probe errors separately.
func worktreeHeadRef(worktree string) (string, error) {
	ref, err := teardownGit(worktree, "symbolic-ref", "--quiet", "HEAD")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil
	}
	return ref, err
}

func withinProjectRoots(path string, roots []string) bool {
	for _, root := range roots {
		if under(path, root) {
			return true
		}
	}
	return false
}

var sessionLogSuffixes = []string{".stderr", ".native.jsonl", ".protocol-out.jsonl", ".mcp"}

func cleanupWorkspaceFiles(dir string, bot bool) error {
	var freed cleanupLedger
	defer func() { freed.record("teardown") }()
	drop := func(category, path string) error {
		size := treeSize(path)
		err := removeTree(path)
		if err == nil && size > 0 {
			freed.freed(category, size)
		}
		return err
	}
	err := drop("build", filepath.Join(dir, "go-cache"))
	if bot {
		if egm := filepath.Join(dir, ".egm"); realDirectory(egm) {
			err = errors.Join(err, drop("session", filepath.Join(egm, "connected")))
		}
		w := filepath.Join(dir, "worktree")
		// Deleting beneath a symlinked worktree or .egm could touch another
		// session or the owner checkout. Only walk real directories here.
		egm := filepath.Join(w, ".egm")
		if realDirectory(w) && realDirectory(egm) {
			err = errors.Join(err, drop("session", filepath.Join(egm, "connected")))
		}
	} else {
		err = errors.Join(err, drop("session", filepath.Join(dir, "input")))
	}
	entries, readErr := os.ReadDir(dir)
	for _, entry := range entries {
		if isSessionLog(entry.Name()) {
			err = errors.Join(err, drop("session", filepath.Join(dir, entry.Name())))
		}
	}
	return errors.Join(err, readErr)
}

func realDirectory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

func isSessionLog(name string) bool {
	for _, suffix := range sessionLogSuffixes {
		if id, ok := strings.CutSuffix(name, suffix); ok && inventorySessionID.MatchString(id) {
			return true
		}
	}
	return false
}

const runStderrTailBytes = 1_000_000

func (e *executor) compactRunLogs(dir, execution string) {
	if !e.insideDirs(dir) {
		return
	}
	size := func() (n int64) {
		for _, suffix := range []string{".native.jsonl", ".protocol-out.jsonl", ".stderr"} {
			n += treeSize(filepath.Join(dir, execution+suffix))
		}
		return n
	}
	before := size()
	defer func() { cleanupLedger{bytes: before - size()}.record("confirmed-run-logs") }()
	err := removeIfPresent(filepath.Join(dir, execution+".native.jsonl"))
	err = errors.Join(err, removeIfPresent(filepath.Join(dir, execution+".protocol-out.jsonl")))
	err = errors.Join(err, retainStderrTail(dir, execution+".stderr"))
	if err != nil {
		_, span := obs.Start(e.baseCtx(), "host.cleanup", obs.KindCheck)
		span.Set("fleet.cleanup.trigger", "confirmed-run-logs")
		span.End(fmt.Errorf("run log cleanup failed"))
	}
}

func removeIfPresent(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func retainStderrTail(dir, name string) error {
	path := filepath.Join(dir, name)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("run stderr is unreadable")
	}
	if info.Size() <= runStderrTailBytes {
		return nil
	}
	tmp, err := os.CreateTemp(dir, ".stderr-tail-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.CopyN(tmp, io.NewSectionReader(file, info.Size()-runStderrTailBytes, runStderrTailBytes), runStderrTailBytes)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// The journal's successful artifact replies bind the exact bytes spooled for
// a run. A legacy reply without a digest leaves its local output protected.
func (e *executor) proveSessionOutputs(path, session string) error {
	dirs, err := sessionWorkspaceDirs(path)
	if err != nil {
		return err
	}
	var proof []contract.TeardownOutput
	loaded := false
	for _, dir := range dirs {
		if err := e.baseCtx().Err(); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(dir, "output")); os.IsNotExist(err) {
			continue
		}
		if !loaded {
			proof, err = e.journaledOutputProof(session)
			if err != nil {
				return err
			}
			loaded = true
		}
		if err := verifyOutputFiles(dir, proof); err != nil {
			return err
		}
	}
	return nil
}

func sessionWorkspaceDirs(path string) ([]string, error) {
	dirs := []string{path}
	workspaceRoot := filepath.Join(path, "workspaces")
	if info, err := os.Lstat(workspaceRoot); err == nil && !info.IsDir() {
		return nil, errors.New("workspace root is not a real directory")
	}
	workspaces, err := os.ReadDir(workspaceRoot)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, entry := range workspaces {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(path, "workspaces", entry.Name()))
		}
	}
	return dirs, nil
}

func sessionBotStatus(ctx context.Context, db *sql.DB, session string) (bot, known bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT coalesce(max(json_extract(body,'$.payload.botConversation')),0),
        count(json_extract(body,'$.payload.botConversation')) > 0 FROM commands
        WHERE coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId')) = ?
          AND json_type(body,'$.payload.botConversation') IN ('true','false')
          AND rowid > coalesce((SELECT max(rowid) FROM commands
            WHERE coalesce(nullif(json_extract(body,'$.sessionId'),''),json_extract(body,'$.executionId')) = ?
              AND json_extract(body,'$.payload.releaseWorkspace') = 1), 0)`, session, session).Scan(&bot, &known)
	return
}

func (e *executor) journaledOutputProof(session string) ([]contract.TeardownOutput, error) {
	if e.cleanupDB == nil {
		return nil, errors.New("cleanup journal reader unavailable")
	}
	rows, err := e.cleanupDB.QueryContext(e.baseCtx(), `SELECT json_extract(t.body,'$.name'), json_extract(t.body,'$.size'),
		json_extract(t.body,'$.sha256')
		FROM transfers t
		WHERE t.kind='upload' AND t.state='done' AND json_extract(t.response,'$.state')='stored'
		  AND length(json_extract(t.body,'$.sha256')) = 64
		  AND json_extract(t.body,'$.executionId') IN (
		    SELECT json_extract(c.body,'$.executionId') FROM commands c
		    WHERE coalesce(nullif(json_extract(c.body,'$.sessionId'),''),json_extract(c.body,'$.executionId'))=?
		  )`, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var proof []contract.TeardownOutput
	for rows.Next() {
		var p contract.TeardownOutput
		if err := rows.Scan(&p.Name, &p.Size, &p.Sha256); err != nil {
			return nil, err
		}
		proof = append(proof, p)
	}
	return proof, rows.Err()
}
