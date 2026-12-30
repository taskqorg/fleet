package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"fleet/errtrack"

	"golang.org/x/sys/unix"
)

const codeGoModeEnv = "FLEET_CODE_GO_MODE"

type codeGoModeRequest [16]byte

// The sandbox mounts this directory read-only. The FIFO accepts only nonces;
// the coordinator and owner sockets stay outside. Each nonce gets its own reply.
func codeGoMode() (string, func(), error) {
	dir, err := os.MkdirTemp("", "fleet-code-go-mode-")
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "request")
	if err := unix.Mkfifo(path, 0600); err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	request, err := os.OpenFile(path, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		os.RemoveAll(dir)
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	errtrack.Go("code.go-mode", func() {
		defer close(done)
		for {
			var id codeGoModeRequest
			if _, err := io.ReadFull(request, id[:]); err != nil || ctx.Err() != nil {
				return
			}
			probe, endProbe := context.WithTimeout(ctx, probeWait)
			mode, owner, err := askHeavyLocal(probe, "mode")
			endProbe()
			if owner != nil {
				owner.Close()
			}
			answer := "refused"
			if err == nil && !mode.Enabled {
				answer = "disabled"
			}
			if err := recordCodeGoMode(dir, id, answer); err != nil {
				return
			}
		}
	})
	return dir, func() {
		cancel()
		request.Close()
		<-done
		os.RemoveAll(dir)
	}, nil
}

func recordCodeGoMode(dir string, id codeGoModeRequest, answer string) error {
	draft := filepath.Join(dir, "pending")
	if err := os.WriteFile(draft, []byte(answer), 0600); err != nil {
		return err
	}
	return os.Rename(draft, filepath.Join(dir, hex.EncodeToString(id[:])))
}

func requireDisabledCodeGo(dir string) error {
	refused := errors.New("Go admission unavailable in this compound Code Mode shell. Use a direct Code Mode Go call or the native Fleet shell")
	request, err := os.OpenFile(filepath.Join(dir, "request"), os.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return refused
	}
	defer request.Close()
	var id codeGoModeRequest
	if _, err := rand.Read(id[:]); err != nil || request.SetWriteDeadline(time.Now().Add(probeWait)) != nil {
		return refused
	}
	if _, err := request.Write(id[:]); err != nil {
		return refused
	}
	path := filepath.Join(dir, hex.EncodeToString(id[:]))
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	timeout := time.NewTimer(probeWait)
	defer timeout.Stop()
	for {
		answer, err := os.ReadFile(path)
		if err == nil && string(answer) == "disabled" {
			return nil
		}
		if !os.IsNotExist(err) {
			return refused
		}
		select {
		case <-tick.C:
		case <-timeout.C:
			return refused
		}
	}
}
