package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestLiveCheckAttestationPredicate(t *testing.T) {
	now := time.Now()
	installed := now.Add(-time.Hour)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	base := func() db.TaskLiveCheckAttestation {
		return db.TaskLiveCheckAttestation{
			Outcome:          "affirmative",
			Complete:         true,
			RecordedBy:       testOwnerEmail,
			Observed:         "Read live status on deployed release",
			InstalledVersion: "v1.2.3",
			CheckedAt:        at(-time.Minute),
		}
	}
	for name, c := range map[string]struct {
		mutate func(*db.TaskLiveCheckAttestation, *liveCheckSubject)
		want   bool
	}{
		"eligible":               {func(*db.TaskLiveCheckAttestation, *liveCheckSubject) {}, true},
		"at install":             {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = &installed }, true},
		"partial":                {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Outcome = "partial" }, false},
		"failed":                 {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Outcome = "failed" }, false},
		"incomplete":             {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Complete = false }, false},
		"blank recordedBy":       {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.RecordedBy = "   " }, false},
		"blank observed":         {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.Observed = " " }, false},
		"blank installedVersion": {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.InstalledVersion = "" }, false},
		"no checkedAt":           {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = nil }, false},
		"future":                 {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = at(time.Hour) }, false},
		"before install":         {func(a *db.TaskLiveCheckAttestation, _ *liveCheckSubject) { a.CheckedAt = at(-2 * time.Hour) }, false},
		"no install time":        {func(_ *db.TaskLiveCheckAttestation, s *liveCheckSubject) { s.installedAt = time.Time{} }, false},
	} {
		a, s := base(), liveCheckSubject{installedAt: installed, now: now}
		c.mutate(&a, &s)
		if got := liveCheckAttestationCounts(a, s); got != c.want {
			t.Errorf("%s: liveCheckAttestationCounts = %v, want %v", name, got, c.want)
		}
	}
}
