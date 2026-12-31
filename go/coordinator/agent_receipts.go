package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/coordinator/db"
	"fleet/obs"
)

// The executor already journals this identity before sending. Commit its acknowledgment with the mutation.
func agentReceipt(q *Request, key *string, execution, operation string, payload any, run func() (any, error)) (any, error) {
	if key == nil || *key == "" {
		return run()
	} // Older hosts did not send identities.
	digest := frameHash(payload)
	span := obs.From(q.ctx())
	if out, found, err := agentReceiptReplay(q, *key, execution, operation, digest); found || err != nil {
		return out, err
	}
	out, err := run()
	if err != nil {
		return nil, err
	}
	write := time.Now()
	err = q.db().ReceiptInsert(q.ctx(), db.ReceiptInsertParams{ID: *key, ExecutionID: execution, DirectingEmail: q.person.Email, Operation: operation,
		PayloadSha: digest, Result: jsonBytes(out), Authority: jsonBytes(q.person)})
	span.Set("fleet.coordinator_receipt_write_ms", strconv.FormatInt(time.Since(write).Milliseconds(), 10))
	if err != nil {
		span.Set("fleet.coordinator_receipt", "write_failed")
	} else if span != nil {
		written := time.Now()
		span.Set("fleet.coordinator_receipt", "unconfirmed")
		afterCommit(q, func() {
			span.Set("fleet.coordinator_receipt_commit_ms", strconv.FormatInt(time.Since(written).Milliseconds(), 10))
			span.Set("fleet.coordinator_receipt", "committed")
		})
	}
	return out, err
}

// Withhold old data after a revocation, even for an operation whose target is implicit in its body.
func receiptAuthority(current, previous *Person) bool {
	if fullAccess(current) {
		return true
	}
	if fullAccess(previous) {
		return false
	}
	for _, role := range previous.Roles {
		if !slices.Contains(current.Roles, role) {
			return false
		}
	}
	for _, grant := range previous.Grants {
		if !slices.Contains(current.Grants, grant) {
			return false
		}
	}
	return true
}

// agentReceiptReplay answers a key whose mutation already committed: its exact stored result, or the identity conflict
// and authority refusals. found false: no receipt, the caller runs the mutation. It only reads, so a read transaction
// can serve it ahead of the write lock queue (ops.go runOp).
func agentReceiptReplay(q *Request, key, execution, operation, digest string) (any, bool, error) {
	span := obs.From(q.ctx())
	lookup := time.Now()
	prior, err := q.db().ReceiptOf(q.ctx(), key)
	span.Set("fleet.coordinator_receipt_lookup_ms", strconv.FormatInt(time.Since(lookup).Milliseconds(), 10))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if prior.ExecutionID != execution || prior.DirectingEmail != q.person.Email || prior.Operation != operation || prior.PayloadSha != digest {
		return nil, true, fail(409, "Agent tool request identity conflict")
	}
	var previous Person
	if err := json.Unmarshal(prior.Authority, &previous); err != nil {
		return nil, true, err
	}
	if !receiptAuthority(q.person, &previous) {
		return nil, true, fail(403, "Request already committed; current authority no longer permits its acknowledgment. Do not repeat the mutation")
	}
	span.Set("fleet.coordinator_receipt", "reused")
	if operation == "task_create" {
		var priorTask struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(prior.Result, &priorTask); err != nil {
			return nil, true, err
		}
		requirements, err := normalizeCompletionRequirements(recOf(q.body)["completionRequirements"])
		if err != nil {
			return nil, true, fail(400, "Expected completionRequirements as a JSON object")
		}
		experiment, err := taskCreateExperiment(requirements)
		if err != nil {
			return nil, true, err
		}
		out, err := readTaskCreateReply(q, priorTask.ID, false, experiment)
		return out, true, err
	}
	return json.RawMessage(prior.Result), true, nil
}
