package main

import (
	"context"
	"database/sql"
	"errors"
	"os/exec"
	"path/filepath"
	"time"

	"fleet/contract"
	"fleet/phaseadmission"
)

type heavyCommandClient struct {
	host      string
	transport *transferClient
	outbox    *sql.DB
	journal   heavyCommandJournal
	maxAge    time.Duration
	measure   func(map[phaseadmission.Ticket]string) (phaseadmission.Sample, error)
	slice     string
}

func (e *executor) heavyCommandClient(journal heavyCommandJournal, maxAge time.Duration) heavyCommandClient {
	if journal.db != nil {
		var path string
		if err := journal.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err == nil && path != "" {
			journal.path, _ = filepath.EvalSymlinks(path)
		}
	}
	return heavyCommandClient{host: e.host, outbox: e.db, journal: journal, maxAge: maxAge,
		transport: newTransferClient(e.url, e.token, e.host, accessToken(accessFile())),
		measure:   e.heavyCommandSample, slice: e.workerSlicePath}
}

// exchange is the tool adapter's coordinator boundary. The caller can return a
// parked command with its retained continuation without holding an agent call.
func (c heavyCommandClient) exchange(req contract.HeavyCommandRequest) (contract.HeavyCommandReply, error) {
	req.HostId = c.host
	reply, failure := transferReply(c.transport, contract.RouteHeavyCommand, req)
	if failure != nil {
		return reply, failure
	}
	return reply, nil
}

// apply acts only on work received directly from the coordinator. A persisted
// host observation can be resent until acknowledged. The grant reply may also
// be resent, but only the launcher that records its identity may exec the tool.
func (c heavyCommandClient) apply(ctx context.Context, work contract.HeavyCommandWork, command *exec.Cmd) error {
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
	case "start":
		return c.start(ctx, ticket, command)
	case "release":
		ok, err := c.journal.release(ctx, ticket, func(launch heavyCommandLaunch) (bool, error) {
			return c.clean(ctx, ticket, launch.Scope)
		})
		if err != nil || !ok {
			return err
		}
		observed.Result = phaseadmission.Released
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
	return queueTo(c.outbox, contract.RouteHeavyCommand, contract.HeavyCommandRequest{
		HostId: c.host, Action: "report", Ticket: &work.Ticket, Answer: &answer,
	})
}
