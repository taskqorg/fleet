package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"fleet/contract"
)

const rendererProbeOp = 6

var errRendererProbeNotAdmitted = errors.New("protected renderer did not admit the probe")

func probeRendererWorker(a rendererApproval, brokerSHA [32]byte) (*contract.RendererWorkerChecks, error) {
	const socket = "/run/fleet-design-vm/broker.sock"
	dir, err := os.Lstat(filepath.Dir(socket))
	if err != nil || !dir.IsDir() || !rootOwned(dir) {
		return nil, errRendererProbeNotAdmitted
	}
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || !rootOwnedSocket(info) {
		return nil, errRendererProbeNotAdmitted
	}
	deadline := time.Now().Add(420 * time.Second) // Protected probe budget, including golden verification and shutdown.
	conn, err := net.DialTimeout("unix", socket, time.Until(deadline))
	if err != nil {
		return nil, errRendererProbeNotAdmitted
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	return rendererExchange(conn, a.LaunchSHA, brokerSHA)
}

// The protected socket has group write permission for the existing verifier.
// Its root-owned non-writable parent prevents replacement by that group.
func rootOwnedSocket(info os.FileInfo) bool {
	return fileUID(info) == 0 && info.Mode().Perm() == 0o660
}

func rendererExchange(conn io.ReadWriter, launchSHA string, brokerSHA [32]byte) (*contract.RendererWorkerChecks, error) {
	const bad = "protected renderer probe could not confirm identity, result and teardown"
	launch, err := hex.DecodeString(launchSHA)
	if err != nil || len(launch) != 32 {
		return nil, errors.New(bad)
	}
	var challenge [40]byte
	if _, err := io.ReadFull(conn, challenge[:]); err != nil {
		return nil, errors.New(bad)
	}
	if string(challenge[:5]) == "FVBU\x01" && bytes.Equal(challenge[5:], make([]byte, 35)) {
		if _, err := io.ReadFull(conn, challenge[:1]); err == io.EOF {
			return nil, errRendererProbeNotAdmitted
		}
		return nil, errors.New(bad)
	}
	if string(challenge[:8]) != "FVMB\x01\x00\x00\x00" {
		return nil, errors.New(bad)
	}
	var request [144]byte
	copy(request[:8], "FVMQ\x01\x06\x00\x00")
	copy(request[8:40], challenge[8:])
	binary.BigEndian.PutUint64(request[40:48], 64)
	copy(request[80:112], launch)
	copy(request[112:], brokerSHA[:])
	requestSHA := sha256.Sum256(request[80:])
	copy(request[48:80], requestSHA[:])
	if n, err := conn.Write(request[:]); err != nil || n != len(request) {
		return nil, errors.New(bad)
	}
	var response [144]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil ||
		string(response[:8]) != "FVMR\x01\x06\x00\x00" || response[5] != rendererProbeOp ||
		!bytes.Equal(response[8:40], challenge[8:]) || !bytes.Equal(response[40:72], requestSHA[:]) ||
		!bytes.Equal(response[72:104], launch) || binary.BigEndian.Uint64(response[104:112]) != 9 {
		return nil, errors.New(bad)
	}
	var body [9]byte
	if _, err := io.ReadFull(conn, body[:]); err != nil {
		return nil, errors.New(bad)
	}
	sum := sha256.Sum256(body[:])
	if !bytes.Equal(response[112:], sum[:]) || body[8]&^31 != 0 {
		return nil, errors.New(bad)
	}
	if _, err := io.ReadFull(conn, response[:1]); err != io.EOF {
		return nil, errors.New(bad)
	}
	uid, gid := binary.BigEndian.Uint32(body[:4]), binary.BigEndian.Uint32(body[4:8])
	if uid != 990 || gid != 990 {
		return nil, errors.New(bad)
	}
	flags := body[8]
	checks := &contract.RendererWorkerChecks{WorkerUid: int64(uid), WorkerGid: int64(gid),
		Allocation: flags&4 != 0, PrivateTmp: flags&8 != 0, Staging: flags&16 != 0, Cleanup: true}
	if checks.Allocation && checks.PrivateTmp {
		checks.Git, checks.Tar = new(flags&1 != 0), new(flags&2 != 0)
	} else if flags&3 != 0 {
		return nil, errors.New(bad)
	}
	return checks, nil
}
