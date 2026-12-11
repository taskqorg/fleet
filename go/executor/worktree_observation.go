package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"strings"

	"fleet/contract"
	"fleet/executor/supervise"
	"golang.org/x/sys/unix"
)

// The commands only read local refs and the worktree. Disable optional index
// writes and fsmonitor so observation neither locks nor modifies the checkout.
// git is the executable the executor resolved: the run worker's environment
// carries no PATH, so a bare "git" never starts there.
func observeRunWorktree(git, dir string, worktree bool, phase string) *contract.WorktreeObservation {
	observation := &contract.WorktreeObservation{Phase: phase, State: "no_worktree"}
	if !worktree {
		return observation
	}
	observation.State = "unavailable"
	if git == "" {
		return observation
	}
	command := func(args ...string) *exec.Cmd {
		cmd := cleanCmd(git, append([]string{"-c", "core.fsmonitor=false", "--no-optional-locks"}, args...)...)
		cmd.Dir = dir
		return cmd
	}
	run := func(args ...string) ([]byte, error) {
		return boundedOutput(command(args...), probeWait)
	}
	sampledAt := nowMs()
	head, err := run("rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return observation
	}
	status, err := run("status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return observation
	}
	digest := sha256.New()
	digest.Write(status)
	files := int64(bytes.Count(status, []byte{0}))
	if files > 0 {
		cmd := command("diff", "--binary", "--no-ext-diff", "--no-textconv", "HEAD", "--")
		cmd.Stdout = digest
		p, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: probeWait, KillLeftovers: true})
		if err != nil || p.Wait() != nil || p.TimedOut() {
			return observation
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return observation
		}
		defer root.Close()
		for entry := range bytes.SplitSeq(status, []byte{0}) {
			if bytes.HasPrefix(entry, []byte("?? ")) && !hashUntrackedFile(digest, root, string(entry[3:])) {
				return observation
			}
		}
	}
	observation.Head = new(strings.TrimSpace(string(head)))
	observation.ChangedFiles = &files
	observation.WorktreeDigest = new(hex.EncodeToString(digest.Sum(nil)))
	observation.SampledAt = &sampledAt
	observation.State = "observed"
	if branch, err := run("symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		tracking, err := run("rev-parse", "--verify", "--quiet", "@{upstream}^{commit}")
		if err != nil {
			tracking, err = run("rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+strings.TrimSpace(string(branch))+"^{commit}")
		}
		if err == nil {
			observation.Pushed = new(bytes.Equal(head, tracking))
		}
	}
	return observation
}

func hashUntrackedFile(digest io.Writer, root *os.Root, name string) bool {
	info, err := root.Lstat(name)
	if err != nil {
		return false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(name)
		if err != nil {
			return false
		}
		sum := sha256.Sum256([]byte(target))
		digest.Write(sum[:])
		return true
	}
	if !info.Mode().IsRegular() {
		return false
	}
	file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) {
		return false
	}
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return false
	}
	digest.Write(h.Sum(nil))
	return true
}
