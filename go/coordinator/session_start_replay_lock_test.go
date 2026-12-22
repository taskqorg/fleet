package main

import (
	"sync"
	"testing"

	"fleet/contract"
)

// Two concurrent session_start calls with one requestId open one session and both answer it: the request receipt
// serializes them in the database (the concurrent case of the deleted TestFleetReviewPlacement).
func TestSessionStartConcurrentReplayOpensOneSession(t *testing.T) {
	e := openTestCoordinator(t, false)
	var got [2]contract.SessionStartReply
	var group sync.WaitGroup
	for i := range got {
		group.Go(func() {
			e.opInto(t, "session_start", doc{"projectId": "hello-world", "profileId": "coding-worker", "requestId": "concurrent-replay", "text": "Invented"}, e.ownerHeaders(), &got[i])
		})
	}
	group.Wait()
	var sessions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM session WHERE project_id='hello-world'`).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if got[0].SessionId == "" || got[0].SessionId != got[1].SessionId || sessions != 1 {
		t.Fatalf("concurrent replay: %q and %q, %d sessions", got[0].SessionId, got[1].SessionId, sessions)
	}
}
