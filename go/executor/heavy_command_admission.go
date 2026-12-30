package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"fleet/contract"
	"fleet/phaseadmission"
)

// The tool adapter owns the command and its trusted process scope. The host
// protocol carries ticket identities and demand, never shell input or a PID to
// signal. The owner records PID identity while it still owns the process and
// includes the kernel boot generation in the scope. Cleanup fences both the
// scope's launcher and its descendants.
type heavyCommandProcessOwner interface {
	StartScope(phaseadmission.Ticket) (string, error)
	Start(phaseadmission.Ticket, string) (heavyCommandLaunch, error)
	Clean(phaseadmission.Ticket, heavyCommandLaunch) (bool, error)
}

type heavyCommandClient struct {
	host      string
	transport *transferClient
	outbox    *sql.DB
	journal   heavyCommandJournal
	maxAge    time.Duration
	measure   func() (phaseadmission.Sample, error)
}

func (e *executor) heavyCommandClient(journal heavyCommandJournal, maxAge time.Duration) heavyCommandClient {
	return heavyCommandClient{host: e.host, outbox: e.db, journal: journal, maxAge: maxAge,
		transport: newTransferClient(e.url, e.token, e.host, accessToken(accessFile())),
		measure:   e.heavyCommandSample}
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
// be resent, but only the journal's first start claimant may launch.
func (c heavyCommandClient) apply(ctx context.Context, work contract.HeavyCommandWork, owner heavyCommandProcessOwner) error {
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
		if owner == nil {
			return errors.New("heavy command has no process owner")
		}
		scope, err := owner.StartScope(ticket)
		if err != nil {
			return err
		}
		ok, err := c.journal.claimStart(ctx, ticket, scope)
		if err != nil || !ok {
			return err
		}
		launch, err := owner.Start(ticket, scope)
		if err != nil {
			return err
		}
		if launch.Scope != scope {
			return errors.New("heavy command launch scope changed")
		}
		return c.journal.recordLaunch(ctx, ticket, launch)
	case "release":
		var proof func(heavyCommandLaunch) (bool, error)
		if owner != nil {
			proof = func(launch heavyCommandLaunch) (bool, error) { return owner.Clean(ticket, launch) }
		}
		ok, err := c.journal.release(ctx, ticket, proof)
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
	return queueTo(c.outbox, contract.RouteHeavyCommand, contract.HeavyCommandRequest{
		HostId: c.host, Action: "report", Ticket: &work.Ticket, Answer: &answer,
	})
}
