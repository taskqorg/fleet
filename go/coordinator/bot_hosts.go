// A bot's home and spare host (docs/contracts/persistent-bots.md, docs/designs/fleet-lab.md R3.8): the one owner of
// which hosts take a bot's run, when the spare does, and the line that says why the bot is not at home.
package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// botSpareAfter: how long a busy home is waited for, unless the bot names its own time.
const botSpareAfter = 2 * time.Minute

// botPlacement: what placement knows of the bot whose run it places. home "" limits nothing (no home named and no
// Fleet server recorded).
type botPlacement struct {
	id, name, home, spare string
	after                 time.Duration
}

// botPlacementOf: nil unless the run is a bot's own: a turn of its conversation, never a task, pipeline, Lab or review
// run. Only such a run may use a subscription binding marked "bots only".
func botPlacementOf(q *Request, e *dispatchExecution, x *dispatchSpec) (*botPlacement, error) {
	if e.BotContext == nil || e.TaskID != nil || e.PipelineRunID != nil || e.ExperimentID != nil || x.Reviewer != "" {
		return nil, nil
	}
	row, err := q.db().BotPlacementInputs(q.ctx(), e.BotContext.BotID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b := &botPlacement{id: e.BotContext.BotID, name: row.Name, home: firstString(row.HomeHost, pds18Host()), spare: row.SpareHost, after: botSpareAfter}
	if b.spare == b.home {
		b.spare = ""
	}
	if row.SpareAfterMinutes > 0 {
		b.after = time.Duration(row.SpareAfterMinutes) * time.Minute
	}
	return b, nil
}

// limit: the bot's hosts decide where its run goes, so neither a host the run names nor the host of its last turn does.
func (b *botPlacement) limit(x *dispatchSpec) {
	if b != nil && b.home != "" {
		x.Host, x.Last, x.LastAccount, x.LastBinding = nil, nil, nil, nil
	}
}

func (b *botPlacement) refuses(host string) bool {
	return b != nil && b.home != "" && host != b.home && host != b.spare
}

func (b *botPlacement) refusal(host string) string {
	named := "home " + b.home
	if b.spare != "" {
		named += " nor its spare " + b.spare
		return host + " is neither " + b.name + "'s " + named
	}
	return host + " is not " + b.name + "'s " + named
}

// botHostBusy: a refusal that ends by itself soon, so the home is waited for before the spare.
func botHostBusy(code RefusalCode) bool {
	return code == RefusalHostOverloaded || code == RefusalHostConcurrency || code == RefusalHostUpdating
}

// rank puts the home's routes first and holds the spare's back while a home that is only busy has not been busy long.
func (b *botPlacement) rank(cs []*candidate, e *dispatchExecution, now int64) {
	if b == nil || b.home == "" {
		return
	}
	place := func(c *candidate) int {
		switch c.Host {
		case b.home:
			return 0
		case b.spare:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(cs, func(x, y *candidate) int { return place(x) - place(y) })
	free, busy := false, false
	for _, c := range cs {
		if c.Host == b.home {
			code, _ := ClassifyCauseString(c.Cause)
			free = free || c.Skipped == "" || routeShareLiftable(c)
			busy = busy || botHostBusy(code)
		}
	}
	if free || !busy {
		return
	}
	e.botHomeBusy = true
	if e.BotHomeBusySince != nil && now-*e.BotHomeBusySince >= b.after.Milliseconds() {
		return
	}
	for _, c := range cs {
		if c.Host == b.spare && (c.Skipped == "" || routeShareSkipped(c)) {
			skipCandidate(c, RefusalBotSpareWait, "host:"+b.spare+":bot-spare-wait",
				fmt.Sprintf("%s is busy; the spare %s takes %s after %s", b.home, b.spare, b.name, b.after))
		}
	}
}

// botHostState: why a host does not take the bot, as a phrase after the host's name; login is a missing sign-in and
// passing a state that ends by itself.
func botHostState(cs []*candidate, host, harness string) (why string, login, passing bool) {
	var first *candidate
	for _, c := range cs {
		if c.Host != host || c.Skipped == "" {
			continue
		}
		switch code, _ := ClassifyCauseString(c.Cause); code {
		case RefusalDirectorSubscription, RefusalHostSubscriptionHarness, RefusalSubscriptionNotReady,
			RefusalReadinessSignInExpired, RefusalSubscriptionRefused:
		case RefusalHostOverloaded, RefusalHostConcurrency:
			return "is busy", false, true
		case RefusalHostUpdating:
			return "is updating", false, true
		case RefusalHostOffline:
			return "is offline", false, false
		case RefusalHostPaused:
			return "is Paused", false, false
		default:
			if first == nil {
				first = c
			}
		}
	}
	if first != nil {
		return "cannot take it (" + strings.TrimSuffix(first.Skipped, ".") + ")", false, false
	}
	label := harness
	for _, h := range contract.Vocabulary.Harnesses {
		if h.ID == harness {
			label = h.Label
		}
	}
	return "has no " + label + " login", true, false
}

// report keeps the line the bot's page and Live show and, when neither host takes the bot for a reason that does not
// end by itself, the Problem on the coordinator's list. best is the route the run starts on, nil while it waits.
func (b *botPlacement) report(q *Request, cs []*candidate, best *candidate, projectID, harness string) error {
	if b == nil || b.home == "" {
		return nil
	}
	cause := "bot-host:" + b.id
	line, blocked, passing := "", false, true
	switch {
	case best != nil && best.Host == b.home:
	case best != nil:
		why, _, _ := botHostState(cs, b.home, harness)
		line = fmt.Sprintf("%s %s. %s works on the spare %s.", b.home, why, b.name, b.spare)
	case slices.ContainsFunc(cs, func(c *candidate) bool {
		code, _ := ClassifyCauseString(c.Cause)
		return code == RefusalBotSpareWait
	}):
		// The home is only busy and the spare's turn has not come: nothing to report yet.
	default:
		blocked = true
		why, login, homePassing := botHostState(cs, b.home, harness)
		line, passing = b.home+" "+why, homePassing
		if b.spare == "" {
			line += "; no spare is named"
		} else {
			spareWhy, spareLogin, sparePassing := botHostState(cs, b.spare, harness)
			line += "; the spare " + b.spare + " " + spareWhy
			passing = passing && sparePassing
			login = login || spareLogin
		}
		actor := "The coordinator repairs it."
		switch {
		case passing:
			actor = "Nobody needs to act: it starts when one is free."
		case login:
			actor = "The owner signs in the missing login on the host."
		}
		line += ". " + b.name + "'s work waits. " + actor
	}
	n, err := q.db().BotHostLineSet(q.ctx(), db.BotHostLineSetParams{ID: b.id, HostLine: line, HostBlocked: blocked})
	if err != nil {
		return err
	}
	if best != nil {
		return problemClose(q, cause)
	}
	if n == 0 || !blocked || passing {
		return nil
	}
	id, err := problemRaiseID(q, "bot-host", Problem{Cause: cause, ProjectID: projectID, Unowned: true, RefreshText: true,
		Text: line, Data: struct {
			BotID string `json:"affectedBotId"`
		}{b.id}})
	if err != nil || id == "" {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), id)
	if err != nil {
		return err
	}
	return holdProblem(q, p.ID, p.Seq, p.ProjectID, "fleet", line)
}
