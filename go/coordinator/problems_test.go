package main

import (
	"testing"
	"time"
)

// Requirement: a machine identity's change never asks a holder to acknowledge it (OR-71); site-agents' row has no
// Access common name, only a name that is not an e-mail (live 2026-11-26: Q-ALL-1437..1439 from hosts_update).
func TestMachineIdentity(t *testing.T) {
	for _, c := range []struct {
		p    Person
		want bool
	}{{Person{Email: "site-agents"}, true}, {Person{Email: "x@y.z", AccessCommonName: "abc"}, true}, {Person{Email: "x@y.z"}, false}} {
		if got := c.p.machine(); got != c.want {
			t.Errorf("%+v: machine %v, want %v", c.p, got, c.want)
		}
	}
}

// The pure rules the Problems readers apply (fleet-system-management.md, Problems): a reader is unavailable when
// stopped, paused, or silent past the threshold with no action; only a person's pause (an e-mail actor) is a
// person's; a deadline clock never starts before this coordinator did, so a deploy causes no burst; the quiet-watch
// close note names the configured term and the last event.
func TestProblemReaderRules(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name                       string
		paused, stopped, hasAction bool
		since                      time.Time
		want                       string
	}{
		{"stopped wins", true, true, false, now.Add(-time.Hour), "stopped"},
		{"paused", true, false, true, time.Time{}, "paused"},
		{"silent past the threshold", false, false, false, now.Add(-time.Hour), "silent"},
		{"silent exactly at the threshold", false, false, false, now.Add(-30 * time.Minute), "silent"},
		{"quiet within the threshold", false, false, false, now.Add(-29 * time.Minute), ""},
		{"an action keeps it available", false, false, true, now.Add(-time.Hour), ""},
		{"never seen", false, false, false, time.Time{}, ""},
	} {
		if got := readerUnavailableReason(c.paused, c.stopped, c.hasAction, c.since, now, 30*time.Minute); got != c.want {
			t.Errorf("%s: reason %q, want %q", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		paused bool
		by     string
		want   bool
	}{{true, "owner@trial.test", true}, {true, "fleet:burst", false}, {true, "execution:abc", false}, {true, "", false}, {false, "owner@trial.test", false}} {
		if got := botPausedByPerson(c.paused, c.by); got != c.want {
			t.Errorf("paused=%v by %q: person=%v, want %v", c.paused, c.by, got, c.want)
		}
	}
	if got := limitClockStart(coordinatorStart.Add(-time.Hour)); !got.Equal(coordinatorStart) {
		t.Errorf("progress before start counts from %s, want the coordinator start", got)
	}
	if later := coordinatorStart.Add(time.Hour); !limitClockStart(later).Equal(later) {
		t.Errorf("progress after start moved to %s", limitClockStart(later))
	}
	if got, want := quietWatchNote(36*time.Hour, now), "Closed as quiet-watch: no event in the watch term of 36h0m0s. Last event 2026-12-01T12:00:00Z."; got != want {
		t.Errorf("note %q, want %q", got, want)
	}
}
