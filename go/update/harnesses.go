package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fleet/harnessrelease"
	"fleet/obs"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// kindLabel: how errors and logs name a kind ("managed CLI", "managed tool"); the coordinator asks on that prefix.
func kindLabel(k harnessrelease.Kind) string {
	return "managed " + map[string]string{"cli": "CLI", "tool": "tool"}[k.Name]
}

// prepareHarnesses installs the verified payloads of every managed kind (agent CLIs, host tools) without disturbing
// the running release (docs/designs/fleet-host-updates.md, step 8).
func (u *updater) prepareHarnesses(p *part, release string) error {
	for _, k := range harnessrelease.Kinds {
		assets, err := k.Read(release, u.target)
		if err != nil {
			return fmt.Errorf("%w: %s manifest: %v", refusal("harness-manifest"), kindLabel(k), err)
		}
		// A tool's --version may need an earlier tool of its kind (playwright runs on node): each prepared tool's
		// directory goes first on the PATH of the later version runs, as the executor puts it on every run's PATH.
		var path []string
		for _, name := range k.Names {
			a, ok := assets[name]
			if !ok {
				continue
			}
			if err := u.prepareHarness(p, name, a, path); err != nil {
				// A host tool that fails here never holds back the release: the host takes everything else, the
				// executor leaves the tool off its PATH (managedTools), and the host reports it missing in
				// toolVersions until a release brings a pin that installs. Agent CLIs still refuse the release.
				if k.Name == harnessrelease.Tools.Name {
					log.Printf("%s %s %s skipped: %v", kindLabel(k), name, a.Version, err)
					continue
				}
				var invalid refusal
				if errors.As(err, &invalid) {
					return fmt.Errorf("%w: %v", refusal(fmt.Sprintf("%s: %s/%s %s", invalid, k.Name, name, a.Version)), err)
				}
				return fmt.Errorf("%s %s %s: %w", kindLabel(k), name, a.Version, err)
			}
			if k.Name == harnessrelease.Tools.Name {
				path = append(path, filepath.Join(p.root, filepath.Dir(a.Executable(name))))
			}
		}
	}
	return nil
}

func (u *updater) prepareHarness(p *part, name string, a harnessrelease.Asset, path []string) error {
	dir := a.Dir(name)
	if _, err := p.r.Stat(dir); err == nil {
		cached, err := p.r.ReadFile(filepath.Join(dir, ".fleet-checksums"))
		if err == nil {
			actual, err := harnessChecksums(p.r.FS(), dir)
			if err == nil && bytes.Equal(actual, cached) {
				if st, err := p.r.Stat(a.Executable(name)); err == nil && executable(st) {
					return nil
				}
			}
		}
		// A damaged cache (a tool wrote into it, or it was changed) is moved aside, not refused: a running release may
		// still use it, and the fresh copy installed below takes its path. The prune removes the moved copy once no
		// release keeps it (it never does: its name is not a digest).
		aside := fmt.Sprintf("%s.damaged-%d", dir, time.Now().UnixNano())
		log.Printf("cached payload %s is damaged: moved to %s", dir, aside)
		if err := p.r.Rename(dir, aside); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Use a private trusted staging directory. Publish only the complete, verified payload.
	stage, err := os.MkdirTemp(p.stage, "cli-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	payload := filepath.Join(stage, "download")
	newHash := sha256.New
	if a.SHA512 != "" {
		newHash = sha512.New
	}
	if err := u.downloadHarness(a, payload, newHash); err != nil {
		return err
	}
	files := filepath.Join(stage, "files")
	if a.Entry != "" {
		if err := unpackPayload(payload, files, strings.HasSuffix(a.URL, ".zip")); err != nil {
			return fmt.Errorf("%w: %v", refusal("harness-archive"), err)
		}
	} else {
		if err := os.Mkdir(files, 0o755); err != nil {
			return err
		}
		if err := os.Chmod(payload, 0o755); err != nil {
			return err
		}
		if err := os.Rename(payload, filepath.Join(files, name)); err != nil {
			return err
		}
	}
	entry, err := filepath.Rel(a.Dir(name), a.Executable(name))
	if err != nil {
		return err
	}
	if st, err := os.Stat(filepath.Join(files, entry)); err != nil || !executable(st) {
		return fmt.Errorf("%w: executable %s is missing", refusal("harness-archive"), entry)
	}
	// Run the new component here before any switch (fleet-host-updates.md, step 8): a payload this host cannot run (its
	// libc, its macOS) or that reports another version refuses the release, and the host stays on its current one.
	// Root (PDS18) does not run vendor code; its target, linux-amd64, is qualified offline before the merge.
	if os.Geteuid() != 0 {
		if err := harnessVersionRuns(filepath.Join(files, entry), stage, a.Version, path); err != nil {
			return err
		}
	}

	tmp := dir + ".tmp"
	if err := removeCache(p.r, tmp); err != nil {
		return err
	}
	defer removeCache(p.r, tmp)
	if err := copyTree(files, p.r, tmp); err != nil {
		return err
	}
	if err := chmodReadOnly(p.r, tmp); err != nil {
		return err
	}
	checksums, err := harnessChecksums(p.r.FS(), tmp)
	if err != nil {
		return err
	}
	if err := p.r.WriteFile(filepath.Join(tmp, ".fleet-checksums"), checksums, 0o444); err != nil {
		return err
	}
	// Directories read-only too, so a component cannot write into its own cache (Python's __pycache__, npm -g).
	if err := chmodDirs(p.r, tmp, false); err != nil {
		return err
	}
	return p.r.Rename(tmp, dir)
}

// chmodDirs takes write permission off every directory of the tree (writable false) or gives it back to the owner.
func chmodDirs(r *os.Root, dir string, writable bool) error {
	return fs.WalkDir(r.FS(), dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() &^ 0o222
		if writable {
			mode = info.Mode().Perm() | 0o200
		}
		return r.Chmod(path, mode)
	})
}

// removeCache removes a cached payload tree, whose directories are read-only. A missing tree is no error.
func removeCache(r *os.Root, dir string) error {
	if _, err := r.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := chmodDirs(r, dir, true); err != nil {
		return err
	}
	return r.RemoveAll(dir)
}

func (u *updater) downloadHarness(a harnessrelease.Asset, path string, newHash func() hash.Hash) error {
	for attempt := 0; ; attempt++ {
		got, err := u.downloadDigest(a.URL, path, newHash())
		if err != nil {
			return err
		}
		if strings.EqualFold(got, a.Digest()) {
			return nil
		}
		if attempt == 1 {
			return fmt.Errorf("%w: got %s, expected %s", refusal("harness-checksum"), got, a.Digest())
		}
	}
}

// harnessVersionRuns: `<exe> --version` with a private home and no account names version. A wrong answer or a failed
// start refuses; a timeout is transient (a busy host), so the next run tries again. path goes first on its PATH.
func harnessVersionRuns(exe, stage, version string, path []string) error {
	home, err := os.MkdirTemp(stage, "home-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(context.Background(), harnessVersionWait)
	defer cancel()
	cmd := obs.CommandContext(ctx, exe, "--version")
	cmd.Env = []string{"PATH=" + strings.Join(append(path, os.Getenv("PATH")), string(os.PathListSeparator)), "HOME=" + home, "TMPDIR=" + home, "DISABLE_AUTOUPDATER=1"}
	cmd.Dir = home
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("%s --version did not answer within %s", filepath.Base(exe), harnessVersionWait)
	}
	answer := strings.TrimSpace(string(out))
	matches := strings.Contains(answer, version)
	if filepath.Base(exe) == "bun" {
		matches = answer == version
	}
	if err != nil || !matches {
		if len(answer) > 200 {
			answer = answer[:200]
		}
		return fmt.Errorf("%w: %s --version: %v %q", refusal("harness-version"), filepath.Base(exe), err, answer)
	}
	return nil
}

var harnessVersionWait = 30 * time.Second

func executable(st fs.FileInfo) bool {
	return st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0
}

func (u *updater) retainedHarnesses(p *part) (map[string]bool, error) {
	keep, err := captureTools(u.captureDir)
	if err != nil {
		return nil, err
	}
	dirs := []string{"current", "previous"}
	pinned, err := activeReleaseLocks(p.dataDir)
	if err != nil {
		return nil, err
	}
	for ver := range pinned {
		if _, err := p.r.Stat(ver); err == nil {
			dirs = append(dirs, ver)
		}
	}
	for _, link := range dirs {
		for _, k := range harnessrelease.Kinds {
			assets, err := k.Read(filepath.Join(p.root, link), u.target)
			if err != nil {
				return nil, err
			}
			for name, asset := range assets {
				keep[asset.Dir(name)] = true
			}
		}
	}
	return keep, nil
}

// captureTools: the tool folders that the design capture on PDS18 reads from this store. It serves for weeks with one older
// release (deploy/design-verifier/README.md), so neither current nor previous names them. None on a host without the
// capture; a record that cannot be read is an error, and then nothing is pruned.
func captureTools(dir string) (map[string]bool, error) {
	keep := map[string]bool{}
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return keep, nil
	}
	data, err := os.ReadFile(filepath.Join(dir, "current", "deploy", "design-verifier", "host-payload.json"))
	if err != nil {
		return nil, err
	}
	var payload struct{ Pins map[string]string }
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("design capture host-payload.json: %w", err)
	}
	for _, name := range []string{"node", "chromium", "playwright"} {
		if payload.Pins[name] == "" {
			return nil, fmt.Errorf("design capture host-payload.json pins no %s", name)
		}
		keep[filepath.Join(harnessrelease.Tools.Dir, name, payload.Pins[name])] = true
	}
	return keep, nil
}

func (u *updater) pruneHarnesses(p *part) {
	keep, err := u.retainedHarnesses(p)
	if err != nil {
		log.Print("prune managed components: ", err)
		return
	}
	var freed int64
	defer func() { recordFreed(freed) }()
	for _, k := range harnessrelease.Kinds {
		for _, name := range k.Names {
			parent := filepath.Join(k.Dir, name)
			entries, _ := fs.ReadDir(p.r.FS(), parent)
			for _, entry := range entries {
				path := filepath.Join(parent, entry.Name())
				if !keep[path] {
					size := rootSize(p.r, path)
					if err := removeCache(p.r, path); err != nil {
						log.Printf("prune %s %s: %v", kindLabel(k), path, err)
					} else {
						freed += size
					}
				}
			}
		}
	}
}

func harnessChecksums(tree fs.FS, dir string) ([]byte, error) {
	var out bytes.Buffer
	err := fs.WalkDir(tree, dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel := strings.TrimPrefix(path, dir+"/")
		if rel == ".fleet-checksums" {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := fs.ReadLink(tree, path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, "link %q %q\n", target, rel)
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		f, err := tree.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		fmt.Fprintf(&out, "%x %o %q\n", h.Sum(nil), info.Mode().Perm(), rel)
		return nil
	})
	return out.Bytes(), err
}
