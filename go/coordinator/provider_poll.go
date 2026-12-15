package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

var providerPollDelays = [...]time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

type providerPollTarget struct {
	project, provider, resource, route, endpoint string
	selector                                     string
}

func (t providerPollTarget) cause() string {
	route := "keyed"
	if t.provider == "github" && t.route == "public" {
		route = "public"
	}
	return "problem:provider-poll:" + sha256hex(jsonBytes([]string{t.project, t.provider, t.resource, t.endpoint, t.selector, route}))
}

type providerPollReply struct {
	status     int16
	skipReason string // an accepted non-2xx reply: Telegram's missing chat or member, GitHub's plan without rulesets
}

type providerPollDeferred struct {
	providerPollReply
	until time.Time
	cause error
}

func (d *providerPollDeferred) Error() string {
	msg := fmt.Sprintf("%s. Next poll is eligible at %s.", providerPollFailure(d.status), d.until.UTC().Format(time.RFC3339))
	if d.cause != nil {
		return d.cause.Error() + "\n" + msg
	}
	return msg
}

func (d *providerPollDeferred) Unwrap() error { return d.cause }

func providerPollFailure(status int16) string {
	if status == http.StatusGatewayTimeout {
		return "Provider read timed out (HTTP 504 or gateway provider-timeout)"
	}
	return fmt.Sprintf("Provider returned HTTP %d", status)
}

func providerPollRetryAt(err error) time.Time {
	switch err := err.(type) {
	case *providerPollDeferred:
		return err.until
	case interface{ Unwrap() []error }:
		var earliest time.Time
		for _, cause := range err.Unwrap() {
			if at := providerPollRetryAt(cause); !at.IsZero() && (earliest.IsZero() || at.Before(earliest)) {
				earliest = at
			}
		}
		return earliest
	default:
		return time.Time{}
	}
}

func providerGatewayReply(line contract.CallLine) providerPollReply {
	// An edge or gateway refusal is not a provider response. GatewayCall
	// renders provider status codes as http-<status>.
	code := deref(line.ErrorCode)
	if line.CallId != "" && (line.Outcome == contract.CallOutcomeOk || code == fmt.Sprintf("http-%d", line.Status) || code == fmt.Sprintf("provider-%d", line.Status)) {
		return providerPollReply{status: int16(line.Status)}
	}
	return providerPollReply{}
}

// The periodic callers serialize calls to each target. The circuit guards
// provider calls inside their existing cadence, including the first pass after restart.
func providerPoll[T any](ctx context.Context, a *App, target providerPollTarget, fetch func() (T, providerPollReply, error)) (T, error) {
	id := target.cause()
	var previous db.ProviderPollBackoffGetRow
	var found bool
	err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		previous, err = q.db().ProviderPollBackoffGet(q.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	var zero T
	if err != nil {
		return zero, fmt.Errorf("read provider poll backoff: %w", err)
	}
	// Older coordinators backed off missing Telegram targets even though they
	// were skips. Recheck those targets once under the current classification.
	if previous.SkipReason == "" && previous.RetryAt != nil && time.Now().Before(*previous.RetryAt) {
		_, span := obs.Start(ctx, "provider.poll.suppressed", obs.KindCheck)
		span.Set("fleet.problem.cause", id)
		span.Set("fleet.provider.poll.reason", providerPollFailure(previous.Status))
		span.Set("fleet.provider.poll.retry_at", previous.RetryAt.UTC().Format(time.RFC3339))
		span.End(nil)
		return zero, &providerPollDeferred{providerPollReply: providerPollReply{previous.Status, previous.SkipReason}, until: *previous.RetryAt}
	}
	value, reply, fetchErr := fetch()
	if reply.status == 0 {
		return value, fetchErr
	}
	retryAt, err := recordProviderPoll(ctx, a, id, target, previous, found, reply)
	if err != nil {
		return value, errors.Join(fetchErr, fmt.Errorf("record provider poll backoff: %w", err))
	}
	if retryAt != nil {
		return value, &providerPollDeferred{providerPollReply: reply, until: *retryAt, cause: fetchErr}
	}
	return value, fetchErr
}

func recordProviderPoll(ctx context.Context, a *App, id string, target providerPollTarget, previous db.ProviderPollBackoffGetRow, found bool, reply providerPollReply) (*time.Time, error) {
	settled := reply.skipReason != "" || reply.status >= 200 && reply.status < 300
	if settled && !found {
		return nil, nil
	}
	next := db.ProviderPollBackoffPutParams{ID: id}
	switch {
	case settled:
	case reply.status == 400 || reply.status == 403 || reply.status == 404 ||
		reply.status == http.StatusGatewayTimeout && (target.provider == "gitlab" || target.provider == "github"):
		next.Status, next.Streak = reply.status, 1
		if previous.Status == reply.status && previous.SkipReason == "" {
			next.Streak = min(previous.Streak+1, int16(len(providerPollDelays)+2))
		}
		if next.Streak >= 3 {
			next.RetryAt = new(time.Now().Add(providerPollDelays[next.Streak-3]))
		}
	default:
		if !found || previous.Streak == 0 {
			return nil, nil
		}
	}
	var span *obs.Span
	var traceID string
	if next.RetryAt != nil {
		ctx, span = obs.Start(ctx, "provider.poll.backoff", obs.KindCheck)
		span.Set("fleet.problem.cause", id)
		span.Set("fleet.provider.poll.reason", providerPollFailure(next.Status))
		traceID = span.TraceID
	}
	err := a.store.Write(ctx, nil, []string{"problems:" + id}, func(q *Request) error {
		if settled {
			if err := q.db().ProviderPollBackoffDelete(q.ctx(), id); err != nil {
				return err
			}
			return problemClose(q, id)
		}
		if err := q.db().ProviderPollBackoffPut(q.ctx(), next); err != nil || next.RetryAt == nil {
			return err
		}
		reason := providerPollFailure(next.Status)
		text := fmt.Sprintf("%s %s for %s. %s. Next poll eligible after %s.",
			target.provider, target.endpoint, target.resource, reason, providerPollDelays[next.Streak-3])
		return problemRaise(q, "provider-poll", Problem{
			Cause: id, ProjectID: target.project, Text: text, RefreshText: true,
			Data: struct {
				Provider string    `json:"provider"`
				Endpoint string    `json:"endpoint"`
				Resource string    `json:"resource"`
				Route    string    `json:"route"`
				Status   int16     `json:"status"`
				RetryAt  time.Time `json:"retryAt"`
				Reason   string    `json:"reason"`
				TraceID  string    `json:"traceId"`
			}{target.provider, target.endpoint, target.resource, target.route, next.Status, *next.RetryAt, reason, traceID},
		})
	})
	span.End(err)
	return next.RetryAt, err
}
