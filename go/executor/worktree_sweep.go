package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// knownRepository: a checkout Fleet knows and its Git common directory, one per common directory.
type knownRepository struct {
	top, common, base string
	checkouts         []string
}

// Checkouts come from the host configuration and the same journaled project
// environments and working directories used to prepare native and script runs.
func (e *executor) knownRepositories(ctx context.Context) []knownRepository {
	if e.cleanupDB == nil {
		return nil
	}
	rows, err := e.cleanupDB.QueryContext(ctx, `SELECT 1, json_extract(env.value, '$.checkoutPath')
		FROM commands, json_each(body, '$.payload.project.environments') env
		WHERE json_extract(env.value, '$.hostId') = ? AND json_type(env.value, '$.checkoutPath') = 'text'
		UNION SELECT 0, json_extract(body, '$.payload.workingDirectory')
		FROM commands WHERE json_type(body, '$.payload.workingDirectory') = 'text'`, e.host)
	if err != nil {
		return nil
	}
	defer rows.Close()
	roots := projectRoots()
	checkouts := make(map[string]bool)
	for rows.Next() {
		var declared bool
		var path string
		if rows.Scan(&declared, &path) != nil {
			return nil
		}
		if !filepath.IsAbs(path) {
			continue
		}
		path, err := canon(path)
		if err != nil {
			continue
		}
		checkouts[path] = true
		if declared {
			roots = append(roots, path)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	for _, path := range roots {
		checkouts[path] = true
	}
	repos := make([]knownRepository, 0)
	byCommon := make(map[string]int)
	for path := range checkouts {
		if ctx.Err() != nil {
			return nil
		}
		if !withinProjectRoots(path, roots) || overlaps(path, e.forbidden()) {
			continue
		}
		top, err := teardownGit(path, "rev-parse", "--show-toplevel")
		if err != nil || syncAllowed(top, roots, e.forbidden()) == "" {
			continue
		}
		common, err := teardownGit(top, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			continue
		}
		if i, found := byCommon[common]; found {
			repos[i].checkouts = append(repos[i].checkouts, path)
			continue
		}
		base := top
		if filepath.Base(common) == ".git" {
			base = syncAllowed(filepath.Dir(common), roots, e.forbidden())
		}
		byCommon[common] = len(repos)
		repos = append(repos, knownRepository{top: top, common: common, base: base, checkouts: []string{path}})
	}
	return repos
}

func (e *executor) sweepWorktreeRegistrations(sessionRoots []string, repos []knownRepository) cleanupLedger {
	var ledger cleanupLedger
	for _, repo := range repos {
		common := repo.common
		registry := filepath.Join(common, "worktrees")
		if !realDirectory(registry) {
			continue
		}
		entries, err := os.ReadDir(registry)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			admin := filepath.Join(registry, entry.Name())
			gitdir, err := readRegular(filepath.Join(admin, "gitdir"))
			if err != nil || !filepath.IsAbs(gitdir) || filepath.Clean(gitdir) != gitdir || filepath.Base(gitdir) != ".git" {
				continue
			}
			work := filepath.Dir(gitdir)
			session := missingFleetWorktree(sessionRoots, work)
			if session == "" {
				continue
			}
			e.cleanupMu.Lock()
			// A marker's snapshot holds the work, and the next launch drops the registration: a release would move the ref.
			marker, markerErr := readDehydratedWorktree(filepath.Dir(work))
			kept := marker != nil || markerErr != nil || e.sessionCleanupBlock(session) != "" || releaseMissingWorktree(common, admin, work, session) != nil
			e.cleanupMu.Unlock()
			if kept {
				ledger.registrationsKept++
			} else {
				ledger.registrationsReleased++
			}
		}
	}
	return ledger
}

// Match only Fleet workspace layouts. A symlink or an inaccessible ancestor is
// uncertain, even when Lstat on the final component also reports no such file.
func missingFleetWorktree(roots []string, work string) string {
	for _, root := range roots {
		rel, err := filepath.Rel(root, work)
		if err != nil || !filepath.IsLocal(rel) || !realDirectory(root) {
			continue
		}
		parts := strings.Split(rel, string(filepath.Separator))
		session := parts[0]
		if !inventorySessionID.MatchString(session) || filepath.Base(work) != "worktree" {
			continue
		}
		if len(parts) != 2 && (len(parts) != 4 || parts[1] != "workspaces" || len(parts[2]) != 64 || !isHex(parts[2])) {
			continue
		}
		dir := root
		for _, part := range parts {
			dir = filepath.Join(dir, part)
			info, err := os.Lstat(dir)
			if errors.Is(err, os.ErrNotExist) {
				return session
			}
			if err != nil || !info.IsDir() {
				break
			}
		}
	}
	return ""
}

func readRegular(path string) (string, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	raw, err := os.ReadFile(path)
	return strings.TrimSuffix(string(raw), "\n"), err
}

func releaseMissingWorktree(common, admin, work, session string) error {
	git := func(args ...string) (string, error) {
		b, err := hardenedGit(append([]string{"--git-dir=" + admin}, args...)...).Output()
		return strings.TrimSpace(string(b)), err
	}
	// Preserve the original registration bytes. Only recognized metadata
	// may be released, so operation state and per-worktree refs stay live.
	history := make(map[string]bool)
	err := filepath.WalkDir(admin, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == admin {
			return err
		}
		rel, err := filepath.Rel(admin, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case entry.IsDir() && (rel == "logs" || rel == "refs" || strings.HasPrefix(rel, "refs/")):
			return nil
		case !entry.Type().IsRegular():
			return errors.New("unrecognized worktree metadata")
		}
		switch rel {
		case "HEAD", "gitdir", "commondir", "index", "COMMIT_EDITMSG":
			return nil
		case "logs/HEAD", "ORIG_HEAD", "FETCH_HEAD":
			body, err := readRegular(path)
			if err != nil {
				return err
			}
			for _, line := range strings.Split(body, "\n") {
				fields := strings.Fields(line)
				if len(fields) == 0 {
					continue
				}
				n := 1
				if rel == "logs/HEAD" {
					n = 2
				}
				if len(fields) < n {
					return errors.New("unrecognized worktree history")
				}
				for _, oid := range fields[:n] {
					if (len(oid) != 40 && len(oid) != 64) || !isHex(oid) {
						return errors.New("unrecognized worktree history")
					}
					if strings.Trim(oid, "0") != "" {
						history[oid] = true
					}
				}
			}
			return nil
		default:
			return errors.New("worktree metadata may be in use")
		}
	})
	if err != nil {
		return err
	}
	backlink, err := readRegular(filepath.Join(admin, "commondir"))
	if err != nil || backlink != "../.." {
		return errors.New("worktree common directory unverified")
	}
	head, err := git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	tree, err := git("rev-parse", head+"^{tree}")
	if err != nil {
		return err
	}
	scratch, err := os.MkdirTemp("", "fleet-worktree-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	indexPath := filepath.Join(scratch, "index")
	// Git indexes are binary. Read the exact bytes before Git updates the
	// scratch index's tree extension.
	indexBytes, err := os.ReadFile(filepath.Join(admin, "index"))
	if err != nil {
		return err
	}
	if err := os.WriteFile(indexPath, indexBytes, 0600); err != nil {
		return err
	}
	cmd := hardenedGit("--git-dir="+admin, "write-tree")
	cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+indexPath)
	stagedBytes, err := cmd.Output()
	if err != nil {
		return err
	}
	staged := strings.TrimSpace(string(stagedBytes))
	objects, err := git("rev-list", "--objects", "--no-object-names", "--missing=print", staged)
	if err != nil || strings.Contains(objects, "?") {
		return errors.New("staged Git objects could not be verified")
	}
	var parents []string
	for oid := range history {
		if oid != head {
			parents = append(parents, oid)
		}
	}
	slices.Sort(parents)
	ref, err := retainWorktreeTrees(git, session, head, tree, staged, parents)
	if err != nil {
		return err
	}
	currentIndex, err := os.ReadFile(filepath.Join(admin, "index"))
	if err != nil || !bytes.Equal(currentIndex, indexBytes) {
		return errors.New("worktree index changed during recovery")
	}
	currentHead, err := git("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || currentHead != head {
		return errors.New("worktree HEAD changed during recovery")
	}
	path, err := readRegular(filepath.Join(admin, "gitdir"))
	if err != nil || path != filepath.Join(work, ".git") {
		return errors.New("worktree path changed during recovery")
	}
	for _, check := range []string{work, filepath.Join(admin, "locked"), filepath.Join(admin, "index.lock")} {
		if _, err := os.Lstat(check); !errors.Is(err, os.ErrNotExist) {
			return errors.New("worktree registration is in use")
		}
	}
	tip, err := git("rev-parse", "--verify", ref)
	if err != nil {
		return err
	}
	anchor := filepath.Join(common, "fleet-kept-worktrees")
	if err := os.Mkdir(anchor, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if !realDirectory(anchor) {
		return errors.New("recovery directory unavailable")
	}
	return os.Rename(admin, filepath.Join(anchor, tip))
}
