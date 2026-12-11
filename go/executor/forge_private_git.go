package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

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
	parent := ""
	if ctx.Journal != "" {
		parent = filepath.Join(filepath.Dir(ctx.Journal), "spool")
		if err := os.MkdirAll(parent, 0700); err != nil {
			return ctx, noop, err
		}
	}
	stage, err := os.MkdirTemp(parent, ".private-publishing-")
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
	objects, err := fs.ReadDir(source.FS(), "objects")
	if err != nil {
		return ctx, noop, err
	}
	for _, entry := range objects {
		name := entry.Name()
		if name != "pack" && (len(name) != 2 || !isHex(name)) {
			continue
		}
		if !entry.IsDir() {
			return ctx, noop, unverified
		}
		path := filepath.Join("objects", name)
		tree, err := fs.Sub(source.FS(), path)
		if err != nil {
			return ctx, noop, err
		}
		if err := os.CopyFS(filepath.Join(stage, path), tree); err != nil {
			return ctx, noop, err
		}
	}
	current, err := privatePublishingHead(source, headFile, ref)
	if err != nil || current != head ||
		hardenedGit("-C", stage, "update-ref", ref, head).Run() != nil ||
		hardenedGit("-C", stage, "symbolic-ref", "HEAD", ref).Run() != nil {
		return ctx, noop, unverified
	}
	ctx.Workdir = stage
	ok = true
	return ctx, cleanup, nil
}

func privatePublishingHead(repo *os.Root, headFile, ref string) (string, error) {
	unverified := errors.New("private publishing branch is unverified")
	symbolic, err := repo.ReadFile(headFile)
	if err != nil || strings.TrimSuffix(string(symbolic), "\n") != "ref: "+ref {
		return "", unverified
	}
	raw, err := repo.ReadFile(ref)
	head := strings.TrimSuffix(string(raw), "\n")
	if os.IsNotExist(err) {
		packed, err := repo.ReadFile("packed-refs")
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
