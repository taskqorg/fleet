package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"fleet/executor/supervise"
	"fleet/phaseadmission"
	"golang.org/x/sys/unix"
)

// The existing systemd worker scope contains the launcher, the command and its
// descendants. The ticket-specific identity is shared across executor restarts.
func heavyCommandScope(journal string, ticket phaseadmission.Ticket) string {
	return filepath.Join(filepath.Dir(journal), fmt.Sprintf("heavy-%x", sha256.Sum256([]byte(enc(ticket)))))
}

func (c heavyCommandClient) start(ctx context.Context, ticket phaseadmission.Ticket, cmd *exec.Cmd) (*supervise.Proc, error) {
	if _, err := c.scopeCommand(ctx, ticket, cmd); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return supervise.Spawn(supervise.Spec{Cmd: cmd, Context: ctx})
}

func (c heavyCommandClient) scopeCommand(ctx context.Context, ticket phaseadmission.Ticket, cmd *exec.Cmd) (string, error) {
	if cmd == nil || len(cmd.Args) == 0 || !filepath.IsAbs(cmd.Path) || !filepath.IsAbs(c.journal.path) ||
		!filepath.IsAbs(c.slice) || filepath.Base(c.slice) != workerSlice {
		return "", errors.New("missing scoped heavy command launch binding")
	}
	dir := heavyCommandScope(c.journal.path, ticket)
	scope := filepath.Join(c.slice, workerScope(dir))
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	ok, err := c.journal.stageStart(ctx, ticket, scope, true)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("heavy command start is no longer available")
	}
	// The scope launcher never runs the tool directly. The child checks the
	// journal after joining the verified scope, so a late launcher cannot
	// start after cleanup sealed the ticket.
	cmd.Args = append([]string{exe, "heavy-command-run", c.journal.path, enc(ticket), cmd.Path}, cmd.Args...)
	cmd.Path = exe
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	scopeWorkerCommand(cmd, dir, c.scopeProperties...)
	return dir, nil
}

func runHeavyCommand(args []string) error {
	if len(args) < 4 {
		return errors.New("incomplete scoped heavy command")
	}
	var ticket phaseadmission.Ticket
	if err := json.Unmarshal([]byte(args[1]), &ticket); err != nil {
		return err
	}
	scope, err := verifyWorkerScope(heavyCommandScope(args[0], ticket))
	if err != nil {
		return err
	}
	pid := os.Getpid()
	birth, err := processIdentity(pid)
	if err != nil {
		return err
	}
	db, err := openJournal(args[0])
	if err != nil {
		return err
	}
	journal := heavyCommandJournal{db: db, path: args[0]}
	err = journal.recordLaunch(context.Background(), ticket, heavyCommandLaunch{Scope: scope, PID: pid, Identity: birth})
	db.Close()
	if err != nil {
		return err
	}
	if err := os.Setenv("FLEET_HEAVY_COMMAND_SCOPE", heavyCommandScope(args[0], ticket)); err != nil {
		return err
	}
	if os.Getenv("FLEET_HEAVY_BROWSER_SCRATCH") == "1" {
		scratch := heavyBrowserScratch(heavyCommandScope(args[0], ticket))
		if err := os.Mkdir(scratch, 0o700); err != nil {
			return err
		}
		if err := os.Setenv("TMPDIR", scratch); err != nil {
			return err
		}
	}
	return syscall.Exec(args[2], args[3:], os.Environ())
}

func insideHeavyCommand() bool {
	dir := os.Getenv("FLEET_HEAVY_COMMAND_SCOPE")
	if !filepath.IsAbs(dir) || !strings.HasPrefix(filepath.Base(dir), "heavy-") {
		return false
	}
	_, err := verifyWorkerScope(dir)
	return err == nil
}

func (c heavyCommandClient) clean(ctx context.Context, ticket phaseadmission.Ticket, scope string) (bool, error) {
	dir := heavyCommandScope(c.journal.path, ticket)
	if !filepath.IsAbs(c.journal.path) || !filepath.IsAbs(c.slice) || scope != filepath.Join(c.slice, workerScope(dir)) {
		return false, errors.New("unverified heavy command cleanup scope")
	}
	root, err := os.OpenRoot(c.slice)
	if err != nil {
		return false, err
	}
	defer root.Close()
	name := filepath.Base(scope)
	populated, err := heavyScopePopulated(root, name)
	if err != nil {
		return false, err
	}
	if !populated {
		return cleanHeavyBrowserScratch(dir)
	}
	if err := stopWorkerScope(ctx, dir); err != nil {
		// A short-lived scope can exit between the population read and
		// systemd's stop. Prove emptiness again before settling its fence.
		populated, observedErr := heavyScopePopulated(root, name)
		if observedErr == nil && !populated {
			return cleanHeavyBrowserScratch(dir)
		}
		return false, errors.Join(err, observedErr)
	}
	return false, nil
}

func heavyBrowserScratch(scope string) string {
	// The MCP runtime probe also puts a Unix socket below this directory.
	name := sha256.Sum256([]byte(scope))
	return filepath.Join("/tmp", fmt.Sprintf("fleet-chrome-%x", name[:16]))
}

func cleanHeavyBrowserScratch(scope string) (bool, error) {
	dir := heavyBrowserScratch(scope)
	fd, err := unix.Open(filepath.Dir(dir), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	parent := os.NewFile(uintptr(fd), filepath.Dir(dir))
	defer parent.Close()
	err = removeHeavyBrowserDir(parent, filepath.Base(dir), 0)
	return err == nil, err
}

// The scope fence precedes scratch cleanup. Anchor traversal at directory
// descriptors so links and mounts cannot redirect removal or permission changes.
func removeHeavyBrowserDir(parent *os.File, name string, depth int) error {
	parentFD := int(parent.Fd())
	fd, err := unix.Openat2(parentFD, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	st, err := dir.Stat()
	if err != nil {
		return err
	}
	if owner(st) != os.Geteuid() || depth == 0 && st.Mode().Perm() != 0o700 {
		return errors.New("browser scratch directory is not private and owned")
	}
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	// mcpPrivatePath seals this directory with mode 0555. If the scope died
	// before the MCP owner's defer, restore write access only to that directory.
	if depth == 2 && strings.HasPrefix(parent.Name(), "fleet-mcp-") &&
		strings.HasPrefix(name, "bin-") && st.Mode().Perm() == 0o555 &&
		len(entries) == 1 && entries[0].Name() == "fleet-browser-chromium" && entries[0].Type() == os.ModeSymlink {
		if err := dir.Chmod(0o700); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if entry.IsDir() {
			err = removeHeavyBrowserDir(dir, entry.Name(), depth+1)
		} else {
			err = unix.Unlinkat(fd, entry.Name(), 0)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	err = unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func heavyScopePopulated(root *os.Root, name string) (bool, error) {
	data, err := root.ReadFile(filepath.Join(name, "cgroup.events"))
	if errors.Is(err, os.ErrNotExist) {
		_, statErr := root.Stat(name)
		if errors.Is(statErr, os.ErrNotExist) {
			return false, nil
		}
		return false, errors.Join(err, statErr)
	}
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "populated "); ok {
			return strconv.ParseBool(value)
		}
	}
	return false, errors.New("heavy command scope population unavailable")
}
