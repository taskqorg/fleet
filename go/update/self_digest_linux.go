package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/obs"
	"golang.org/x/sys/unix"
)

const pds18UpdaterUnit = "fleet-update.service"

// A successful run may have just replaced its own executable. Keep the
// observation inside the existing update lock, with no effect on the update.
func recordPDS18UpdaterDigest(replaced bool) {
	if os.Geteuid() != 0 {
		return
	}
	invocation := os.Getenv("INVOCATION_ID")
	cgroup, err := os.ReadFile("/proc/self/cgroup")
	if err != nil || !fullHex(invocation, 32) || !strings.Contains("\n"+string(cgroup), "\n0::/system.slice/"+pds18UpdaterUnit+"\n") {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, span := obs.Start(context.Background(), "update.self_digest", obs.KindInternal)
	defer span.End(nil)
	state := "unknown"
	if pds18UpdaterInvocation(ctx, invocation) {
		if replaced {
			state = "replaced"
		} else if running, err := os.Open("/proc/self/exe"); err == nil {
			defer running.Close()
			if digest := measureUpdaterDigest(running, openPDS18Updater, func() bool {
				return pds18UpdaterInvocation(ctx, invocation)
			}, 0); digest != "" {
				state = "current"
				span.Set("fleet.update.self_sha256", digest)
			}
		}
	}
	span.Set("fleet.update.self_state", state)
}

func pds18UpdaterInvocation(ctx context.Context, invocation string) bool {
	cmd := obs.CommandContext(ctx, "/usr/bin/systemctl", "show", "--all",
		"--property=ExecStart", "--property=ExecMainPID", "--property=InvocationID", "--property=User", pds18UpdaterUnit)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	out, err := cmd.Output()
	return err == nil && matchesPDS18UpdaterInvocation(out, invocation, os.Getpid())
}

func matchesPDS18UpdaterInvocation(out []byte, invocation string, pid int) bool {
	properties := make(map[string]string, 4)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			return false
		}
		if _, duplicate := properties[name]; duplicate {
			return false
		}
		properties[name] = value
	}
	start := properties["ExecStart"]
	const expectedStart = "{ path=" + pds18UpdaterExecutable + " ; argv[]=" + pds18UpdaterExecutable + " pds18 ; "
	user, hasUser := properties["User"]
	return len(properties) == 4 && hasUser && (user == "" || user == "root") &&
		strings.HasPrefix(start, expectedStart) && strings.Count(start, "{ path=") == 1 &&
		properties["InvocationID"] == invocation && properties["ExecMainPID"] == strconv.Itoa(pid)
}

func measureUpdaterDigest(running *os.File, openInstalled func() (*os.File, error), invocationStillCurrent func() bool, owner uint32) string {
	before, err := running.Stat()
	if err != nil || !protectedUpdaterFile(before, false, owner) || before.Size() <= 0 {
		return ""
	}
	installed, err := openInstalled()
	if err != nil {
		return ""
	}
	info, err := installed.Stat()
	installed.Close()
	if err != nil || !sameUpdaterFile(before, info, owner) {
		return ""
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(running, before.Size()+1))
	if err != nil || n != before.Size() || !invocationStillCurrent() {
		return ""
	}
	current, err := openInstalled()
	if err != nil {
		return ""
	}
	defer current.Close()
	after, err := current.Stat()
	if err != nil || !sameUpdaterFile(before, after, owner) {
		return ""
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func openPDS18Updater() (*os.File, error) {
	dir, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	for _, component := range strings.Split(strings.TrimPrefix(filepath.Dir(pds18UpdaterExecutable), "/"), "/") {
		info, err := dir.Stat()
		if err != nil || !protectedUpdaterFile(info, true, 0) {
			return nil, errors.New("untrusted updater directory")
		}
		fd, err := unix.Openat(int(dir.Fd()), component, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		_ = dir.Close()
		dir = os.NewFile(uintptr(fd), component)
	}
	info, err := dir.Stat()
	if err != nil || !protectedUpdaterFile(info, true, 0) {
		return nil, errors.New("untrusted updater directory")
	}
	fd, err := unix.Openat(int(dir.Fd()), filepath.Base(pds18UpdaterExecutable), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), pds18UpdaterExecutable), nil
}

func protectedUpdaterFile(info os.FileInfo, directory bool, owner uint32) bool {
	meta, ok := info.Sys().(*syscall.Stat_t)
	return ok && meta.Uid == owner && info.Mode().Perm()&0o022 == 0 &&
		(directory && info.IsDir() || !directory && info.Mode().IsRegular() && info.Mode().Perm()&0o100 != 0)
}

func sameUpdaterFile(before, after os.FileInfo, owner uint32) bool {
	return protectedUpdaterFile(after, false, owner) && os.SameFile(before, after) &&
		before.Mode() == after.Mode() && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime()) &&
		before.Sys().(*syscall.Stat_t).Ctim == after.Sys().(*syscall.Stat_t).Ctim
}
