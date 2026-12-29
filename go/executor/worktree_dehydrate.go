package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"fleet/contract"
)

const dehydratedWorktreeFile = "worktree.fleet-dehydrated"

type dehydratedWorktree struct {
	Repo      string `json:"repo"`
	Commit    string `json:"commit"`
	Restoring bool   `json:"restoring,omitempty"`
}

func readDehydratedWorktree(dir string) (*dehydratedWorktree, error) {
	content, err := readRegular(filepath.Join(dir, dehydratedWorktreeFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var marker dehydratedWorktree
	if err != nil || json.Unmarshal([]byte(content), &marker) != nil || !filepath.IsAbs(marker.Repo) ||
		(len(marker.Commit) != 40 && len(marker.Commit) != 64) || !isHex(marker.Commit) {
		return nil, errors.New("dehydrated worktree marker could not be verified")
	}
	return &marker, nil
}

func (e *executor) ownsWorkspaceDirectory(dir string) bool {
	real, err := canon(dir)
	return err == nil && real == dir && e.insideDirs(dir)
}

func dehydrateWorkspace(dir, w, top, session string, project contract.ProjectContext, detached bool, remember func(dehydratedWorktree) error) contract.Teardown {
	worktreeRepo := top
	ref := "refs/fleet-kept/" + session
	private := privateGitPathExists(dir)
	branch := "refs/heads/" + contract.SessionBranch(project, session)
	path := filepath.Join(dir, dehydratedWorktreeFile)
	// A marker beside a whole folder is of a removal that never began. A folder still being restored waits for its launch.
	if marker, err := readDehydratedWorktree(dir); err != nil || marker != nil && (marker.Restoring || os.Remove(path) != nil) {
		return refusedTeardown("dehydrate-marker-unverified")
	}
	if private {
		var err error
		worktreeRepo, err = privateWorktreeGit(w)
		if err != nil || verifyPrivateGitSource(w, top) != nil ||
			privateGitHasAdditionalWork(w, top, branch, ref, false) {
			return refusedTeardown("dehydrate-private-source-unverified")
		}
	}
	if !ownsTeardownWorktree(worktreeRepo, w) {
		return unownedTeardown("dehydrate-ownership-unverified")
	}
	// An unfinished Git operation carries work in its registration as well as its trees.
	for _, name := range []string{"rebase-apply", "rebase-merge", "sequencer", "BISECT_LOG", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		path, err := teardownGit(w, "rev-parse", "--path-format=absolute", "--git-path", name)
		if err != nil {
			return refusedTeardown("dehydrate-git-state-unverified")
		}
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return refusedTeardown("dehydrate-git-operation-in-progress")
		}
	}
	// Only exclude Fleet-created links that still resolve to their original target.
	var ignores []string
	if wt := project.Worktree; wt != nil {
		for _, links := range [][]json.RawMessage{wt.LinkPaths, wt.SharedDirectories} {
			for _, rel := range stringsOf(links) {
				if !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
					continue
				}
				if path, err := os.Readlink(filepath.Join(w, rel)); err == nil && path == filepath.Join(top, rel) {
					ignores = append(ignores, ":(exclude,literal)"+rel)
				}
			}
		}
	}
	ignored := append([]string{"-C", w, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory", "--", "."}, ignores...)
	ignoredPaths, err := hardenedGit(ignored...).Output()
	if err != nil {
		return refusedTeardown("dehydrate-ignored-files-unverified")
	}
	for entry := range bytes.SplitSeq(ignoredPaths, []byte{0}) {
		if len(entry) > 0 && !slices.Contains(rebuildable, filepath.Base(string(entry))) {
			return refusedTeardown("dehydrate-ignored-files")
		}
	}
	status := append([]string{"-C", w, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--", "."}, ignores...)
	dirty, err := dehydrateStatus(w, status)
	if err != nil {
		return refusedTeardown("source-unverified")
	}
	if private {
		_, ownerErr := teardownGit(top, "rev-parse", "--verify", "--quiet", ref)
		_, localErr := teardownGit(worktreeRepo, "rev-parse", "--verify", "--quiet", ref)
		if ownerErr == nil && localErr != nil && retainPrivateGitRef(worktreeRepo, top, ref) != nil {
			return refusedTeardown("source-unverified")
		}
	}
	kept, err := keepWorktreeSource(dir, w, session, dirty)
	if err != nil || kept != ref {
		return refusedTeardown("source-unverified")
	}
	if private && (retainPrivateGitRef(top, worktreeRepo, kept) != nil || !detached && retainPrivateGitRef(top, worktreeRepo, branch) != nil) {
		return refusedTeardown("source-unverified")
	}
	commit, err := teardownGit(top, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return refusedTeardown("source-unverified")
	}
	// The marker must survive interruption after Git removes the worktree.
	marker := dehydratedWorktree{Repo: top, Commit: commit}
	if err := writeDehydratedMarker(dir, path, marker); err != nil {
		return refusedTeardown("dehydrate-marker-unverified")
	}
	// A second status read also detects changes since the snapshot. The local
	// executor holds the cleanup lock, and admission is fenced by the command.
	again, err := dehydrateStatus(w, status)
	head, tree, staged, verifyErr := captureWorktreeTrees(dir, w, again)
	verified, readErr := teardownGit(top, "rev-parse", ref+"^1", ref+"^{tree}", ref+"^2^{tree}")
	if err != nil || verifyErr != nil || readErr != nil || !bytes.Equal(dirty, again) ||
		verified != strings.Join([]string{head, tree, staged}, "\n") {
		_ = os.Remove(path)
		return refusedTeardown("dehydrate-worktree-changed")
	}
	if err := remember(marker); err != nil {
		_ = os.Remove(path)
		return refusedTeardown("dehydrate-journal-unverified")
	}
	if clearDehydratedWorktree(dir, w, top) != nil {
		return refusedTeardown("worktree-remove-failed")
	}
	return contract.Teardown{Removed: true, KeptRef: &ref, Dehydrated: new(true)}
}

// clearDehydratedWorktree removes a worktree that its marker's snapshot holds. The rename takes the folder away in one
// step, so a crash leaves a whole folder or none; the next launch repeats the rest.
func clearDehydratedWorktree(dir, w, top string) error {
	var ledger cleanupLedger
	defer func() { ledger.record("dehydrate") }()
	left, _ := filepath.Glob(filepath.Join(dir, ".sweep-worktree-*")) // of a crash during an earlier removal
	for _, old := range left {
		_ = ledger.removeDir(old)
	}
	gone, err := os.MkdirTemp(dir, ".sweep-worktree-")
	if err != nil {
		return err
	}
	if err := os.Rename(w, filepath.Join(gone, "worktree")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(err, os.Remove(gone))
	}
	if privateGitPathExists(dir) {
		if err := ledger.removeDir(filepath.Join(dir, privateGitName)); err != nil {
			return err
		}
	} else {
		// Twice, because an interrupted "worktree add" leaves its lock. A registration that stays refuses the next launch.
		_ = hardenedGit("-C", top, "worktree", "remove", "--force", "--force", "--", w).Run()
	}
	if err := os.Remove(privateGitSourcePath(w)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return ledger.removeDir(gone)
}

func dehydrateStatus(w string, command []string) ([]byte, error) {
	status, err := hardenedGit(command...).Output()
	if err != nil {
		return nil, err
	}
	return appendRawTrackedChanges(w, status)
}

// Git can hide edits through index flags, stat caching or checkout
// conversions. Preserve raw bytes even when status reports the path clean.
func appendRawTrackedChanges(w string, status []byte) ([]byte, error) {
	entries, err := ordinaryTrackedEntries(w)
	if err != nil {
		return nil, err
	}
	changed := map[string]bool{}
	for entry := range bytes.SplitSeq(status, []byte{0}) {
		if len(entry) >= 4 {
			changed[string(entry[3:])] = true
		}
	}
	root, err := os.OpenRoot(w)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, entry := range entries {
		path := entry.path
		if changed[path] {
			continue
		}
		matches, err := matchesRawTrackedBlob(root, path, entry.mode, entry.oid)
		if err != nil {
			return nil, err
		}
		if !matches {
			status = append(status, " M "...)
			status = append(status, path...)
			status = append(status, 0)
		}
	}
	return status, nil
}

type trackedBlob struct{ path, mode, oid string }

func ordinaryTrackedEntries(w string) ([]trackedBlob, error) {
	raw, err := hardenedGit("-C", w, "ls-files", "-v", "--stage", "-z").Output()
	if err != nil {
		return nil, err
	}
	var entries []trackedBlob
	for entry := range bytes.SplitSeq(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, path, ok := strings.Cut(string(entry), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || fields[0] != "H" || fields[3] != "0" ||
			(fields[1] != "100644" && fields[1] != "100755" && fields[1] != "120000") {
			return nil, errors.New("Git index has special flags, entries or submodules")
		}
		entries = append(entries, trackedBlob{path, fields[1], fields[2]})
	}
	return entries, nil
}

func matchesRawTrackedBlob(root *os.Root, path, mode, oid string) (bool, error) {
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var digest hash.Hash
	switch len(oid) {
	case sha1.Size * 2:
		digest = sha1.New()
	case sha256.Size * 2:
		digest = sha256.New()
	default:
		return false, errors.New("unknown Git object format")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(path)
		if err != nil {
			return false, err
		}
		fmt.Fprintf(digest, "blob %d\x00%s", len(target), target)
		return mode == "120000" && hex.EncodeToString(digest.Sum(nil)) == oid, nil
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	file, err := root.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	fmt.Fprintf(digest, "blob %d\x00", info.Size())
	if _, err := io.Copy(digest, file); err != nil {
		return false, err
	}
	fileMode := "100644"
	if info.Mode().Perm()&0100 != 0 {
		fileMode = "100755"
	}
	return mode == fileMode && hex.EncodeToString(digest.Sum(nil)) == oid, nil
}

func writeDehydratedMarker(dir, path string, marker dehydratedWorktree) error {
	file, err := os.CreateTemp(dir, ".dehydrate-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	writeErr := json.NewEncoder(file).Encode(marker)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if marker.Restoring {
		err = os.Rename(file.Name(), path)
	} else {
		// Keep any prior unconsumed snapshot.
		err = os.Link(file.Name(), path)
	}
	if err != nil {
		return err
	}
	folder, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer folder.Close()
	return folder.Sync()
}

func restoreDehydratedWorktree(top, w, session string, marker *dehydratedWorktree, private bool) error {
	ref := "refs/fleet-kept/" + session
	if private {
		privateRepo, err := privateWorktreeGit(w)
		if err != nil || retainPrivateGitRef(privateRepo, top, ref) != nil {
			return errors.New("could not import retained worktree snapshot")
		}
	}
	snapshot, err := teardownGit(w, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil || snapshot != marker.Commit {
		return errors.New("retained worktree snapshot changed")
	}
	// The checkout of the original base uses Git's normal conversions.
	// Snapshot blobs already contain the working bytes. Overlay those
	// directly, then restore the staging area without touching the files.
	if err := restoreDehydratedBytes(w, snapshot); err != nil {
		return err
	}
	staged, err := teardownGit(w, "rev-parse", snapshot+"^2^{tree}")
	if err != nil {
		return err
	}
	if _, err = teardownGit(w, "read-tree", staged); err != nil {
		return err
	}
	if got, err := teardownGit(w, "write-tree"); err != nil || got != staged {
		return errors.New("restored staging area differs from retained worktree")
	}
	return nil
}

func restoreDehydratedBytes(w, snapshot string) error {
	cmd := hardenedGit("-C", w, "diff-tree", "--no-commit-id", "--no-renames", "--name-only", "-z", "-r", snapshot+"^1", snapshot)
	paths, err := cmd.Output()
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(w)
	if err != nil {
		return err
	}
	defer root.Close()
	for path := range strings.SplitSeq(string(paths), "\x00") {
		if path == "" {
			continue
		}
		if !filepath.IsLocal(path) {
			return errors.New("retained worktree path escapes the workspace")
		}
		for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
			if info, err := root.Lstat(dir); err == nil && !info.IsDir() {
				return errors.New("retained worktree path has a redirected parent")
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		entry, err := hardenedGit("-C", w, "ls-tree", "-z", snapshot, "--", ":(literal)"+path).Output()
		if err != nil {
			return err
		}
		st, statErr := root.Lstat(path)
		if len(entry) == 0 && (errors.Is(statErr, os.ErrNotExist) || statErr == nil && st.IsDir()) {
			continue
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		if statErr == nil {
			if err := root.Remove(path); err != nil {
				return err
			}
		}
		if len(entry) == 0 {
			continue
		}
		meta, _, _ := strings.Cut(string(entry), "\t")
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" {
			return errors.New("retained worktree entry is not a Git blob")
		}
		if err := root.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		if err := writeDehydratedBlob(w, root, path, fields[0], fields[2]); err != nil {
			return err
		}
		matches, err := matchesRawTrackedBlob(root, path, fields[0], fields[2])
		if err != nil || !matches {
			return errors.New("restored file differs from retained worktree")
		}
	}
	return nil
}

func writeDehydratedBlob(w string, root *os.Root, path, mode, oid string) error {
	cmd := hardenedGit("-C", w, "cat-file", "blob", oid)
	switch mode {
	case "120000":
		target, err := cmd.Output()
		if err != nil {
			return err
		}
		return root.Symlink(string(target), path)
	case "100644", "100755":
		perm := os.FileMode(0644)
		if mode == "100755" {
			perm = 0755
		}
		file, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err != nil {
			return err
		}
		cmd.Stdout = file
		return errors.Join(cmd.Run(), file.Sync(), file.Close())
	default:
		return errors.New("retained worktree blob has an unsupported mode")
	}
}

type dehydratedSnapshot struct {
	session, key string
	dehydratedWorktree
}

func (e *executor) dehydratedSnapshots() []dehydratedSnapshot {
	rows, err := e.db.QueryContext(e.baseCtx(), "SELECT session,workspace,repo,snapshot FROM dehydrated_workspaces ORDER BY session,workspace")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []dehydratedSnapshot
	for rows.Next() {
		var x dehydratedSnapshot
		if rows.Scan(&x.session, &x.key, &x.Repo, &x.Commit) != nil || !inventorySessionID.MatchString(x.session) {
			return nil
		}
		out = append(out, x)
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

func (e *executor) expireDehydratedSnapshots(candidates []dehydratedSnapshot, expired []string) {
	for _, x := range candidates {
		if slices.Contains(expired, x.session) {
			e.cleanupMu.Lock()
			e.expireDehydratedSnapshot(x)
			e.cleanupMu.Unlock()
		}
	}
}

func (e *executor) expireDehydratedSnapshot(x dehydratedSnapshot) {
	if e.sessionCleanupBlock(x.session) != "" || overlaps(x.Repo, e.forbidden()) {
		return
	}
	var current dehydratedWorktree
	err := e.db.QueryRowContext(e.baseCtx(), "SELECT repo,snapshot FROM dehydrated_workspaces WHERE session=? AND workspace=?", x.session, x.key).
		Scan(&current.Repo, &current.Commit)
	if err != nil || current != x.dehydratedWorktree {
		return
	}
	if top, err := teardownGit(x.Repo, "rev-parse", "--show-toplevel"); err != nil || top != x.Repo {
		return
	}
	dir := e.commandDir(x.session, x.key)
	marker, err := readDehydratedWorktree(dir)
	if err != nil || marker != nil && (!e.ownsWorkspaceDirectory(dir) || marker.Repo != current.Repo ||
		marker.Commit != current.Commit || exists(filepath.Join(dir, "worktree"))) {
		return
	}
	ref := "refs/fleet-kept/" + workspaceSession(x.session, x.key)
	if _, err := teardownGit(x.Repo, "update-ref", "--no-deref", "-d", ref, current.Commit); err != nil {
		// A previous GC could have removed the ref before the journal commit.
		probe := hardenedGit("-C", x.Repo, "show-ref", "--exists", ref).Run()
		var exit *exec.ExitError
		if !errors.As(probe, &exit) || exit.ExitCode() != 2 {
			return
		}
	}
	if marker != nil && os.Remove(filepath.Join(dir, dehydratedWorktreeFile)) != nil {
		return
	}
	_, _ = e.db.ExecContext(e.baseCtx(), "DELETE FROM dehydrated_workspaces WHERE session=? AND workspace=? AND snapshot=?", x.session, x.key, current.Commit)
}
