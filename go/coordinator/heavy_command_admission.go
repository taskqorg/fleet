package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/phaseadmission"
)

func init() { hostRoute(contract.RouteHeavyCommand, heavyCommandRoute) }

// The fixed renderer runs outside the executor's owned ticket scope. Read
// the group's decision in the dispatch transaction before handing out a permit.
func heavyCommandEnabledOnHost(q *Request, host string) (bool, error) {
	group, err := q.db().HeavyCommandGroupForHost(q.ctx(), host)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	raw, err := q.db().HeavyCommandGroupLock(q.ctx(), group)
	if err != nil {
		return false, err
	}
	var mode struct{ Enabled bool }
	if err := json.Unmarshal(raw, &mode); err != nil {
		return false, err
	}
	return mode.Enabled, nil
}

func heavyCommandRoute(q *Request, req *contract.HeavyCommandRequest) (contract.HeavyCommandReply, error) {
	out := contract.HeavyCommandReply{Work: []contract.HeavyCommandWork{}}
	host := q.hostID()
	if req.HostId != host {
		return out, fail(403, "Host rejected")
	}
	group, err := connDB(q.ctx(), q.app).HeavyCommandGroupForHost(q.ctx(), host)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	var ticket phaseadmission.Ticket
	if req.Ticket != nil {
		if req.Ticket.RequestId == "" || req.Ticket.Generation <= 0 || req.Ticket.Round < 0 {
			return out, fail(400, "Invalid heavy command ticket")
		}
		ticket = phaseadmission.Ticket{
			Key:   phaseadmission.Key{ID: req.Ticket.RequestId, Generation: uint64(req.Ticket.Generation)},
			Round: uint64(req.Ticket.Round),
		}
	}
	apply := func(tx *Request, queue *phaseadmission.Queue) error {
		now := time.Now().UTC()
		reply := contract.HeavyCommandReply{Enabled: queue.Enabled, Work: []contract.HeavyCommandWork{}}
		readMoved := false
		execution := deref(req.ExecutionId)
		passive := req.ExecutionId == nil
		if passive {
			// Use a different namespace from real execution IDs. The origin host is
			// still checked by Command when a client reads or stops the ticket.
			execution = "browser-readiness:" + ticket.ID
		}
		switch req.Action {
		case "poll":
		case "resample":
			queue.ResampleWaiting(host, now)
		case "submit":
			if !queue.Enabled {
				// A retry may be recovering an already granted ticket while its group drains.
				break
			}
			if req.Ticket == nil || ticket.Round != 0 || execution == "" || deref(req.Continuation) == "" {
				return fail(400, "Expected heavy command identity and continuation")
			}
			purpose := deref(req.Purpose)
			if purpose != "" && (purpose != contract.QuestionsZoomPurpose || passive || len(req.Demands) != 1 ||
				req.Demands[0].HostId != host || req.Demands[0].Bytes != contract.QuestionsZoomMemory || req.Demands[0].Unknown) {
				return fail(400, "Invalid Questions zoom admission binding")
			}
			if passive {
				if ticket.Generation != 1 || *req.Continuation != ticket.ID || len(req.Demands) != 1 ||
					req.Demands[0].HostId != host || req.Demands[0].Bytes <= 0 || req.Demands[0].Unknown {
					return fail(400, "Invalid host browser readiness binding")
				}
			} else {
				run, err := executionMaybe(tx, execution)
				if err != nil {
					return err
				}
				if run != nil && deref(run.HostID) == host && run.State == "preparing" && !isTrue(run.StopRequested) {
					return fail(503, "Await execution start receipt before heavy command admission")
				}
				if run == nil || deref(run.HostID) != host || run.State != "running" || isTrue(run.StopRequested) {
					return fail(404, "Heavy command execution unavailable")
				}
			}
			members, err := tx.db().HeavyCommandMembers(tx.ctx(), group)
			if err != nil {
				return err
			}
			bundle := make(map[string]phaseadmission.Demand, len(req.Demands))
			for _, demand := range req.Demands {
				_, duplicate := bundle[demand.HostId]
				if !slices.Contains(members, demand.HostId) || duplicate || demand.Bytes < 0 || demand.Bytes == 0 && !demand.Unknown {
					return fail(400, "Invalid heavy command participant or demand")
				}
				bundle[demand.HostId] = phaseadmission.Demand{Bytes: uint64(demand.Bytes), Unknown: demand.Unknown}
			}
			if err := queue.Submit(phaseadmission.Request{Key: ticket.Key, Execution: execution, OriginHost: host,
				Continuation: *req.Continuation, Purpose: purpose, BrowserReadiness: passive, Hosts: bundle}, now); err != nil {
				return fail(409, err.Error())
			}
		case "report":
			if req.Ticket == nil || req.Answer == nil || req.Answer.Free < 0 || req.Answer.Remaining < 0 {
				return fail(400, "Expected heavy command host observation")
			}
			answer := phaseadmission.HostResult{Result: phaseadmission.Result(req.Answer.Result), Condition: req.Answer.Condition,
				Free: uint64(req.Answer.Free), Remaining: uint64(req.Answer.Remaining), LimitedBy: req.Answer.LimitedBy}
			if req.Answer.ObservedAt != 0 {
				answer.ObservedAt = time.UnixMilli(req.Answer.ObservedAt).UTC()
			}
			if req.Answer.FreshUntil != nil {
				answer.FreshUntil = time.UnixMilli(*req.Answer.FreshUntil).UTC()
			}
			if err := queue.Report(ticket, host, answer, now); err != nil {
				return fail(409, err.Error())
			}
		case "status", "stop":
			if req.Ticket == nil {
				return fail(400, "Expected heavy command identity")
			}
			if entry, ok := queue.Command(ticket.Key, execution, host); !ok || entry.BrowserReadiness != passive {
				if req.Action != "status" || passive || execution == "" {
					return fail(404, "Heavy command unavailable")
				}
				run, err := executionMaybe(tx, *req.ExecutionId)
				if err != nil {
					return err
				}
				if run == nil || deref(run.HostID) != host || run.State != "running" || isTrue(run.StopRequested) {
					return fail(404, "Heavy command unavailable")
				}
				if _, exists := queue.RecoveryCommand(ticket.Key, run.ID); !exists {
					return fail(404, "Heavy command unavailable")
				}
				readMoved = true
			}
			if req.Action == "stop" {
				if err := queue.Stop(ticket.Key, "command completion or cancellation", now); err != nil {
					return err
				}
			}
		case "confirm-questions-zoom":
			if passive || req.Ticket == nil || ticket.Round == 0 ||
				req.QuestionsZoomLaunch == nil || !req.QuestionsZoomLaunch.ValidBinding() {
				return fail(400, "Invalid Questions zoom launch confirmation")
			}
		default:
			return fail(400, "Unknown heavy command action")
		}
		if passive && (req.Action == "status" || req.Action == "submit" && queue.Enabled) {
			queue.KeepBrowserCaller(ticket.Key, now, contract.BrowserReadinessWait)
		}
		if err := reconcileHeavyCommandOwners(tx, queue, now); err != nil {
			return err
		}
		queue.Next(now)
		if req.Action == "confirm-questions-zoom" {
			if !queue.ClaimQuestionsZoom(ticket, execution, host, contract.QuestionsZoomPurpose) {
				return fail(409, "Questions zoom grant is no longer available")
			}
			receipt, err := signQuestionsZoom(*req.Ticket, host, execution, *req.QuestionsZoomLaunch, time.Now())
			if err != nil {
				return err
			}
			reply.QuestionsZoomReceipt = &receipt
		}
		if req.Action == "status" || req.Action == "submit" || req.Action == "stop" {
			entry, ok := queue.Command(ticket.Key, execution, host)
			if readMoved {
				entry, ok = queue.RecoveryCommand(ticket.Key, deref(req.ExecutionId))
			}
			if ok {
				reply.State, reply.Reason, reply.Continuation = new(string(entry.State)), new(entry.Reason), new(entry.Continuation)
				reply.QueuedAt, reply.ChangedAt = new(entry.QueuedAt.UnixMilli()), new(entry.ChangedAt.UnixMilli())
				if readMoved && entry.OriginLaunchRecorded {
					reply.Reason = new(phaseadmission.OriginLaunchRecorded)
				}
			}
		}
		for _, work := range queue.Work(host) {
			reply.Work = append(reply.Work, contract.HeavyCommandWork{Action: work.Action,
				Ticket: contract.HeavyCommandTicket{RequestId: work.ID, Generation: int64(work.Generation), Round: int64(work.Round)},
				Demand: contract.HeavyCommandDemand{HostId: host, Bytes: int64(work.Demand.Bytes), Unknown: work.Demand.Unknown}})
		}
		out = reply
		return nil
	}
	if req.Action == "confirm-questions-zoom" {
		err = q.app.store.Write(q.ctx(), nil, []string{NOLOCK}, func(tx *Request) error {
			execution := deref(req.ExecutionId)
			if execution == "" {
				return fail(400, "Expected Questions zoom execution")
			}
			if _, err := tx.db().ExecutionLockState(tx.ctx(), execution); err != nil {
				return err
			}
			run, err := executionMaybe(tx, execution)
			if err != nil {
				return err
			}
			if run == nil || deref(run.HostID) != host || run.State != "running" || isTrue(run.StopRequested) {
				return fail(409, "Questions zoom execution is no longer active")
			}
			return changeHeavyCommandGroup(tx, group, apply)
		})
	} else {
		err = q.app.changeHeavyCommandGroup(q.ctx(), group, apply)
	}
	if errors.Is(err, phaseadmission.ErrDisabled) {
		return out, nil
	}
	return out, err
}

func reconcileHeavyCommandOwners(q *Request, queue *phaseadmission.Queue, now time.Time) error {
	var ids []string
	for _, entry := range queue.Entries {
		if entry.State != phaseadmission.Settled && !entry.Stop && !entry.BrowserReadiness {
			ids = append(ids, entry.Execution)
		}
	}
	live := make(map[string]string, len(ids))
	if len(ids) != 0 {
		runs, err := q.db().HeavyCommandExecuting(q.ctx(), ids)
		if err != nil {
			return err
		}
		for _, run := range runs {
			live[run.ID] = run.HostID
		}
	}
	for _, entry := range queue.Entries {
		if entry.State == phaseadmission.Settled || entry.Stop {
			continue
		}
		if entry.BrowserReadiness {
			if now.Sub(entry.BrowserCallerLastSeen()) >= contract.BrowserReadinessWait {
				if err := queue.Stop(entry.Key, "browser readiness deadline", now); err != nil {
					return err
				}
			}
			continue
		}
		stopped := live[entry.Execution] != entry.OriginHost
		if entry.Capture && !stopped {
			child, err := executionMaybe(q, entry.ID)
			if err != nil {
				return err
			}
			stopped = child == nil || child.terminal() || isTrue(child.StopRequested)
		}
		if stopped {
			if err := queue.Stop(entry.Key, "execution ended, moved or requested cancellation", now); err != nil {
				return err
			}
		}
	}
	return nil
}

// changeHeavyCommandGroup is the coordinator's internal state owner. The
// trusted host adapters must confirm execution ownership, actual host and
// group binding before reaching it. Raw group state is never an agent reply.
func (a *App) changeHeavyCommandGroup(ctx context.Context, group string, apply func(*Request, *phaseadmission.Queue) error) error {
	return a.store.Write(ctx, nil, []string{NOLOCK}, func(q *Request) error {
		return changeHeavyCommandGroup(q, group, apply)
	})
}

func changeHeavyCommandGroup(q *Request, group string, apply func(*Request, *phaseadmission.Queue) error) error {
	queue, err := lockHeavyCommandGroup(q, group)
	if errors.Is(err, pgx.ErrNoRows) {
		return phaseadmission.ErrDisabled
	}
	if err != nil {
		return err
	}
	return applyHeavyCommandGroup(q, group, &queue, apply)
}

func lockHeavyCommandGroup(q *Request, group string) (phaseadmission.Queue, error) {
	raw, err := q.db().HeavyCommandGroupLock(q.ctx(), group)
	var queue phaseadmission.Queue
	if err == nil {
		err = json.Unmarshal(raw, &queue)
	}
	return queue, err
}

// A replacement using the same host ID could acknowledge release with an empty
// local journal. Keep the original host binding until its shares reconcile.
func fenceHeavyCommandHostChange(q *Request, host string) error {
	group, err := q.db().HeavyCommandGroupForHost(q.ctx(), host)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	queue, err := lockHeavyCommandGroup(q, group)
	if err != nil {
		return err
	}
	if queue.Enabled {
		return fail(409, "Stop new heavy command grants before changing this host")
	}
	for _, entry := range queue.Entries {
		if entry.State == phaseadmission.Settled {
			continue
		}
		_, member := entry.Hosts[host]
		if entry.OriginHost == host || member && !entry.Released[host] {
			return fail(409, "Reconcile the host's heavy command tickets before changing its registration or credentials")
		}
	}
	return nil
}

func applyHeavyCommandGroup(q *Request, group string, queue *phaseadmission.Queue, apply func(*Request, *phaseadmission.Queue) error) error {
	previous := *queue
	previous.Entries = nil
	entryCount := len(queue.Entries)
	// This is the fenced writer for both new groups and existing zero-value queues.
	if queue.MaxBypass == 0 {
		queue.MaxBypass = 1
	}
	type entrySnapshot struct {
		event    []byte
		callerAt time.Time
	}
	// Settled history is immutable and can be much larger than the active queue.
	before := make(map[int]entrySnapshot)
	for i, entry := range queue.Entries {
		if entry.State != phaseadmission.Settled {
			before[i] = entrySnapshot{event: heavyCommandEvent(entry), callerAt: entry.BrowserCallerAt}
		}
	}
	if err := apply(q, queue); err != nil {
		return err
	}
	current := *queue
	current.Entries = nil
	changed := !reflect.DeepEqual(previous, current)
	for i, entry := range queue.Entries {
		prior, active := before[i]
		if !active && i < entryCount {
			continue
		}
		event := heavyCommandEvent(entry)
		if active {
			changed = changed || !prior.callerAt.Equal(entry.BrowserCallerAt)
			if slices.Equal(prior.event, event) {
				continue
			}
		}
		changed = true
		if err := q.db().HeavyCommandGroupEventAdd(q.ctx(), db.HeavyCommandGroupEventAddParams{GroupID: group, Entry: event}); err != nil {
			return err
		}
		if entry.BrowserReadiness {
			continue
		}
		if entry.Parked() {
			n, err := q.db().HeavyCommandWaitPut(q.ctx(), db.HeavyCommandWaitPutParams{
				GroupID: group, RequestID: entry.ID, Generation: int64(entry.Generation),
				ExecutionID: entry.Execution, HostID: new(entry.OriginHost),
			})
			if err != nil {
				return err
			}
			if n == 0 && i == entryCount {
				return fail(409, "The execution no longer owns the heavy command")
			}
		} else if err := q.db().HeavyCommandWaitResume(q.ctx(), db.HeavyCommandWaitResumeParams{
			GroupID: group, RequestID: entry.ID, Generation: int64(entry.Generation),
		}); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	return q.db().HeavyCommandGroupUpdate(q.ctx(), db.HeavyCommandGroupUpdateParams{ID: group, State: jsonBytes(queue)})
}

func heavyCommandEvent(entry phaseadmission.Entry) []byte {
	entry.BrowserCallerAt = time.Time{} // A caller lease renewal does not add a group event.
	return jsonBytes(entry)
}
