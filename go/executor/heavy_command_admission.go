package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fleet/contract"
	"fleet/errtrack"
	"fleet/phaseadmission"
)

type heavyCommandClient struct {
	host            string
	transport       *transferClient
	journal         heavyCommandJournal
	maxAge          time.Duration
	measure         func(map[phaseadmission.Ticket]string) (phaseadmission.Sample, error)
	slice           string
	scopeProperties []string
}

func (e *executor) heavyCommandClient(journal heavyCommandJournal, maxAge time.Duration) heavyCommandClient {
	if journal.db != nil {
		var path string
		if err := journal.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err == nil && path != "" {
			journal.path, _ = filepath.EvalSymlinks(path)
		}
	}
	return heavyCommandClient{host: e.host, journal: journal, maxAge: maxAge,
		transport: newTransferClient(e.url, e.token, e.host, accessToken(accessFile())),
		measure:   e.heavyCommandSample, slice: e.workerSlicePath}
}

// exchange is the tool adapter's coordinator boundary. The caller can return a
// parked command with its retained continuation without holding an agent call.
func (c heavyCommandClient) exchange(ctx context.Context, req contract.HeavyCommandRequest) (contract.HeavyCommandReply, error) {
	req.HostId = c.host
	var reply contract.HeavyCommandReply
	raw, failure := c.transport.postContext(ctx, contract.RouteHeavyCommand.Path, req)
	if failure != nil {
		return reply, failure
	}
	if err := exactKeys(raw, "enabled", "work", "state", "reason", "continuation", "queuedAt", "changedAt",
		"action", "ticket", "demand", "requestId", "generation", "round", "hostId", "bytes", "unknown",
		"questionsZoomReceipt", "host", "execution", "launch", "expiresAt", "signature",
		"pid", "birth", "cgroup", "challenge", "requestSha256", "requestBytes"); err != nil {
		return reply, errors.New("ambiguous heavy command admission reply")
	}
	var wire struct {
		contract.HeavyCommandReply
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return reply, err
	}
	if wire.Enabled == nil {
		return reply, errors.New("heavy command admission mode unavailable")
	}
	reply = wire.HeavyCommandReply
	reply.Enabled = *wire.Enabled
	return reply, reply.Validate()
}

// localGrant admits a launcher on the origin host. The adapter retains the
// request so retries reconcile that identity. A nil ticket and nil error are
// the disabled-mode result of the initial submission only.
func (c heavyCommandClient) localGrant(ctx context.Context, req contract.HeavyCommandRequest) (*phaseadmission.Ticket, error) {
	if req.Ticket == nil || req.Ticket.RequestId == "" || req.Ticket.Generation <= 0 ||
		req.Ticket.Round != 0 || str0(req.Continuation) == "" ||
		req.ExecutionId == nil && (*req.Continuation != req.Ticket.RequestId || req.Ticket.Generation != 1) {
		return nil, errors.New("missing heavy command identity or continuation")
	}
	req.Action = "submit"
	beat := time.NewTicker(snapshotEvery)
	defer beat.Stop()
	exchange := func() (contract.HeavyCommandReply, bool, error) {
		var uncertain bool
		for {
			reply, err := c.exchange(ctx, req)
			var failure *failure
			if !errors.As(err, &failure) || !failure.retry {
				return reply, uncertain, err
			}
			uncertain = true
			select {
			case <-ctx.Done():
				return reply, uncertain, ctx.Err()
			case <-beat.C:
			}
		}
	}
	reply, uncertain, err := exchange()
	if err != nil {
		return nil, err
	}
	if !uncertain && !reply.Enabled && reply.State == nil {
		return nil, nil
	}
	req.Action = "status"
	req.Demands = nil
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !reply.Enabled || str0(reply.Continuation) != *req.Continuation {
			return nil, errors.New("heavy command continuation unavailable")
		}
		switch phaseadmission.State(str0(reply.State)) {
		case phaseadmission.Granted:
			for _, work := range reply.Work {
				if work.Action == "start" && work.Demand.HostId == c.host &&
					work.Ticket.RequestId == req.Ticket.RequestId &&
					work.Ticket.Generation == req.Ticket.Generation && work.Ticket.Round > 0 {
					return &phaseadmission.Ticket{
						Key:   phaseadmission.Key{ID: work.Ticket.RequestId, Generation: uint64(work.Ticket.Generation)},
						Round: uint64(work.Ticket.Round),
					}, nil
				}
			}
			return nil, errors.New("heavy command grant is not bound to this launcher")
		case phaseadmission.Waiting, phaseadmission.Preparing, phaseadmission.Aborting:
		case phaseadmission.Settled:
			if str0(reply.Reason) == string(phaseadmission.Impossible) {
				return nil, errors.New(phaseadmission.ImpossibleCondition)
			}
			fallthrough
		default:
			return nil, errors.New("heavy command is no longer queued for launch")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-beat.C:
		}
		reply, _, err = exchange()
		if err != nil {
			return nil, err
		}
	}
}

// reconcile applies only observations and cleanup received directly from the
// coordinator. Start belongs to the adapter that owns the scoped command.
func (c heavyCommandClient) reconcile(ctx context.Context, work contract.HeavyCommandWork) error {
	if work.Ticket.RequestId == "" || work.Ticket.Generation <= 0 || work.Ticket.Round <= 0 || work.Demand.HostId != c.host {
		return errors.New("heavy command directive is not bound to this host")
	}
	ticket := phaseadmission.Ticket{Key: phaseadmission.Key{ID: work.Ticket.RequestId, Generation: uint64(work.Ticket.Generation)},
		Round: uint64(work.Ticket.Round)}
	var observed phaseadmission.HostResult
	switch work.Action {
	case "prepare":
		if work.Demand.Bytes < 0 || c.measure == nil {
			return errors.New("missing heavy command demand or meter")
		}
		var err error
		observed, err = c.journal.prepare(ctx, ticket, phaseadmission.Demand{Bytes: uint64(work.Demand.Bytes), Unknown: work.Demand.Unknown}, c.maxAge, c.measure)
		if err != nil {
			return err
		}
		if observed.Result == phaseadmission.Released {
			return nil // A delayed prepare must not report over a sealed round.
		}
	case "release":
		ok, err := c.journal.release(ctx, ticket, func(launch heavyCommandLaunch) (bool, error) {
			if scope, zoom := strings.CutPrefix(launch.Scope, zoomJournalPrefix); zoom {
				return cleanZoomUnit(ctx, scope)
			}
			if digest, capture := strings.CutPrefix(launch.Scope, captureJournalPrefix); capture {
				if c.host != contract.DesignCaptureHost || launch.PID != 0 || launch.Identity != "" {
					return false, errors.New("invalid protected capture cleanup binding")
				}
				return captureCleanupConfirmed(ctx, ticket.ID, digest, dialCaptureBroker)
			}
			return c.clean(ctx, ticket, launch.Scope)
		})
		if err != nil || !ok {
			return err
		}
		observed.Result = phaseadmission.Released
		recorded, err := c.journal.releasedLaunch(ctx, ticket)
		if err != nil {
			return err
		}
		if recorded {
			observed.Condition = phaseadmission.OriginLaunchRecorded
		}
	default:
		return errors.New("unknown heavy command directive")
	}
	answer := contract.HeavyCommandHostAnswer{Result: string(observed.Result), Condition: observed.Condition,
		Free: int64(observed.Free), Remaining: int64(observed.Remaining), LimitedBy: observed.LimitedBy}
	if !observed.ObservedAt.IsZero() {
		answer.ObservedAt = observed.ObservedAt.UnixMilli()
	}
	if !observed.FreshUntil.IsZero() {
		answer.FreshUntil = new(observed.FreshUntil.UnixMilli())
	}
	_, err := c.exchange(ctx, contract.HeavyCommandRequest{
		Action: "report", Ticket: &work.Ticket, Answer: &answer,
	})
	return err
}

// Use the host's own journal binding. In particular, never create a separate
// reservation file in a checkout or at an agent-supplied path.
func openHeavyCommandJournal(path string) (*sql.DB, error) {
	if filepath.Clean(path) != path || strings.ContainsAny(path, "?#") {
		return nil, errors.New("invalid host admission journal path")
	}
	if err := validPrivateOwnedDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err != nil || dir != filepath.Dir(path) {
		return nil, errors.New("host admission journal directory must resolve without symlinks")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		err = file.Close()
	} else if errors.Is(err, os.ErrExist) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || owner(st) != os.Geteuid() || st.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("host admission journal must be a private owned file")
	}
	return openJournal(path)
}

func (e *executor) startHeavyCommandReconciliation(ctx context.Context) {
	path := e.heavyJournalPath
	if path == "" {
		return
	}
	if e.workerSlicePath == "" {
		fmt.Fprintln(os.Stderr, "heavy command admission: Linux worker scope unavailable")
		return
	}
	errtrack.Go("heavy-command.reconcile", func() {
		db, err := openHeavyCommandJournal(path)
		if err != nil {
			fmt.Fprintln(os.Stderr, "heavy command admission:", err)
			return
		}
		defer db.Close()
		client := e.heavyCommandClient(heavyCommandJournal{db: db, enabled: true}, phaseadmission.HostSampleMaxAge)
		client.journal.onMemoryBusy = e.heavyCacheReclaim(client.journal.path)
		beat := time.NewTicker(snapshotEvery)
		defer beat.Stop()
		for ctx.Err() == nil {
			reply, err := client.exchange(ctx, contract.HeavyCommandRequest{Action: "resample"})
			if err == nil {
				for _, work := range reply.Work {
					if work.Action != "start" {
						err = errors.Join(err, client.reconcile(ctx, work))
					}
				}
			}
			if err != nil && ctx.Err() == nil {
				fmt.Fprintln(os.Stderr, "heavy command reconciliation:", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-beat.C:
			}
		}
	})
}
