package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
)

// fetchApart brings branches of origin, "HEAD" or an exact commit into the checkout top. The Git process with the login
// works in a temporary repository of the executor that only borrows the checkout's objects: the checkout's own
// configuration takes no part. The new objects are then added to the checkout, and refs/remotes/origin/<branch> is set
// for each branch, as a plain fetch does. run runs that one process; the error is Git's own reason.
func fetchApart(run func(*exec.Cmd) error, top string, repo *contract.ProjectRepo, access []string, wants ...string) error {
	stderr, err := fetchThrough(run, top, repo, access, wants, true)
	if err != nil && gitObjectDamage(stderr) { // a full copy of the wanted commits needs no object of the checkout
		_, err = fetchThrough(run, top, repo, access, wants, false)
	}
	return err
}

func fetchThrough(run func(*exec.Cmd) error, top string, repo *contract.ProjectRepo, access, wants []string, borrow bool) (string, error) {
	folder, err := teardownGit(top, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", errors.New("the Git folder of the checkout is unknown")
	}
	common, err := os.OpenRoot(folder)
	if err != nil {
		return "", err
	}
	defer common.Close()
	for _, unsupported := range []string{"objects/info/alternates", "reftable"} {
		if _, err := common.Lstat(unsupported); err == nil {
			return "", errors.New("the checkout must be a full clone of its own: it has " + unsupported)
		}
	}
	url, err := hardenedGit("config", "--no-includes", "--file", filepath.Join(folder, "config"), "--get", "remote.origin.url").Output()
	origin := strings.TrimSuffix(string(url), "\n") // verbatim: a folder's name may hold spaces
	if err != nil || origin == "" {
		return "", errors.New("the checkout has no origin")
	}
	if repo != nil {
		if want, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host)); ok {
			if err := originNames(origin, want); err != nil {
				return "", err
			}
		}
	}

	stage, err := os.MkdirTemp("", "fleet-fetch-")
	if err != nil {
		return "", err
	}
	defer removeTree(stage)
	args := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.alternateRefsCommand=true"} // no Git process in the checkout
	if borrow {
		err = borrowObjects(top, stage)
	} else {
		args = append(args, "-c", "fetch.unpackLimit=1") // a pack: a damaged object of the checkout stays where it is
		err = hardenedGit("init", "--quiet", "--bare", "--template=", stage).Run()
	}
	if err != nil {
		return "", err
	}
	args = append(args, "--git-dir="+stage, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--", origin)
	refs, was := make([]string, len(wants)), make([]string, len(wants))
	for i, want := range wants {
		from := want
		if want != "HEAD" && !validForgeHex40(want) {
			from, refs[i] = "refs/heads/"+want, "refs/remotes/origin/"+want
			if was[i], err = fileRef(common, refs[i]); err != nil {
				return "", err
			}
		}
		args = append(args, fmt.Sprintf("+%s:refs/want/%d", from, i))
	}
	if borrow {
		// What the checkout has, so that only new objects are sent. A tip it cannot name, or whose object is missing, is left out.
		head, _ := fileRef(common, "HEAD")
		main, _ := fileRef(common, "refs/remotes/origin/HEAD")
		for i, sha := range append(slices.Clone(was), head, main) {
			if sha != "" {
				_ = hardenedGit("-C", stage, "update-ref", fmt.Sprintf("refs/have/%d", i), sha).Run()
			}
		}
	}

	c := cleanCmd("git", args...)
	c.Dir = top // a relative origin is read from here
	gitApply(c.Cmd, access)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	if err := run(c.Cmd); err != nil {
		return stderr.String(), errors.New(gitFailureReason(err, stderr.String()))
	}
	if err := addObjects(common, stage); err != nil {
		return "", fmt.Errorf("the fetched objects could not be added to the checkout: %w", err)
	}
	for i, ref := range refs {
		if ref == "" {
			continue
		}
		sha, err := teardownGit(stage, "rev-parse", "--verify", fmt.Sprintf("refs/want/%d^{commit}", i))
		if err == nil {
			err = setFileRef(common, ref, was[i], sha)
		}
		if err != nil {
			return "", fmt.Errorf("%s could not be set in the checkout: %w", ref, err)
		}
	}
	return "", nil
}

// fileRef reads a ref from its file or packed-refs, through one symbolic ref; "" when there is none.
func fileRef(common *os.Root, ref string) (string, error) {
	for range 2 {
		raw, err := common.ReadFile(ref)
		value := strings.TrimSpace(string(raw))
		if errors.Is(err, os.ErrNotExist) {
			packed, err := common.ReadFile("packed-refs")
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			for row := range strings.SplitSeq(string(packed), "\n") {
				if sha, name, _ := strings.Cut(row, " "); name == ref {
					value = sha
				}
			}
		} else if err != nil {
			return "", err
		}
		target, symbolic := strings.CutPrefix(value, "ref: ")
		if !symbolic {
			if value != "" && (!isHex(value) || len(value) != 40 && len(value) != 64) {
				return "", errors.New(ref + " is unreadable")
			}
			return value, nil
		}
		ref = target
	}
	return "", errors.New(ref + " is unreadable")
}

// setFileRef sets ref under Git's own lock file. A value that is no longer was came from a fetch at the same time: it stays.
func setFileRef(common *os.Root, ref, was, sha string) error {
	if err := common.MkdirAll(filepath.Dir(ref), 0o755); err != nil {
		return err
	}
	lock := ref + ".lock"
	f, err := common.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	for tries := 0; errors.Is(err, os.ErrExist) && tries < 20; tries++ {
		time.Sleep(50 * time.Millisecond)
		f, err = common.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	}
	if err != nil {
		return err
	}
	now, err := fileRef(common, ref)
	if err != nil || now != was || now == sha {
		return errors.Join(err, f.Close(), common.Remove(lock))
	}
	_, err = f.WriteString(sha + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = common.Rename(lock, ref)
	}
	if err != nil {
		_ = common.Remove(lock)
	}
	return err
}

// addObjects adds the objects of stage to a checkout. An index comes after every pack, and each file appears whole under
// its name or not at all, so an interrupted copy leaves only files that Git ignores.
func addObjects(common *os.Root, stage string) error {
	loose, err := filepath.Glob(filepath.Join(stage, "objects", "[0-9a-f][0-9a-f]", "*"))
	packs, err2 := filepath.Glob(filepath.Join(stage, "objects", "pack", "*.pack"))
	if err = errors.Join(err, err2); err != nil {
		return err
	}
	files := append(loose, packs...)
	for _, pack := range packs {
		files = append(files, strings.TrimSuffix(pack, ".pack")+".idx")
	}
	for _, file := range files {
		rel, err := filepath.Rel(stage, file)
		if err == nil {
			err = addObject(common, file, rel)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func addObject(common *os.Root, from, to string) error {
	if _, err := common.Stat(to); err == nil {
		return nil // named by its content
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := common.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	part := filepath.Join(filepath.Dir(to), "tmp_obj_"+newID()) // Git's own clean-up removes a file of this name
	out, err := common.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err = errors.Join(err, out.Sync(), out.Close()); err == nil {
		err = common.Rename(part, to)
	}
	if err != nil {
		_ = common.Remove(part)
	}
	return err
}
