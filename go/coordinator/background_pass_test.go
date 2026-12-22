package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Requirement: pass.read-tokens revokes expired idle read tokens without waiting on GLOBAL lock contention,
// while preserving readTokenGrace for in-use tokens.
func TestReadTokensEndRevokesWhileGlobalHeld(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Setenv("FLEET_GATEWAY_DIR", "")

	expiredExec := "github-read:expired-fixture"
	graceExec := "github-read:grace-fixture"
	expiredKey := "github fleet coordinator-expired-fixture"
	lifecycleSQL(t, e, `INSERT INTO run_token (id,execution_id,step)
		VALUES ('tok-expired',$1,true), ('tok-grace',$2,true)`, expiredExec, graceExec)

	holderCtx, cancelHolder := context.WithCancel(e.ctx)
	held := make(chan struct{})
	release := make(chan struct{})
	holderErr := make(chan error, 1)
	go func() {
		holderErr <- e.ownerStore.Write(holderCtx, nil, []string{GLOBAL}, func(*Request) error {
			close(held)
			<-release
			return nil
		})
	}()
	acquired := false
	holderDone := false
	t.Cleanup(func() {
		if !acquired {
			cancelHolder()
		}
		close(release)
		if !holderDone {
			if err := <-holderErr; err != nil && (acquired || !errors.Is(err, context.Canceled)) {
				t.Errorf("GLOBAL holder exited with error: %v", err)
			}
		}
		cancelHolder()
	})
	select {
	case <-held:
		acquired = true
	case err := <-holderErr:
		holderDone = true
		t.Fatalf("GLOBAL holder failed before acquiring lock: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting to acquire GLOBAL lock")
	}

	now := time.Now()
	readTokMu.Lock()
	readTokEnds[expiredExec] = &readToken{token: "t-exp", exec: expiredExec, until: now.Add(-time.Second), users: 0}
	readToks[expiredKey] = readTokEnds[expiredExec]
	readTokEnds[graceExec] = &readToken{token: "t-grace", exec: graceExec, until: now.Add(-time.Second), users: 1}
	readTokMu.Unlock()
	t.Cleanup(func() {
		readTokMu.Lock()
		delete(readTokEnds, expiredExec)
		delete(readTokEnds, graceExec)
		delete(readToks, expiredKey)
		readTokMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(e.ctx, time.Second)
	defer cancel()
	if err := readTokensEnd(ctx, e.app); err != nil {
		t.Fatalf("readTokensEnd while GLOBAL held: %v", err)
	}

	var expiredRevoked, graceRevoked bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT revoked_at IS NOT NULL FROM run_token WHERE id='tok-expired'),
		(SELECT revoked_at IS NOT NULL FROM run_token WHERE id='tok-grace')`).Scan(&expiredRevoked, &graceRevoked); err != nil {
		t.Fatal(err)
	}
	if !expiredRevoked || graceRevoked {
		t.Fatalf("revoked state: expired=%t (want true) grace=%t (want false)", expiredRevoked, graceRevoked)
	}
	readTokMu.Lock()
	_, expStill := readTokEnds[expiredExec]
	_, expCached := readToks[expiredKey]
	_, graceStill := readTokEnds[graceExec]
	readTokMu.Unlock()
	if expStill || expCached || !graceStill {
		t.Fatalf("in-memory state: expStill=%t expCached=%t graceStill=%t", expStill, expCached, graceStill)
	}
}
