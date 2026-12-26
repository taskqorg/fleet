// Package updatedrain coordinates a local, bounded pre-activation drain.
package updatedrain

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"fleet/errtrack"
)

const (
	grace    = 30 * time.Second
	lease    = 2 * time.Minute
	activate = "activate"
)

var ErrBusy = errors.New("executor work is draining")

// Check returns the work holding the drain, or an empty string when idle.
type Check func(context.Context) (string, error)

type Gate struct {
	// ObserveAttempt, if set before Listen, samples before the grace period
	// and returns a callback for an acknowledged ready or timeout result.
	ObserveAttempt func(context.Context) func(context.Context, bool)

	serveMu       sync.Mutex
	mu            sync.Mutex
	draining      bool
	sealed        bool
	allowSelfExec bool
	active        int
	revision      uint64
}

// Enter tracks an operation through its completion. Work which consumes a new
// slot is fenced immediately. Follow-up work can enter until quiescence.
func (g *Gate) Enter(newWork bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sealed || (newWork && g.draining) {
		return false
	}
	g.active++
	g.revision++
	return true
}

func (g *Gate) Leave() {
	g.mu.Lock()
	g.active--
	g.mu.Unlock()
}

func (g *Gate) Draining() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.draining
}

func (g *Gate) CanSelfExec() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sealed && g.allowSelfExec
}

func (g *Gate) quiesce(ctx context.Context, idle Check) (string, error) {
	g.mu.Lock()
	revision, active := g.revision, g.active
	g.mu.Unlock()
	if active != 0 {
		return fmt.Sprintf("%d in-flight operations", active), nil
	}
	blocker, err := idle(ctx)
	if err != nil || blocker != "" {
		return blocker, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sealed = g.revision == revision
	if !g.sealed {
		return "work entered during the idle check", nil
	}
	return "", nil
}

func socketPath(home, part string) string {
	return filepath.Join(home, ".fleet-update", part+".sock")
}

// Listen uses a service-private directory. Only the service user and the
// privileged updater can request a drain. activateIdle is the executor's
// readiness for in-place replacement; nil uses idle.
func Listen(ctx context.Context, part string, gate *Gate, idle, activateIdle Check) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := listen(ctx, socketPath(home, part), gate, idle, false); err != nil {
		return err
	}
	if part == "executor" {
		// Only an activation lease may replace the poller. A restart lease
		// fences the same process until the service manager stops it.
		if activateIdle == nil {
			activateIdle = idle
		}
		return listen(ctx, socketPath(home, activate), gate, activateIdle, true)
	}
	return nil
}

func listen(ctx context.Context, path string, gate *Gate, idle Check, allowSelfExec bool) error {
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if !dir.IsDir() || dir.Mode().Perm() != 0o700 {
		return errors.New("drain socket requires a private directory")
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return errors.New("drain socket already has a listener")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	errtrack.Go("update.drain.listener", func() {
		defer ln.Close()
		for {
			conn, err := ln.Accept()
			if err != nil {
				if ctx.Err() == nil {
					log.Printf("%s: drain socket: %v", path, err)
				}
				return
			}
			gate.serve(ctx, conn, idle, allowSelfExec)
		}
	})
	return nil
}

func (g *Gate) serve(parent context.Context, conn net.Conn, idle Check, allowSelfExec bool) {
	defer conn.Close()
	g.serveMu.Lock()
	defer g.serveMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, lease)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	errtrack.Go("update.drain.lease", func() {
		var b [1]byte
		_, _ = conn.Read(b[:])
		cancel()
	})

	g.mu.Lock()
	g.draining, g.allowSelfExec = true, allowSelfExec
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.draining, g.sealed, g.allowSelfExec = false, false, false
		g.mu.Unlock()
	}()
	var observeResult func(context.Context, bool)
	if g.ObserveAttempt != nil {
		observeResult = g.ObserveAttempt(ctx)
	}
	if _, err := io.WriteString(conn, "draining\n"); err != nil {
		return
	}

	wait, stopWait := context.WithTimeout(ctx, grace)
	defer stopWait()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	var ready bool
	var checkErr error
	blocker := "drain readiness could not be verified"
	for wait.Err() == nil {
		reason, err := g.quiesce(wait, idle)
		if err == nil && reason == "" {
			ready = true
			break
		}
		if wait.Err() == nil {
			checkErr = err
			if err != nil {
				blocker = "drain readiness could not be verified"
			} else {
				blocker = reason
			}
		}
		select {
		case <-tick.C:
		case <-wait.Done():
		}
	}
	if !ready && checkErr != nil {
		log.Printf("update drain: readiness check: %v", checkErr)
	}
	// The first line is unchanged for an updater from an older release.
	result := "ready\n"
	if !ready {
		result = "timeout\n" + strings.NewReplacer("\r", " ", "\n", " ").Replace(blocker) + "\n"
	}
	expired := errors.Is(wait.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	if _, err := io.WriteString(conn, result); err == nil {
		if observeResult != nil && (ready || expired) {
			observeResult(parent, expired && !ready)
		}
		<-ctx.Done()
	}
}

// Begin waits for readiness while keeping the admission fence leased.
// Executor updates require a positive quiescence result.
func Begin(home, part string, allowSelfExec bool) (release func(), err error) {
	var conn net.Conn
	if part == "executor" && allowSelfExec {
		conn, err = net.DialTimeout("unix", socketPath(home, activate), time.Second)
	}
	if conn == nil && (err == nil || listenerAbsent(err)) {
		conn, err = net.DialTimeout("unix", socketPath(home, part), time.Second)
	}
	if listenerAbsent(err) {
		if part == "executor" {
			return nil, fmt.Errorf("executor update drain unavailable: %w", err)
		}
		log.Printf("%s: update drain unavailable, service stopped or release does not support draining", part)
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	r := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if ack, err := r.ReadSlice('\n'); err != nil || string(ack) != "draining\n" {
		return nil, fmt.Errorf("update drain fence not acknowledged (read error: %v)", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(grace + time.Second))
	result, err := r.ReadSlice('\n')
	if err != nil {
		return nil, fmt.Errorf("update drain result unavailable: %w", err)
	}
	switch string(result) {
	case "ready\n":
		log.Printf("%s: update drain completed", part)
	case "timeout\n":
		log.Printf("%s: update drain grace expired after %s", part, grace)
		if part == "executor" {
			// Older listeners only send timeout. The existing read deadline also
			// bounds the wait for their optional second line.
			if detail, err := r.ReadSlice('\n'); err == nil && len(detail) > 1 {
				return nil, fmt.Errorf("%w: %s", ErrBusy, strings.TrimSpace(string(detail)))
			}
			return nil, ErrBusy
		}
	default:
		return nil, errors.New("invalid update drain result")
	}
	return func() { _ = conn.Close() }, nil
}

func listenerAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}
