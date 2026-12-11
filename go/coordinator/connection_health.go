package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const connectionHealthSource = "connection-health"

func init() {
	onStart(func(ctx context.Context, a *App) {
		// Also remembers attempts that never produced a gateway receipt, for
		// example when the coordinator cannot reach the gateway to probe.
		attempted := map[string]int64{}
		every(ctx, connectionHealthSource, time.Minute, func(ctx context.Context) error {
			return connectionHealthPass(ctx, a, attempted)
		})
	})
}

type connectionProblemEvidence struct {
	Connection string `json:"connection"`
	Reader     string `json:"reader"`
	EvidenceAt int64  `json:"evidenceAt"`
	Code       string `json:"code"`
}

func connectionServiceCause(name string) string { return "problem:connection:" + name + ":service" }

func connectionHealthPass(ctx context.Context, a *App, attempted map[string]int64) error {
	type observation struct {
		connection apiConnection
		call       db.AccessLastCallsRow
		open       bool
	}
	var observations []observation
	err := a.store.Read(ctx, nil, func(q *Request) error {
		connections, err := apiConnectionAll(q)
		if err != nil {
			return err
		}
		byName := make(map[string]apiConnection, len(connections))
		var names []string
		for _, c := range connections {
			byName[c.Name] = c
			names = append(names, c.Name)
		}
		calls, err := connectionLastCalls(q, names, true)
		if err != nil {
			return err
		}
		open, err := q.db().ProblemsOpenOfSource(q.ctx(), connectionHealthSource)
		if err != nil {
			return err
		}
		openCauses := make(map[string]bool, len(open))
		for _, p := range open {
			openCauses[p.Cause] = true
		}
		for _, call := range calls {
			c := byName[call.Connection]
			if openCauses[connectionServiceCause(c.Name)] || freshConnectionFailure(c, call, time.Now()) {
				observations = append(observations, observation{c, call, openCauses[connectionServiceCause(c.Name)]})
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, o := range observations {
		if err := ctx.Err(); err != nil {
			return err
		}
		confirmed := false
		if !o.open && freshConnectionFailure(o.connection, o.call, time.Now()) {
			confirmed, err = confirmConnectionFailure(ctx, a, o.connection, o.call, attempted)
			if err != nil {
				failures = append(failures, err)
				continue
			}
		}
		if !confirmed && !o.open {
			continue
		}
		err := a.store.Write(ctx, nil, []string{"problems:" + connectionServiceCause(o.connection.Name)}, func(q *Request) error {
			// The probe ran outside the transaction. A newer success may have
			// arrived while it was running or while this write waited.
			calls, err := connectionLastCalls(q, []string{o.connection.Name}, true)
			if err != nil || len(calls) == 0 {
				return err
			}
			c, err := apiConnectionMaybe(q, o.connection.ID)
			if err != nil || c == nil {
				return err
			}
			g := accessGuides[c.Provider]
			supportUnchanged := c.Provider == o.connection.Provider && slices.Contains(c.Tools, g.probe) == slices.Contains(o.connection.Tools, g.probe)
			return observeConnectionHealth(q, *c, calls[0], confirmed && supportUnchanged && calls[0].OkStartedAt == o.call.OkStartedAt)
		})
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func freshConnectionFailure(c apiConnection, call db.AccessLastCallsRow, now time.Time) bool {
	return c.Intake != "paused" && call.HealthStartedAt > 0 &&
		now.Sub(time.UnixMilli(call.HealthStartedAt)) <= connectionEvidenceMaxAge &&
		(call.HealthState == "failed" || call.HealthState == "cancelled") &&
		contract.CallErrorClass(call.HealthCode) == contract.CallService
}

func confirmConnectionFailure(ctx context.Context, a *App, c apiConnection, call db.AccessLastCallsRow, attempted map[string]int64) (bool, error) {
	g := accessGuides[c.Provider]
	if g.probe == "" || !slices.Contains(c.Tools, g.probe) {
		return true, nil
	}
	if isAccessProvider(c.Provider) && !accessFailureClasses(ctx) {
		return false, nil
	}
	var code string
	err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		since := time.UnixMilli(max(call.OkStartedAt+1, time.Now().Add(-connectionEvidenceMaxAge).UnixMilli()))
		code, err = q.db().ConnectionHealthProbe(q.ctx(), db.ConnectionHealthProbeParams{Connection: &c.Name, Since: tstz(since)})
		return err
	})
	if err == nil {
		return contract.CallErrorClass(code) == contract.CallService, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if last, ok := attempted[c.Name]; ok && last == call.OkStartedAt {
		return false, nil
	}
	project := ""
	if len(c.Access.Projects) != 0 && !slices.Contains(c.Access.Projects, "*") {
		project = c.Access.Projects[0]
	}
	token, release, err := readTokenForActor(ctx, a, c.Name, project, connectionHealthSource)
	if err != nil {
		return false, err
	}
	defer release()
	attempted[c.Name] = call.OkStartedAt
	// Allow the provider to report its own timeout. The default JSON
	// client stall wait is shorter than the gateway's default answer wait.
	target := gatewayTarget(token, false)
	target.Stall = 3 * time.Minute
	if limits, err := c.limits(); err == nil && limits.AnswerMs != nil {
		target.Stall = max(target.Stall, time.Duration(min(*limits.AnswerMs, int64((1<<63-1)/time.Millisecond)-1000)+1000)*time.Millisecond)
	}
	line := contract.GatewayCall(ctx, target, c.Name, g.probe, g.probeArgs)
	if line.CallId == "" {
		return false, fmt.Errorf("connection %s: no gateway receipt for health confirmation", c.Name)
	}
	if _, err := connIngestPass(ctx, a); err != nil {
		return false, err
	}
	return line.Outcome != contract.CallOutcomeOk && contract.RecordedCallErrorClass(deref(line.ErrorCode), line.CallFailureClasses) == contract.CallService, nil
}

func observeConnectionHealth(q *Request, c apiConnection, call db.AccessLastCallsRow, confirmed bool) error {
	cause := connectionServiceCause(c.Name)
	held, err := q.db().ProblemOpenByCause(q.ctx(), cause)
	switch {
	case err == nil:
		p, err := q.db().ProblemGet(q.ctx(), held.ID)
		if err != nil {
			return err
		}
		if evidenceAt, _ := jsonAs[int64](recOf(p.Data)["evidenceAt"]); call.OkStartedAt > evidenceAt {
			return problemClose(q, cause)
		}
		bot, reader, err := connectionProblemReader(q, c.Holder)
		if err != nil {
			return err
		}
		if bot == deref(p.OwnerBotID) && reader == jsonPathString(p.Data, "reader") {
			return nil
		}
		return q.db().ProblemConnectionReader(q.ctx(), db.ProblemConnectionReaderParams{ID: p.ID, Bot: optStr(bot), Reader: reader})
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	case !confirmed || !freshConnectionFailure(c, call, time.Now()):
		return nil
	}
	bot, reader, err := connectionProblemReader(q, c.Holder)
	if err != nil {
		return err
	}
	return problemRaise(q, connectionHealthSource, Problem{
		Cause: cause, ProjectID: deref(c.ProjectID), Owner: bot, Unowned: bot == "",
		Text: fmt.Sprintf("Connection %s has a service failure (%s).", c.Name, call.HealthCode),
		Data: connectionProblemEvidence{Connection: c.Name, Reader: reader, EvidenceAt: call.HealthStartedAt, Code: call.HealthCode},
	})
}

func connectionProblemReader(q *Request, holder string) (bot, reader string, err error) {
	if id, isBot := strings.CutPrefix(holder, "bot:"); isBot {
		active, err := botUnpaused(q, id)
		if err != nil {
			return "", "", err
		}
		if active {
			return id, holder, nil
		}
		holder = ""
	}
	return "", firstString(holder, ownerEmail(q)), nil
}
