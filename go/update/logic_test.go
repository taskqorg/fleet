package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Logic check L10: a wrong signature, digest or source or an older version is refused, and three unhealthy starts restore
// the previous release. The fixture serves the releases from memory over loopback; the clock is injected.
func TestUpdater(t *testing.T) {
	const old, next, older = "1.261204.8", "1.261204.12", "1.261203.9"
	for _, c := range []struct {
		name, target string
		spoil        func(f *fixture)
		unhealthy    int // failed checks after the switch; -1: every check
		noNetwork    bool
		state        string
		refused      string
		restarts     int
	}{
		{name: "good release", target: next, state: "ok", restarts: 1},
		{name: "wrong signature", target: next, state: "refused", refused: "provenance",
			spoil: func(f *fixture) {
				at := "/download/v" + next + "/SHA256SUMS"
				f.files[at+".sig"] = ed25519.Sign(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize)), f.files[at])
			}},
		{name: "wrong digest", target: next, state: "refused", refused: "checksum",
			spoil: func(f *fixture) {
				at := "/download/v" + next + "/SHA256SUMS"
				sums, sig := f.files[at], f.files[at+".sig"]
				f.release(next, 1) // another archive under the signed sums
				f.files[at], f.files[at+".sig"] = sums, sig
			}},
		{name: "older version", target: older},
		{name: "slow start", target: next, unhealthy: 1, state: "ok", restarts: 1},
		{name: "healthy at the third start", target: next, unhealthy: 5, state: "ok", restarts: 3},
		{name: "unhealthy", target: next, unhealthy: -1, state: "refused", refused: "unhealthy", restarts: 4}, // 2026-12-04
		{name: "host without network", target: next, unhealthy: -1, noNetwork: true, state: "pending", restarts: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			for _, ver := range []string{old, next, older} {
				f.release(ver, 0)
			}
			if r := f.run(old); r == nil || r.State != "ok" {
				t.Fatalf("baseline: %+v", r)
			}
			if c.spoil != nil {
				c.spoil(f)
			}
			now := time.Unix(1796057900, 0)
			f.u.now = func() time.Time { now = now.Add(time.Second); return now }
			f.u.window, f.u.tick, f.restarts = 1500*time.Millisecond, 0, 0 // two checks for each start
			checks := 0
			f.p.health = func(ver string) probe {
				if checks++; ver == next && (c.unhealthy < 0 || checks <= c.unhealthy) {
					if c.noNetwork {
						return waiting
					}
					return down
				}
				return up
			}
			r := f.run(c.target)
			state, current := "", old
			if r != nil {
				state = string(r.State)
			}
			if c.state == "ok" || c.state == "pending" {
				current = next
			}
			if state != c.state || f.p.st.Refused[c.target] != c.refused || f.current() != current || f.restarts != c.restarts {
				t.Fatalf("%+v, refused %v, current %s, %d restarts", r, f.p.st.Refused, f.current(), f.restarts)
			}
			if c.refused != "" && f.run(c.target) != nil {
				t.Fatal("a refused release was tried again")
			}
		})
	}
	t.Run("drain: pending names the launch, a starting poller is probed", func(t *testing.T) {
		f := newFixture(t)
		f.release(old, 0)
		f.release(next, 0)
		if r := f.run(old); r == nil || r.State != "ok" {
			t.Fatalf("baseline: %+v", r)
		}
		home, err := os.MkdirTemp("/tmp", "fleet-updater-") // keep the Unix socket path short
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(home)
		dir := filepath.Join(home, ".fleet-update")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		f.p.drainHome, f.p.selfExec = home, true
		// The poller's restart socket after an in-place replacement: the file is there and nobody listens yet.
		starting, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "executor.sock"), Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		starting.SetUnlinkOnClose(false)
		starting.Close()
		now := time.Unix(1796057900, 0)
		f.u.now = func() time.Time { now = now.Add(time.Second); return now } // the wait for the replacement ends before its first check
		for _, detail := range []string{"", "launch execution (worker unconfirmed)\n", "ready"} {
			answer := "draining\ntimeout\n" + detail
			if detail == "ready" {
				answer = "draining\nready\n"
			}
			ln, err := net.Listen("unix", filepath.Join(dir, "activate.sock"))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				conn, err := ln.Accept()
				if err == nil {
					_, err = conn.Write([]byte(answer))
					conn.Close()
				}
				done <- err
			}()
			before := f.restarts
			r := f.run(next)
			ln.Close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if detail == "ready" {
				if r == nil || r.State != "ok" || f.current() != next || f.restarts != before {
					t.Fatalf("a replaced poller that is still starting: %+v, current %s, restarts %d, want ok without a restart", r, f.current(), f.restarts-before)
				}
				continue
			}
			want := "executor work is draining"
			if detail != "" {
				want += ": " + detail[:len(detail)-1]
			}
			if r == nil || r.State != "pending" || r.Error == nil || *r.Error != want || f.current() != old || f.restarts != before {
				t.Fatalf("pending result %+v, current %s, restarts %d, want reason %q without switching", r, f.current(), f.restarts-before, want)
			}
		}
	})
	// A start is healthy only when the new release itself answers.
	f := newFixture(t)
	f.files["/health"], f.files["/gateway"] = []byte(`{"database":"ok","version":"`+next+`"}`), nil
	f.u.coordURL, f.u.gatewayURL, f.u.guardURL = f.u.base+"/health", f.u.base+"/gateway", ""
	signal := filepath.Join(t.TempDir(), "update.json")
	if err := os.WriteFile(signal, []byte(`{"running":"`+next+`","pollOk":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for ver, want := range map[string]probe{next: up, old: down} {
		if got, _ := executorHealth(signal, ver); got != want || (f.u.coordinatorHealth(ver) == nil) != (want == up) {
			t.Errorf("%s expected while %s answers: executor %v, coordinator %v", ver, next, got, f.u.coordinatorHealth(ver))
		}
	}
	if err := os.WriteFile(signal, []byte(`{"running":"`+next+`","pollError":"network"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := executorHealth(signal, next); got != waiting {
		t.Errorf("an executor without network reads as %v", got)
	}
	sum := sha256.Sum256(nil)
	var ref refusal
	if _, err := newFixture(t).u.stageCandidate("cli", "codex", t.TempDir(),
		[]byte(`{"version":"1.0.0","url":"https://foreign.example/codex","sha256":"`+hex.EncodeToString(sum[:])+`"}`)); !errors.As(err, &ref) {
		t.Fatalf("a proposed CLI from a foreign source: %v", err)
	}
}
