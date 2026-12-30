package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"fleet/phaseadmission"
)

// heavyCommandJournal uses the admission journal of the actual physical host.
// Every executor competing for that machine must use the same file. There is
// no fallback to an execution-private journal.
type heavyCommandJournal struct {
	db           *sql.DB
	path         string
	enabled      bool
	onMemoryBusy func(context.Context, heavyMemoryRefusal)
}

type heavyMemoryRefusal struct {
	ticket     phaseadmission.Ticket
	boundary   string
	deficit    uint64
	free       uint64
	freshUntil time.Time
}

func (j heavyCommandJournal) write(ctx context.Context, fn func(*sql.Conn) error) error {
	if j.db == nil {
		return errors.New("host admission journal unavailable")
	}
	conn, err := j.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	// Cancellation of the original request must still drop the writer fence.
	defer conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	if err := fn(conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(context.WithoutCancel(ctx), "COMMIT")
	return err
}

func (j heavyCommandJournal) prepare(ctx context.Context, ticket phaseadmission.Ticket, demand phaseadmission.Demand, maxAge time.Duration, sample func(map[phaseadmission.Ticket]string) (phaseadmission.Sample, error)) (phaseadmission.HostResult, error) {
	var answer phaseadmission.HostResult
	var refusal heavyMemoryRefusal
	if !j.enabled {
		return answer, phaseadmission.ErrDisabled
	}
	err := j.write(ctx, func(conn *sql.Conn) error {
		var state string
		var storedDemand, storedAnswer sql.NullString
		err := conn.QueryRowContext(ctx, `SELECT state, demand, answer FROM heavy_command_reservation
			WHERE request_id=? AND generation=? AND round=?`, ticket.ID, ticket.Generation, ticket.Round).Scan(&state, &storedDemand, &storedAnswer)
		if err == nil {
			if state == "released" {
				answer.Result = phaseadmission.Released
				return nil
			}
			var original phaseadmission.Demand
			if err := json.Unmarshal([]byte(storedDemand.String), &original); err != nil {
				return err
			}
			if original != demand {
				return errors.New("heavy command ticket reused with different demand")
			}
			return json.Unmarshal([]byte(storedAnswer.String), &answer)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		live, scopes, err := liveHeavyReservations(ctx, conn)
		if err != nil {
			return err
		}
		reading, err := sample(scopes)
		if err != nil {
			answer = phaseadmission.HostResult{Result: phaseadmission.Unmeasured, Condition: "await host and work group sample"}
		} else {
			answer = phaseadmission.Fit(demand, live, reading, time.Now(), maxAge)
			if answer.Result == phaseadmission.Busy && answer.Condition == phaseadmission.AwaitMemoryCondition {
				refusal = heavyMemoryRefusal{ticket, reading.LimitPath, demand.Bytes - answer.Remaining, answer.Free, answer.FreshUntil}
			}
		}
		state = "refused"
		if answer.Result == phaseadmission.Prepared {
			state = "prepared"
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO heavy_command_reservation(request_id,generation,round,state,demand,answer,changed_at)
			VALUES(?,?,?,?,?,?,?)`, ticket.ID, ticket.Generation, ticket.Round, state, enc(demand), enc(answer), nowMs())
		return err
	})
	if err == nil && j.onMemoryBusy != nil && refusal.deficit != 0 {
		j.onMemoryBusy(ctx, refusal)
	}
	return answer, err
}

func liveHeavyReservations(ctx context.Context, conn *sql.Conn) (map[phaseadmission.Ticket]phaseadmission.Demand, map[phaseadmission.Ticket]string, error) {
	rows, err := conn.QueryContext(ctx, `SELECT request_id,generation,round,demand,CASE WHEN pid IS NOT NULL THEN scope ELSE '' END FROM heavy_command_reservation
		WHERE state IN ('prepared','start-intent')`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	live := make(map[phaseadmission.Ticket]phaseadmission.Demand)
	scopes := make(map[phaseadmission.Ticket]string)
	for rows.Next() {
		var ticket phaseadmission.Ticket
		var raw, scope string
		var demand phaseadmission.Demand
		if err := rows.Scan(&ticket.ID, &ticket.Generation, &ticket.Round, &raw, &scope); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal([]byte(raw), &demand); err != nil {
			return nil, nil, err
		}
		live[ticket] = demand
		if scope != "" {
			scopes[ticket] = scope
		}
	}
	return live, scopes, rows.Err()
}

// stageStart records a grant before spawn. Only scopes whose child must call
// recordLaunch can retry a staged start after losing the launcher.
func (j heavyCommandJournal) stageStart(ctx context.Context, ticket phaseadmission.Ticket, scope string, retryScopedLaunch bool) (bool, error) {
	if !j.enabled {
		return false, phaseadmission.ErrDisabled
	}
	if scope == "" {
		return false, errors.New("missing heavy command process scope")
	}
	var allowed bool
	err := j.write(ctx, func(conn *sql.Conn) error {
		now := nowMs()
		r, err := conn.ExecContext(ctx, `UPDATE heavy_command_reservation SET state='start-intent',scope=?,
			start_intent_at=coalesce(start_intent_at,?),changed_at=coalesce(start_intent_at,?)
			WHERE request_id=? AND generation=? AND round=? AND pid IS NULL
			AND closing_at IS NULL
			AND (state='prepared' OR (? AND state='start-intent' AND scope=?))`,
			scope, now, now, ticket.ID, ticket.Generation, ticket.Round, retryScopedLaunch, scope)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		allowed = n == 1
		return err
	})
	return allowed && err == nil, err
}

type heavyCommandLaunch struct {
	Scope    string
	PID      int
	Identity string
}

func (j heavyCommandJournal) recordLaunch(ctx context.Context, ticket phaseadmission.Ticket, launch heavyCommandLaunch) error {
	if launch.PID <= 0 || launch.Identity == "" {
		return errors.New("heavy command process identity unavailable")
	}
	return j.write(ctx, func(conn *sql.Conn) error {
		result, err := conn.ExecContext(ctx, `UPDATE heavy_command_reservation SET pid=?,process_identity=?,changed_at=?
			WHERE request_id=? AND generation=? AND round=? AND state='start-intent' AND scope=? AND pid IS NULL
			AND closing_at IS NULL`,
			launch.PID, launch.Identity, nowMs(), ticket.ID, ticket.Generation, ticket.Round, launch.Scope)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err == nil && n == 0 {
			return errors.New("heavy command start intent changed")
		}
		return err
	})
}

// Do not settle locally when the owner disappears. Seal before touching the
// scope and keep the demand visible to all later prepare observations.
func (j heavyCommandJournal) fenceStart(ctx context.Context, ticket phaseadmission.Ticket) (string, error) {
	var scope string
	err := j.write(ctx, func(conn *sql.Conn) error {
		err := conn.QueryRowContext(ctx, `UPDATE heavy_command_reservation SET closing_at=coalesce(closing_at,?)
			WHERE request_id=? AND generation=? AND round=? AND state IN ('prepared','start-intent')
			RETURNING coalesce(scope,'')`, nowMs(), ticket.ID, ticket.Generation, ticket.Round).Scan(&scope)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return scope, err
}

// release seals the ticket against a delayed prepare or start. For an intent,
// only the trusted process owner can prove cleanup or fenced non-start. Proof
// must also fence a launcher that has claimed the intent but has yet to spawn.
func (j heavyCommandJournal) release(ctx context.Context, ticket phaseadmission.Ticket, prove func(heavyCommandLaunch) (bool, error)) (bool, error) {
	var released bool
	var proofErr error
	err := j.write(ctx, func(conn *sql.Conn) error {
		var launch heavyCommandLaunch
		err := conn.QueryRowContext(ctx, `SELECT scope,coalesce(pid,0),coalesce(process_identity,'') FROM heavy_command_reservation
			WHERE request_id=? AND generation=? AND round=? AND state='start-intent'`,
			ticket.ID, ticket.Generation, ticket.Round).Scan(&launch.Scope, &launch.PID, &launch.Identity)
		if err == nil {
			_, err := conn.ExecContext(ctx, `UPDATE heavy_command_reservation SET closing_at=coalesce(closing_at,?)
				WHERE request_id=? AND generation=? AND round=?`, nowMs(), ticket.ID, ticket.Generation, ticket.Round)
			if err != nil || prove == nil {
				return err
			}
			ok, err := prove(launch)
			if err != nil || !ok {
				// Keep the fence even when stopping or inspecting the scope
				// fails. A later cleanup pass can reconcile the same ticket.
				proofErr = err
				return nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO heavy_command_reservation(request_id,generation,round,state,changed_at)
			VALUES(?,?,?,'released',?) ON CONFLICT(request_id,generation,round) DO UPDATE
			SET state='released',changed_at=excluded.changed_at WHERE state<>'released'`,
			ticket.ID, ticket.Generation, ticket.Round, nowMs())
		released = err == nil
		return err
	})
	return released && err == nil, errors.Join(err, proofErr)
}

// releasedLaunch reads the sealed record; release retains PID and birth
// identity even after the host has proved its scope empty.
func (j heavyCommandJournal) releasedLaunch(ctx context.Context, ticket phaseadmission.Ticket) (bool, error) {
	var recorded bool
	err := j.db.QueryRowContext(ctx, `SELECT pid IS NOT NULL AND coalesce(process_identity,'')<>''
		FROM heavy_command_reservation WHERE request_id=? AND generation=? AND round=? AND state='released'`,
		ticket.ID, ticket.Generation, ticket.Round).Scan(&recorded)
	return recorded, err
}
