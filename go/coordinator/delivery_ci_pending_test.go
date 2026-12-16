package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestCIPendingStall(t *testing.T) {
	ended := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	latest := db.TaskAcceptanceExecutionRow{EndedAt: &ended}
	sha := strings.Repeat("a", 40)
	base := deliveryRecoveryObservation{head: sha, url: "https://example.test/pull/7", running: true}
	for _, c := range []struct {
		name   string
		mutate func(*deliveryRecoveryObservation)
		latest db.TaskAcceptanceExecutionRow
		want   bool
	}{
		{"pending 59 minutes", func(o *deliveryRecoveryObservation) { o.readAt = ended.Add(59 * time.Minute) }, latest, false},
		{"pending 60 minutes", func(o *deliveryRecoveryObservation) { o.readAt = ended.Add(60 * time.Minute) }, latest, true},
		{"queued 90 minutes", func(o *deliveryRecoveryObservation) {
			o.running, o.queued, o.readAt = false, true, ended.Add(90*time.Minute)
		}, latest, true},
		{"result reported", func(o *deliveryRecoveryObservation) { o.running, o.readAt = false, ended.Add(3 * time.Hour) }, latest, false},
		{"draft", func(o *deliveryRecoveryObservation) { o.draft, o.readAt = true, ended.Add(3 * time.Hour) }, latest, false},
		{"run still open", func(o *deliveryRecoveryObservation) { o.readAt = ended.Add(3 * time.Hour) }, db.TaskAcceptanceExecutionRow{}, false},
	} {
		o := base
		c.mutate(&o)
		since, reason, ok := ciPendingStall(o, c.latest)
		if ok != c.want {
			t.Fatalf("%s: stalled = %v, want %v", c.name, ok, c.want)
		}
		if ok && (!since.Equal(ended) || !strings.Contains(reason, o.url) || !strings.Contains(reason, sha)) {
			t.Fatalf("%s: since %v reason %q", c.name, since, reason)
		}
	}
}

// A worker that only waits for CI ends its run instead of sleeping.
func TestCodingWorkerEndsRunWhileCIPending(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "config", "agents", "coding-worker.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Do not sleep or poll while CI runs", "waiting for CI", "request_merge right after mark_ready"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("coding-worker instructions lack %q", want)
		}
	}
}
