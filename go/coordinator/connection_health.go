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

var connectionServiceCodes = contract.CallErrorCodes(contract.CallService)

type connectionHealthData struct {
	Connection string `json:"connection"`
	Reader     string `json:"reader"`
	EvidenceAt int64  `json:"evidenceAt"`
	Code       string `json:"code"`
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		// ponytail: keep inconclusive probes for this process; durable receipts already retain confirmed failures.
		tried := map[string]int64{}
		every(ctx, connectionHealthSource, time.Minute, func(ctx context.Context) error {
			return connectionHealthPass(ctx, a, tried, probeConnectionHealth)
		})
	})
}

func connectionEvidence(q *Request, names []string) ([]db.AccessLastCallsRow, error) {
	return q.db().AccessLastCalls(q.ctx(), db.AccessLastCallsParams{
		Names: names, Split: true, FailureClasses: contract.CallFailureClassesVersion,
		CallerCodes: []string{}, NonHealthCodes: accessNonHealthCodes,
		ServiceOnly: true, ServiceCodes: connectionServiceCodes,
	})
}

func connectionHealthPass(ctx context.Context, a *App, tried map[string]int64, probe func(context.Context, *App, apiConnection, accessGuide) (contract.CallLine, error)) error {
	if gatewayDir() == "" {
		return nil
	}
	connections := map[string]apiConnection{}
	var evidence []db.AccessLastCallsRow
	var open []db.ProblemsOpenOfSourceRow
	err := a.store.Read(ctx, nil, func(q *Request) error {
		all, err := apiConnectionAll(q)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(all))
		for _, c := range all {
			connections[c.Name] = c
			names = append(names, c.Name)
		}
		evidence, err = connectionEvidence(q, names)
		if err != nil {
			return err
		}
		open, err = q.db().ProblemsOpenOfSource(q.ctx(), connectionHealthSource)
		return err
	})
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for _, p := range open {
		existing[p.Cause] = true
	}
	var result error
	for _, row := range evidence {
		c := connections[row.Connection]
		cause := connectionHealthCause(c.Name)
		confirmed := false
		if !existing[cause] && c.Intake != "paused" && recentServiceFailure(row, nowMs()) {
			g := accessGuides[c.Provider]
			switch {
			case g.probe == "" || !slices.Contains(c.Tools, g.probe):
				confirmed = true
			case tried[c.Name] != row.HealthStartedAt:
				line, err := probe(ctx, a, c, g)
				if err != nil {
					result = errors.Join(result, fmt.Errorf("%s: %w", c.Name, err))
					continue
				}
				confirmed = line.CallId != "" && line.Outcome != contract.CallOutcomeOk && contract.CallErrorClass(deref(line.ErrorCode)) == contract.CallService
				if !confirmed {
					tried[c.Name] = row.HealthStartedAt
				}
			}
		}
		if !confirmed && !existing[cause] {
			continue
		}
		err := a.store.Write(ctx, nil, []string{"problems:" + cause}, func(q *Request) error {
			return settleConnectionHealth(q, c, row, confirmed)
		})
		result = errors.Join(result, err)
	}
	return result
}

func connectionHealthCause(name string) string {
	return "problem:" + connectionHealthSource + ":" + name
}

func recentServiceFailure(row db.AccessLastCallsRow, now int64) bool {
	return row.HealthState == "failed" && row.HealthStartedAt > 0 &&
		now-row.HealthStartedAt <= connectionEvidenceAge.Milliseconds() &&
		contract.CallErrorClass(row.HealthCode) == contract.CallService
}

func connectionProbeScope(c apiConnection) mintRun {
	scope := mintRun{SubscriptionHolder: optStr(c.Holder)}
	if slices.Contains(c.Access.People, c.Holder) {
		scope.DirectedBy = optStr(c.Holder)
	}
	return scope
}

func probeConnectionHealth(ctx context.Context, a *App, c apiConnection, g accessGuide) (contract.CallLine, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	project := deref(c.ProjectID)
	if !slices.Contains(c.Access.Projects, "*") && len(c.Access.Projects) > 0 {
		project = c.Access.Projects[0]
	}
	token, release, err := readTokenForScope(ctx, a, c.Name, project, connectionHealthSource, connectionProbeScope(c))
	if err != nil {
		return contract.CallLine{}, err
	}
	defer release()
	line := gatewayCall(ctx, token, c.Name, g.probe, g.probeArgs, true)
	_, err = connIngestPass(ctx, a)
	return line, err
}

func settleConnectionHealth(q *Request, c apiConnection, observed db.AccessLastCallsRow, confirmed bool) error {
	rows, err := connectionEvidence(q, []string{c.Name})
	if err != nil {
		return err
	}
	row := rows[0]
	cause := connectionHealthCause(c.Name)
	p, err := q.db().ProblemOpenGet(q.ctx(), cause)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	prior, _ := jsonAs[connectionHealthData](p.Data)
	started := prior.EvidenceAt
	if p.ID != "" && row.OkStartedAt > started {
		if err := problemClose(q, cause); err != nil {
			return err
		}
		p = db.Problem{}
	}
	if p.ID == "" && (!confirmed || row.OkStartedAt > observed.HealthStartedAt || !recentServiceFailure(row, nowMs())) {
		return nil
	}
	reader, bot := firstString(c.Holder, ownerEmail(q)), ""
	if id, isBot := strings.CutPrefix(reader, "bot:"); isBot {
		active, err := botUnpaused(q, id)
		if err != nil {
			return err
		}
		if active {
			bot = id
		} else {
			reader = ownerEmail(q)
		}
	}
	if p.ID != "" && (deref(p.OwnerBotID) != bot || prior.Reader != reader) {
		if err := q.db().ConnectionProblemReaderSet(q.ctx(), db.ConnectionProblemReaderSetParams{
			ID: p.ID, OwnerBotID: optStr(bot), Reader: reader,
		}); err != nil {
			return err
		}
	}
	if p.ID != "" && (row.HealthStartedAt <= started || !recentServiceFailure(row, nowMs())) {
		return nil
	}
	return problemRaise(q, connectionHealthSource, Problem{
		Cause: cause, ProjectID: deref(c.ProjectID), Owner: bot, Unowned: bot == "", RefreshText: true,
		Text: fmt.Sprintf("%s service call failed (%s)", c.Name, row.HealthCode),
		Data: connectionHealthData{Connection: c.Name, Reader: reader, EvidenceAt: row.HealthStartedAt, Code: row.HealthCode},
	})
}
