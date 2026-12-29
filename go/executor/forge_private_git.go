package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const publishingTemp = ".private-publishing-"

// publishingTempDir is a new folder in the spool. The publishing server of a run can work under the guard of the install
// paths, which it cannot write, and it does not get FLEET_DATA_DIR: the journal names the data folder. The hourly sweep
// removes what a crash left (sweepLocal).
func publishingTempDir(journal string) (string, error) {
	data := envOr("FLEET_DATA_DIR", defaultDataDir())
	if journal != "" {
		data = filepath.Dir(journal)
	}
	dir := filepath.Join(data, "spool")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(dir, publishingTemp)
}

// Publication runs while the turn can still change its Git directory. Use a
// separate, host-owned repository with only the selected ref and Git objects.
// Host Git never opens the native turn's config, refs, index or alternates.
func privatePublishingCheckout(ctx forgeContext) (forgeContext, func(), error) {
	noop := func() {}
	if ctx.SkipWorktreeHead || !privateGitPathExists(filepath.Dir(ctx.Workdir)) {
		return ctx, noop, nil
	}
	repo, admin, err := privateWorktreeRegistration(ctx.Workdir)
	if err != nil {
		return ctx, noop, err
	}
	source, err := os.OpenRoot(repo)
	if err != nil {
		return ctx, noop, err
	}
	defer source.Close()
	adminRel, err := filepath.Rel(repo, admin)
	ref := "refs/heads/" + ctx.Branch
	unverified := errors.New("private publishing branch is unverified")
	if err != nil || !filepath.IsLocal(adminRel) || !filepath.IsLocal(ref) ||
		hardenedGit("check-ref-format", ref).Run() != nil {
		return ctx, noop, unverified
	}
	headFile := filepath.Join(adminRel, "HEAD")
	head, err := privatePublishingHead(source, headFile, ref)
	if err != nil {
		return ctx, noop, err
	}
	stage, err := publishingTempDir(ctx.Journal)
	if err != nil {
		return ctx, noop, err
	}
	cleanup := func() { _ = removeTree(stage) }
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()
	format := "sha1"
	if len(head) == 64 {
		format = "sha256"
	}
	if hardenedGit("init", "--bare", "--template=", "--object-format="+format, stage).Run() != nil {
		return ctx, noop, unverified
	}
	objects, err := readPrivateGitDir(source, "objects")
	if err != nil {
		return ctx, noop, err
	}
	for _, name := range objects {
		if name != "pack" && (len(name) != 2 || !isHex(name)) {
			continue
		}
		path := filepath.Join("objects", name)
		if err := copyPrivateGitObjects(source, stage, path, name, len(head)); err != nil {
			return ctx, noop, err
		}
	}
	current, err := privatePublishingHead(source, headFile, ref)
	if err != nil || current != head ||
		hardenedGit("-C", stage, "update-ref", ref, head).Run() != nil ||
		hardenedGit("-C", stage, "symbolic-ref", "HEAD", ref).Run() != nil {
		return ctx, noop, unverified
	}
	ctx.privateWorkdir, ctx.privateHead = ctx.Workdir, head
	ctx.Workdir = stage
	ok = true
	return ctx, cleanup, nil
}

// Open every component relative to the already owned root. A descriptor
// holds each opened directory even if the turn replaces its pathname.
func openPrivateGitPath(repo *os.Root, path string, directory bool) (*os.File, error) {
	if !filepath.IsLocal(path) || filepath.Clean(path) != path || path == "." {
		return nil, errors.New("invalid private Git path")
	}
	f, err := repo.Open(".")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(path, string(filepath.Separator))
	for i, part := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
		if directory || i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Openat(int(f.Fd()), part, flags, 0)
		f.Close()
		if err != nil {
			return nil, err
		}
		f = os.NewFile(uintptr(fd), part)
	}
	if !directory {
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			return nil, errors.New("private Git file is not regular")
		}
	}
	return f, nil
}

func readPrivateGitDir(repo *os.Root, path string) ([]string, error) {
	dir, err := openPrivateGitPath(repo, path, true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	// The descriptor has no trustworthy absolute path for DirEntry stat fallback.
	return dir.Readdirnames(-1)
}

func readPrivateGitRegular(repo *os.Root, path string) ([]byte, error) {
	f, err := openPrivateGitPath(repo, path, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func copyPrivateGitObjects(source *os.Root, stage, path, dir string, hashLength int) error {
	entries, err := readPrivateGitDir(source, path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(stage, path), 0700); err != nil {
		return err
	}
	for _, name := range entries {
		object := name
		if dir == "pack" {
			stem, suffix, _ := strings.Cut(name, ".")
			if suffix != "idx" && suffix != "pack" {
				continue
			}
			var hasPrefix bool
			object, hasPrefix = strings.CutPrefix(stem, "pack-")
			if !hasPrefix {
				continue
			}
		} else {
			object = dir + name
		}
		if len(object) != hashLength || !isHex(object) {
			continue
		}
		rel := filepath.Join(path, name)
		in, err := openPrivateGitPath(source, rel, false)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(filepath.Join(stage, rel), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			in.Close()
			return err
		}
		_, err = io.Copy(out, in)
		if err := errors.Join(err, out.Close(), in.Close()); err != nil {
			return err
		}
	}
	return nil
}

func checkLivePrivatePublishingHead(ctx forgeContext) error {
	if ctx.privateWorkdir == "" {
		return nil
	}
	repo, admin, err := privateWorktreeRegistration(ctx.privateWorkdir)
	if err != nil {
		return err
	}
	source, err := os.OpenRoot(repo)
	if err != nil {
		return err
	}
	defer source.Close()
	adminRel, err := filepath.Rel(repo, admin)
	if err != nil {
		return err
	}
	head, err := privatePublishingHead(source, filepath.Join(adminRel, "HEAD"), "refs/heads/"+ctx.Branch)
	if err != nil || head != ctx.privateHead {
		return errors.New("private publishing head changed")
	}
	return nil
}

func privatePublishingHead(repo *os.Root, headFile, ref string) (string, error) {
	unverified := errors.New("private publishing branch is unverified")
	symbolic, err := readPrivateGitRegular(repo, headFile)
	if err != nil || strings.TrimSuffix(string(symbolic), "\n") != "ref: "+ref {
		return "", unverified
	}
	raw, err := readPrivateGitRegular(repo, ref)
	head := strings.TrimSuffix(string(raw), "\n")
	if os.IsNotExist(err) {
		packed, err := readPrivateGitRegular(repo, "packed-refs")
		if err != nil {
			return "", unverified
		}
		for row := range strings.SplitSeq(string(packed), "\n") {
			if object, name, _ := strings.Cut(row, " "); name == ref {
				head = object
				break
			}
		}
	} else if err != nil {
		return "", unverified
	}
	if (len(head) != 40 && len(head) != 64) || !isHex(head) {
		return "", unverified
	}
	return head, nil
}
