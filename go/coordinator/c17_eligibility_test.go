package main

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

func c17StatementCalls(rec *recordingTx, name string) int64 {
	for sql, statement := range rec.by {
		if strings.HasPrefix(sql, "-- name: "+name+" ") {
			return statement.calls
		}
	}
	return 0
}

type failingStallPublicationProbe struct{ *recordingTx }

func (tx *failingStallPublicationProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: TaskStallHasPublicationPrerequisite ") {
		tx.note(sql, args)
		return nil, errors.New("invented prerequisite read failure")
	}
	return tx.recordingTx.Query(ctx, sql, args...)
}

type failingDiagnosticBotInputs struct{ *recordingTx }

func (tx *failingDiagnosticBotInputs) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: BotAuthorityInputs ") {
		tx.note(sql, args)
		return nil, errors.New("invented diagnostic bot lookup failure")
	}
	return tx.recordingTx.Query(ctx, sql, args...)
}
