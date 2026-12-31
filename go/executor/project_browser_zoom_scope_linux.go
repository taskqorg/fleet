package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/phaseadmission"

	"golang.org/x/sys/unix"
)

// Old adapters send JSON. The admitted launcher sends this byte and waits
// for the unit's identity before letting it read the browser request.
const zoomGate = 0

var zoomCgroup = regexp.MustCompile(`^/sys/fs/cgroup/system[.]slice/(system-fleet\\x2dbrowser\\x2dzoom\\x2dreplay[.]slice/)?fleet-browser-zoom-replay@[^/]+[.]service$`)

func waitZoomAdmission() (bool, error) {
	var marker [1]byte
	fd := int(os.Stdin.Fd())
	var n int
	var err error
	for {
		n, _, err = unix.Recvfrom(fd, marker[:], unix.MSG_PEEK)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if errors.Is(err, unix.ENOTSOCK) || err == nil && n == 1 && marker[0] != zoomGate {
		return false, nil // Existing disabled-mode protocol.
	}
	if err != nil || n != 1 {
		return false, errors.New("zoom replay: no launch request")
	}
	if _, err := io.ReadFull(os.Stdin, marker[:]); err != nil {
		return false, err
	}
	var identity [4]byte
	binary.BigEndian.PutUint32(identity[:], uint32(os.Getpid()))
	if _, err := os.Stdout.Write(identity[:]); err != nil {
		return false, err
	}
	_, err = io.ReadFull(os.Stdin, marker[:])
	if err != nil || marker[0] != zoomGate {
		return false, errors.New("zoom replay: admission not confirmed")
	}
	return true, nil
}

func watchZoomSocket(cancel context.CancelFunc) {
	errtrack.Go("browser.zoom.peer", func() {
		fds := []unix.PollFd{{Fd: int32(os.Stdin.Fd()), Events: unix.POLLRDHUP}}
		for {
			_, err := unix.Poll(fds, -1)
			if !errors.Is(err, unix.EINTR) {
				cancel()
				return
			}
		}
	})
}

func recordZoomUnit(ctx context.Context, backend net.Conn, reply heavyLocalReply) error {
	backend.SetDeadline(time.Now().Add(probeWait))
	defer backend.SetDeadline(time.Time{})
	if _, err := backend.Write([]byte{zoomGate}); err != nil {
		return err
	}
	var raw [4]byte
	if _, err := io.ReadFull(backend, raw[:]); err != nil {
		return err
	}
	pid := int(binary.BigEndian.Uint32(raw[:]))
	if _, err := commitZoomUnit(ctx, reply.Journal, *reply.Ticket, pid, nil); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, err := backend.Write([]byte{zoomGate})
	return err
}

func commitZoomUnit(ctx context.Context, journalPath string, ticket phaseadmission.Ticket, pid int, expected *contract.QuestionsZoomLaunch) (heavyCommandLaunch, error) {
	var launch heavyCommandLaunch
	birth, err := processIdentity(pid)
	program, pathErr := processExecutable(pid)
	image, imageErr := filepath.EvalSymlinks(exe())
	// Detached workers retain their release while socket activation follows
	// the trusted current link in the same release installation.
	current, currentErr := filepath.EvalSymlinks(filepath.Join(filepath.Dir(filepath.Dir(image)), "current", filepath.Base(image)))
	if err != nil || pathErr != nil || imageErr != nil || program != image && (currentErr != nil || program != current) {
		return launch, errors.New("zoom replay: unit executable not verified")
	}
	cgroup, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	path, ok := strings.CutPrefix(strings.TrimSpace(string(cgroup)), "0::")
	scope := "/sys/fs/cgroup" + path
	if err != nil || !ok || filepath.Clean(scope) != scope || !zoomCgroup.MatchString(scope) ||
		memoryBytes(cgroupValue(scope, "memory.max")) != zoomBrowserMemory {
		return launch, errors.New("zoom replay: unit cgroup or memory bound not verified")
	}
	privateTmp, err := zoomPrivateTmp(pid, filepath.Base(scope))
	if err != nil {
		return launch, err
	}
	if now, err := processIdentity(pid); err != nil || now != birth {
		return launch, errors.New("zoom replay: unit identity changed")
	}
	if expected != nil && (expected.Birth != birth || expected.Cgroup != scope) {
		return launch, errors.New("zoom replay: launch identity differs")
	}
	db, err := openHeavyCommandJournal(journalPath)
	if err != nil {
		return launch, err
	}
	defer db.Close()
	journal := heavyCommandJournal{db: db, path: journalPath, enabled: true}
	launch = heavyCommandLaunch{Scope: zoomJournalPrefix + scope + "\n" + privateTmp, PID: pid, Identity: birth}
	if ok, err := journal.stageStart(ctx, ticket, launch.Scope, false); err != nil || !ok {
		return launch, errors.Join(errors.New("zoom replay: unit start is no longer available"), err)
	}
	return launch, journal.recordLaunch(ctx, ticket, launch)
}

func zoomPrivateTmp(pid int, unit string) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/mountinfo", pid))
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 || fields[4] != "/tmp" || filepath.Base(fields[3]) != "tmp" {
			continue
		}
		// mountinfo escapes the backslashes in systemd's unit names.
		name := strings.ReplaceAll(filepath.Base(filepath.Dir(fields[3])), "\\134", "\\")
		path := filepath.Join("/tmp", name)
		if st, err := os.Lstat(path); validZoomPrivateTmp(path, unit) && err == nil && st.IsDir() && owner(st) == 0 {
			return path, nil
		}
	}
	return "", errors.New("zoom replay: private profile backing directory not verified")
}

func validZoomPrivateTmp(path, unit string) bool {
	name := filepath.Base(path)
	return filepath.Dir(path) == "/tmp" && strings.HasPrefix(name, "systemd-private-") &&
		strings.Contains(name, "-"+unit+"-")
}

func cleanZoomUnit(ctx context.Context, binding string) (bool, error) {
	scope, privateTmp, ok := strings.Cut(binding, "\n")
	if !ok || filepath.Clean(scope) != scope || !zoomCgroup.MatchString(scope) || !validZoomPrivateTmp(privateTmp, filepath.Base(scope)) {
		return false, errors.New("zoom replay: unverified cleanup scope")
	}
	root, err := os.OpenRoot("/sys/fs/cgroup")
	if err != nil {
		return false, err
	}
	defer root.Close()
	name := strings.TrimPrefix(scope, "/sys/fs/cgroup/")
	if populated, err := heavyScopePopulated(root, name); err != nil || populated {
		return false, err
	}
	// systemd removes PrivateTmp asynchronously after the unit stops.
	if _, err := os.Lstat(privateTmp); !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	cmd := newCmd("/usr/bin/systemctl", "")
	cmd.Args = append(cmd.Args, "show", "--property=ActiveState", "--value", "--", filepath.Base(scope))
	status, err := boundedOutputContext(ctx, cmd, workerControlTimeout)
	switch strings.TrimSpace(string(status)) {
	case "inactive", "failed":
		return err == nil, err
	default:
		return false, err
	}
}

// Use the same launch handshake for the managed browser adapter and the
// fixed private preview job. A ticket is recorded before sending page data.
func dialAdmittedZoomUnit(ctx context.Context, socket string, reply heavyLocalReply) (net.Conn, error) {
	backend, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	if reply.Ticket != nil {
		if err := recordZoomUnit(ctx, backend, reply); err != nil {
			_ = backend.Close()
			return nil, err
		}
	}
	return backend, nil
}

func runZoomTransport(args []string) error {
	if (len(args) != 1 && (len(args) != 2 || args[1] != contract.QuestionsZoomPurpose)) ||
		!filepath.IsAbs(args[0]) || os.Getenv("FLEET_HEAVY_CONTROL") == "" {
		return errors.New("zoom replay: admission binding unavailable")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	if len(args) == 2 {
		return runQuestionsZoomTransport(ctx, args[0])
	}
	reply, socket, err := askHeavyLocal(ctx, "chrome-zoom")
	if err != nil {
		return err
	}
	defer socket.Close()
	lease, endLease := observeHeavyOwner(ctx, socket, reply.Ticket)
	defer endLease()
	stopInput := context.AfterFunc(lease, func() { _ = os.Stdin.Close() })
	defer stopInput()
	if _, err := fmt.Fprintln(os.Stdout, "admission-ready"); err != nil {
		return err
	}
	// Wait for the adapter to send the request after its final authority
	// check. A cancelled or revoked operation need not start the unit.
	var start [1]byte
	if _, err := io.ReadFull(os.Stdin, start[:]); err != nil {
		return err
	}
	backend, err := dialAdmittedZoomUnit(lease, args[0], reply)
	if err != nil {
		return err
	}
	defer backend.Close()
	stop := context.AfterFunc(lease, func() { _ = backend.Close() })
	defer stop()
	if _, err := backend.Write(start[:]); err != nil {
		return err
	}
	errtrack.Go("browser.zoom.request", func() {
		_, _ = io.Copy(backend, os.Stdin)
		_ = backend.Close()
	})
	_, err = io.Copy(os.Stdout, backend)
	return err
}
