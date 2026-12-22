package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPollCommandRefusal(t *testing.T) {
	for _, c := range []struct {
		err     error
		reason  string
		outcome pollCommandOutcome
	}{
		{fail(403, "Pipeline connection or tool is no longer granted"), "refused: Pipeline connection or tool is no longer granted", pollStopsCommand},
		{fail(404, "Not found"), "handoff failed: Not found", pollStopsCommand},
		{fail(409, "Pipeline plan changed before this transition"), "", pollRetriesCommand},
		{fail(500, "Delegation of a child execution not found"), "", pollRetriesCommand},
		{fail(503, "store unreachable"), "", pollRetriesCommand},
		{fail(429, "busy"), "", pollRetriesCommand},
		{fmt.Errorf("read: connection reset"), "", pollRetriesCommand},
		{&pgconn.PgError{Code: "23503"}, "", pollRetriesCommand},
		{&pgconn.PgError{Code: "42703"}, "", pollRetriesCommand},
		{&pgconn.PgError{Code: "23505"}, "", pollRetriesCommand},
		{&pgconn.PgError{Code: "40001"}, "", pollFails},
		{&pgconn.PgError{Code: "40P01"}, "", pollFails},
		{&pgconn.PgError{Code: "55P03"}, "", pollRetriesCommand},
		{&pgconn.PgError{Code: "22P02"}, "", pollRetriesCommand},
		{&pgconn.PgError{Code: "42501"}, "", pollRetriesCommand}, // in the unscoped poll, a missing grant is the coordinator's bug
		{fail(422, "Invalid stored input"), "", pollRetriesCommand},
		{fmt.Errorf("wrapped: %w", context.Canceled), "", pollFails},
	} {
		if reason, outcome := pollCommandRefusal(c.err); reason != c.reason || outcome != c.outcome {
			t.Errorf("%v: %q %v, want %q %v", c.err, reason, outcome, c.reason, c.outcome)
		}
	}
}
