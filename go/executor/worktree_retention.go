package main

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"fleet/contract"
)

// The Git worktree registration and common directory both have to match the
// workspace recovered from the original launch before teardown modifies it.
func ownsTeardownWorktree(top, w string) bool { return teardownOwnershipGap(top, w) == "" }

// teardownOwnershipGap names the check that does not prove w is a session worktree of top; "" when all pass.
func teardownOwnershipGap(top, w string) string {
	if !realDirectory(w) {
		return "worktree-not-a-directory"
	}
	actual, err := canon(w)
	if err != nil {
		return "worktree-path-unresolved"
	}
	if _, err := nativeGitRoots(top, w); err != nil {
		return "worktree-git-roots"
	}
	out, err := hardenedGit("-C", top, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil {
		return "worktree-list-failed"
	}
	// The first record is the owner checkout, never a session worktree.
	_, entries, ok := bytes.Cut(out, []byte{0})
	if !ok {
		return "worktree-not-registered"
	}
	for field := range bytes.SplitSeq(entries, []byte{0}) {
		path, ok := strings.CutPrefix(string(field), "worktree ")
		if ok {
			if registered, err := canon(path); err == nil && registered == actual {
				return ""
			}
		}
	}
	return "worktree-not-registered"
}

// worktreeEvidence is a digest of the Git registration files an ownership proof reads. A refused teardown and each
// inventory scan report it, so the coordinator sends the teardown again only after it changes.
func worktreeEvidence(w string) string {
	read := func(path string) string {
		s, err := readRegular(path)
		if err != nil {
			return "unreadable"
		}
		return s
	}
	link := strings.TrimRight(read(filepath.Join(w, ".git")), "\r\n") // as Git reads the link, CRLF included
	parts := []string{read(privateGitSourcePath(w)), link}
	if admin, ok := strings.CutPrefix(link, "gitdir: "); ok {
		if !filepath.IsAbs(admin) {
			admin = filepath.Join(w, admin)
		}
		parts = append(parts, read(filepath.Join(admin, "gitdir")), read(filepath.Join(admin, "commondir")))
	}
	return sha([]byte(strings.Join(parts, "\x00")))
}

// removeRetainedOutput applies the artifact store's name, size and SHA-256
// proof to every current file. Unmatched or unreadable output stays in place.
// What it deletes is recorded here: the teardown that asked may still stop.
func removeRetainedOutput(w string, proof []contract.TeardownOutput) error {
	d := filepath.Join(w, "output")
	if _, err := os.Lstat(d); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	tracked, err := hardenedGit("-C", w, "ls-files", "-z", "--", "output").Output()
	if err != nil {
		return err
	}
	if len(tracked) != 0 {
		// Keep tracked paths for Git recovery and verify every untracked
		// path before deleting any of the mixed directory's output.
		other, err := hardenedGit("-C", w, "ls-files", "--others", "-z", "--", "output").Output()
		if err != nil || len(other) == 0 {
			return err
		}
		paths := strings.Split(strings.TrimSuffix(string(other), "\x00"), "\x00")
		verified := indexOutputProof(proof)
		for _, path := range paths {
			rel, ok := strings.CutPrefix(path, "output/")
			if !ok || !filepath.IsLocal(rel) {
				return errors.New("invalid untracked output path")
			}
			if err := verifyOutputFile(w, rel, verified); err != nil {
				return err
			}
		}
		var freed cleanupLedger
		defer func() { freed.record("teardown") }()
		for _, path := range paths {
			size := treeSize(filepath.Join(w, path))
			if err := os.Remove(filepath.Join(w, path)); err != nil {
				return err
			}
			freed.bytes += size
		}
		return nil
	}
	if err := verifyOutputFiles(w, proof); err != nil {
		return err
	}
	var freed cleanupLedger
	defer func() { freed.record("teardown") }()
	return freed.removeDir(d)
}

// verifyOutputFiles opens the output tree below its owned directory. It is
// also used by the age sweep for outputs staged outside a Git checkout.
func verifyOutputFiles(root string, proof []contract.TeardownOutput) error {
	d := filepath.Join(root, "output")
	st, err := os.Lstat(d)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !st.IsDir() {
		return errors.New("output is not a readable directory")
	}
	verified := indexOutputProof(proof)
	return filepath.WalkDir(d, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return errors.New("output contains a non-regular file")
		}
		rel, err := filepath.Rel(d, path)
		if err != nil {
			return err
		}
		return verifyOutputFile(root, filepath.ToSlash(rel), verified)
	})
}

func indexOutputProof(proof []contract.TeardownOutput) map[contract.TeardownOutput]bool {
	verified := make(map[contract.TeardownOutput]bool, len(proof))
	for _, p := range proof {
		verified[p] = true
	}
	return verified
}

func verifyOutputFile(root, rel string, verified map[contract.TeardownOutput]bool) error {
	f, err := openInside(root, append([]string{"output"}, strings.Split(rel, "/")...))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.New("output is not a single-link regular file")
	}
	hash, size, err := hashReader(f)
	if err != nil || !verified[contract.TeardownOutput{Name: rel, Sha256: hash, Size: size}] {
		return errors.New("output has no matching verified artifact")
	}
	return nil
}

func teardownGit(w string, args ...string) (string, error) {
	b, err := hardenedGit(append([]string{"-C", w}, args...)...).Output()
	return strings.TrimSpace(string(b)), err
}

// keepWorktreeSource records the raw working bytes and deletions in a commit
// whose parents preserve the original HEAD and the staged tree respectively.
func keepWorktreeSource(dir, w, session string, status []byte) (string, error) {
	head, tree, staged, err := captureWorktreeTrees(dir, w, status)
	if err != nil {
		return "", err
	}
	return retainWorktreeTrees(func(args ...string) (string, error) { return teardownGit(w, args...) }, session, head, tree, staged, nil)
}

func captureWorktreeTrees(dir, w string, status []byte) (string, string, string, error) {
	head, err := teardownGit(w, "rev-parse", "HEAD")
	if err != nil {
		return "", "", "", err
	}
	staged, err := teardownGit(w, "write-tree")
	if err != nil {
		return "", "", "", err
	}
	scratch, err := os.MkdirTemp(dir, ".keep-index-")
	if err != nil {
		return "", "", "", err
	}
	defer os.RemoveAll(scratch)
	index := func(args ...string) (string, error) {
		c := hardenedGit(append([]string{"-C", w}, args...)...)
		c.Env = append(c.Env, "GIT_INDEX_FILE="+filepath.Join(scratch, "index"))
		b, err := c.Output()
		return strings.TrimSpace(string(b)), err
	}
	if _, err := index("read-tree", head); err != nil {
		return "", "", "", err
	}
	root, err := os.OpenRoot(w)
	if err != nil {
		return "", "", "", err
	}
	defer root.Close()
	for entry := range bytes.SplitSeq(bytes.TrimSuffix(status, []byte{0}), []byte{0}) {
		if len(status) == 0 {
			break
		}
		if len(entry) < 4 || entry[2] != ' ' {
			return "", "", "", errors.New("unrecognized Git status")
		}
		path := string(entry[3:])
		st, err := root.Lstat(path)
		if os.IsNotExist(err) {
			if _, err := index("update-index", "--force-remove", "--", path); err != nil {
				return "", "", "", err
			}
			continue
		}
		if err != nil {
			return "", "", "", err
		}
		mode, oid, err := keepSourceBlob(w, root, path, st)
		if err != nil {
			return "", "", "", err
		}
		if _, err := index("update-index", "--add", "--cacheinfo", mode, oid, path); err != nil {
			return "", "", "", err
		}
	}
	tree, err := index("write-tree")
	if err != nil {
		return "", "", "", err
	}
	return head, tree, staged, nil
}

func retainWorktreeTrees(git func(...string) (string, error), session, head, tree, staged string, history []string) (string, error) {
	commit := func(tree string, parents ...string) (string, error) {
		args := []string{"-c", "user.name=Fleet", "-c", "user.email=fleet@localhost", "commit-tree", tree, "-m", "Fleet retained worktree " + session}
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return git(args...)
	}
	stagedCommit, err := commit(staged, append([]string{head}, history...)...)
	if err != nil {
		return "", err
	}
	ref := "refs/fleet-kept/" + session
	parents := []string{head, stagedCommit}
	prior, err := git("rev-parse", "--verify", "--quiet", ref)
	if err == nil {
		// Retain earlier recovery snapshots on later turns in the same session.
		parents = append(parents, prior)
	} else {
		prior = strings.Repeat("0", len(head))
	}
	saved, err := commit(tree, parents...)
	if err != nil {
		return "", err
	}
	if _, err := git("update-ref", ref, saved, prior); err != nil {
		return "", err
	}
	read, err := git("rev-parse", ref, ref+"^1", ref+"^{tree}", ref+"^2^{tree}")
	if err != nil || read != strings.Join([]string{saved, head, tree, staged}, "\n") {
		return "", errors.New("retained Git ref verification failed")
	}
	return ref, nil
}

// Git clean filters can transform contents. Hash the file or link directly,
// then read back the stored blob and compare its bytes before permitting removal.
func keepSourceBlob(w string, root *os.Root, path string, info fs.FileInfo) (string, string, error) {
	cmd := hardenedGit("-C", w, "hash-object", "-w", "--no-filters", "--stdin")
	mode := "100644"
	size := info.Size()
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := root.Readlink(path)
		if err != nil {
			return "", "", err
		}
		mode, cmd.Stdin, size = "120000", strings.NewReader(target), int64(len(target))
	case info.Mode().IsRegular():
		file, err := root.Open(path)
		if err != nil {
			return "", "", err
		}
		defer file.Close()
		cmd.Stdin = file
		if info.Mode().Perm()&0o100 != 0 {
			mode = "100755"
		}
	default:
		return "", "", errors.New("source path is not a regular file or link")
	}
	oidBytes, err := cmd.Output()
	if err != nil {
		return "", "", err
	}
	oid := strings.TrimSpace(string(oidBytes))
	var digest hash.Hash
	switch len(oid) {
	case sha1.Size * 2:
		digest = sha1.New()
	case sha256.Size * 2:
		digest = sha256.New()
	default:
		return "", "", errors.New("unknown Git object format")
	}
	// A blob ID hashes its type and byte length followed by its raw contents.
	fmt.Fprintf(digest, "blob %d\x00", size)
	read := hardenedGit("-C", w, "cat-file", "blob", oid)
	read.Stdout = digest
	if err := read.Run(); err != nil || hex.EncodeToString(digest.Sum(nil)) != oid {
		return "", "", errors.New("retained Git blob verification failed")
	}
	return mode, oid, nil
}
