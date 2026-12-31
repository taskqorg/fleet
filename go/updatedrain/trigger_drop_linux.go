package updatedrain

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"fleet/errtrack"

	"golang.org/x/sys/unix"
)

const triggerDropSocket = "@fleet.trigger-drop.start.v2"

// triggerDropPeer reads the kernel identity on the connected Unix socket.
func triggerDropPeer(c *net.UnixConn) (*unix.Ucred, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil, err
	}
	var peer *unix.Ucred
	var peerErr error
	if err := raw.Control(func(fd uintptr) {
		peer, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return nil, err
	}
	return peer, peerErr
}

// ListenTriggerDropStart exists only while the updater is attempting a restart.
// Its abstract socket disappears when the updater dies. Other local peers can
// occupy that address, but their kernel UID cannot authorize a migration.
func ListenTriggerDropStart(authenticate func(pid, uid int) bool, qualify func(pid int, backendPID uint32) time.Time) (func(), error) {
	if os.Geteuid() != 0 {
		return nil, errors.New("trigger drop startup authority requires the installed updater")
	}
	address := &net.UnixAddr{Name: triggerDropSocket, Net: "unix"}
	listener, err := net.ListenUnix("unix", address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	errtrack.Go("update.trigger-drop.start", func() {
		defer listener.Close()
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			matched := answerTriggerDropStart(ctx, conn, authenticate, qualify)
			conn.Close()
			if matched {
				return
			}
		}
	})
	return func() {
		cancel()
		listener.Close()
	}, nil
}

func answerTriggerDropStart(ctx context.Context, conn *net.UnixConn, authenticate func(int, int) bool, qualify func(int, uint32) time.Time) bool {
	peer, err := triggerDropPeer(conn)
	if err != nil || peer == nil || peer.Pid <= 0 || ctx.Err() != nil {
		return false
	}
	if !authenticate(int(peer.Pid), int(peer.Uid)) {
		return false
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		return true
	}
	var request [4]byte
	if _, err := io.ReadFull(conn, request[:]); err != nil || ctx.Err() != nil {
		return true
	}
	backendPID := binary.BigEndian.Uint32(request[:])
	if backendPID == 0 {
		return true
	}
	until := qualify(int(peer.Pid), backendPID)
	if ctx.Err() == nil && time.Now().Before(until) {
		var reply [8]byte
		binary.BigEndian.PutUint64(reply[:], uint64(until.UnixNano()))
		if err := conn.SetWriteDeadline(until); err == nil {
			_, _ = conn.Write(reply[:])
		}
	}
	return true
}

// RequestTriggerDropStart accepts a single short-lived answer from a root peer.
// Neither an environment setting nor a lingering socket can produce an answer.
func RequestTriggerDropStart(ctx context.Context, backendPID uint32) (time.Time, error) {
	if backendPID == 0 {
		return time.Time{}, errors.New("guarded trigger migration has no PostgreSQL backend identity")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "unix", triggerDropSocket)
	if err != nil {
		return time.Time{}, fmt.Errorf("guarded trigger migration has no live updater: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	peer, err := triggerDropPeer(conn.(*net.UnixConn))
	if err != nil || peer == nil || peer.Uid != 0 || peer.Pid <= 0 {
		return time.Time{}, errors.New("guarded trigger migration updater peer could not be verified")
	}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return time.Time{}, err
	}
	var request [4]byte
	binary.BigEndian.PutUint32(request[:], backendPID)
	if _, err := conn.Write(request[:]); err != nil {
		return time.Time{}, err
	}
	var reply [8]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return time.Time{}, errors.New("guarded trigger migration received no live approval")
	}
	until := time.Unix(0, int64(binary.BigEndian.Uint64(reply[:])))
	if ctx.Err() != nil || !time.Now().Before(until) || until.After(deadline) {
		return time.Time{}, errors.New("guarded trigger migration approval expired")
	}
	return until, nil
}

// CheckProductionTriggerDropPeer binds the actual PostgreSQL connection to the
// socket at the fixed PDS18 backup/ledger endpoint. A same-named database on a
// different server and a local socket proxy cannot satisfy the kernel checks.
func CheckProductionTriggerDropPeer(ctx context.Context, conn net.Conn) error {
	const socketName = ".s.PGSQL." + TriggerDropDatabasePort
	const socket = TriggerDropDatabaseSocket + "/" + socketName
	failure := errors.New("guarded trigger migration requires the live PDS18 PostgreSQL socket")
	c, ok := conn.(*net.UnixConn)
	if !ok {
		return failure
	}
	account, err := user.Lookup("postgres")
	if err != nil {
		return failure
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil || uid == 0 {
		return failure
	}
	peer, err := triggerDropPeer(c)
	if err != nil || peer == nil || peer.Pid <= 0 || uint64(peer.Uid) != uid {
		return failure
	}
	before, err := os.Lstat(socket)
	if err != nil || before.Mode()&os.ModeSocket == 0 {
		return failure
	}
	owner, ok := before.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != peer.Uid {
		return failure
	}
	address, ok := c.RemoteAddr().(*net.UnixAddr)
	if !ok {
		return failure
	}
	if filepath.IsAbs(address.Name) {
		actual, err := os.Lstat(address.Name)
		if err != nil || !os.SameFile(before, actual) {
			return failure
		}
	} else if address.Name != socketName && address.Name != "./"+socketName {
		return failure
	}
	// getpeername can show only a relative basename. Match the actual listener
	// process to the fixed endpoint even in that case. No database protocol or
	// query is issued on this probe connection.
	probeCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	probe, err := (&net.Dialer{}).DialContext(probeCtx, "unix", socket)
	if err != nil {
		return failure
	}
	defer probe.Close()
	known, err := triggerDropPeer(probe.(*net.UnixConn))
	if err != nil || known == nil || *known != *peer {
		return failure
	}
	after, err := os.Lstat(socket)
	if err != nil || !os.SameFile(before, after) {
		return failure
	}
	return nil
}

// IsolatedTriggerDropDB identifies the real disposable PostgreSQL used by the
// Linux migration check. The caller must own the peer and its private socket
// directory. The peer must be the packaged postgres executable, never a proxy
// for the live database selected by a URL or environment setting.
func IsolatedTriggerDropDB(conn net.Conn) bool {
	c, ok := conn.(*net.UnixConn)
	if !ok || os.Geteuid() == 0 {
		return false
	}
	// The installed service user cannot opt out by creating another database.
	account, err := user.Lookup("fleet")
	if err == nil {
		uid, parseErr := strconv.Atoi(account.Uid)
		if parseErr != nil || uid == os.Geteuid() {
			return false
		}
	} else {
		var unknown user.UnknownUserError
		if !errors.As(err, &unknown) {
			return false
		}
	}
	peer, err := triggerDropPeer(c)
	if err != nil || peer == nil || peer.Pid <= 0 || int(peer.Uid) != os.Geteuid() {
		return false
	}
	address, ok := c.RemoteAddr().(*net.UnixAddr)
	if !ok {
		return false
	}
	proc := fmt.Sprintf("/proc/%d", peer.Pid)
	if !privatePostgresSocket(proc, address.Name, peer.Uid) {
		return false
	}
	executable := filepath.Join(proc, "exe")
	path, err := os.Readlink(executable)
	if err != nil || filepath.Base(path) != "postgres" {
		return false
	}
	parent := filepath.Dir(path)
	if filepath.Base(parent) != "bin" || filepath.Dir(filepath.Dir(parent)) != "/usr/lib/postgresql" {
		return false
	}
	binary, err := os.Stat(executable)
	if err != nil || !binary.Mode().IsRegular() || binary.Mode().Perm()&0o022 != 0 {
		return false
	}
	owner, ok := binary.Sys().(*syscall.Stat_t)
	return ok && owner.Uid == 0
}

// Postgres can bind a relative socket path. The private runner uses the data
// directory for both its real working directory and its listener. Verify these
// through the connecting peer's procfs entry, never from a configured DB URL.
func privatePostgresSocket(proc, address string, uid uint32) bool {
	cwd := filepath.Join(proc, "cwd")
	dir, err := os.Stat(cwd)
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0o700 {
		return false
	}
	owner, ok := dir.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uid {
		return false
	}
	name := filepath.Base(address)
	if !strings.HasPrefix(name, ".s.PGSQL.") {
		return false
	}
	socket, err := os.Lstat(filepath.Join(cwd, name))
	if err != nil || socket.Mode()&os.ModeSocket == 0 {
		return false
	}
	owner, ok = socket.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uid {
		return false
	}
	if !filepath.IsAbs(address) {
		return address == name || address == "./"+name
	}
	bound, err := os.Lstat(address)
	return err == nil && os.SameFile(socket, bound)
}
