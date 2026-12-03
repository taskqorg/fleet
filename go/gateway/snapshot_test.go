//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fleet/contract"

	"golang.org/x/sys/unix"
)

// Hold an older refresh in key loading while the snapshot revokes a run. A second
// refresh must wait for adoption and then leave the revoked state in force.
func TestSnapshotConcurrentRevocation(t *testing.T) {
	const key = "invented-refresh-key"
	f := &fixture{t: t, dir: t.TempDir()}
	c := &config{Snapshot: filepath.Join(f.dir, "snapshot.json"), KeysDir: filepath.Join(f.dir, "keys"), StateDir: filepath.Join(f.dir, "state")}
	keyDir := filepath.Join(c.KeysDir, "tavily")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const existing = "invented-existing-key"
	if err := os.WriteFile(filepath.Join(keyDir, fp(existing)), []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	initial := testSnapshot("https://fixture.test", []keyState{{existing, "active"}}, []string{testToken}, "all")
	f.write(initial)
	g, err := newGateway(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(keyDir, fp(key))
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	f.write(testSnapshot("https://fixture.test", []keyState{{key, "active"}}, []string{testToken}, "all"))
	refresh := func() <-chan struct{} {
		done := make(chan struct{})
		go func() {
			g.refresh(true)
			close(done)
		}()
		return done
	}
	older := refresh()
	var writer *os.File
	deadline := time.Now().Add(3 * time.Second)
	for {
		writer, err = os.OpenFile(path, os.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.ENXIO) || time.Now().After(deadline) {
			t.Fatalf("waiting for the older refresh to read the key: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	defer writer.Close()
	if g.refreshLock.TryLock() {
		g.refreshLock.Unlock()
		t.Error("the old snapshot finished its refresh lock before adoption")
	}

	initial["tokens"] = []contract.GatewayRunToken{{Sha256: sha(testToken), ExecutionId: "exec-1", Connections: []string{}}}
	f.write(initial)
	newer := refresh()
	if _, err := writer.WriteString(key); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan struct{}{older, newer} {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("snapshot refresh did not complete")
		}
	}
	if current := g.snapshot.Load().tokens[sha(testToken)]; current == nil || contains(current.Connections, "tavily") {
		t.Fatal("a concurrent refresh restored the revoked token")
	}
}
