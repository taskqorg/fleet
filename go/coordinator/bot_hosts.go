// A bot's home and spare host (docs/contracts/persistent-bots.md, docs/designs/fleet-lab.md R3.8): the one owner of
// which hosts take a bot's run, when the spare does, and the line that says why the bot is not at home.
package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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
	row, err := q.db().BotPlacementInputs(q.ctx(), db.BotPlacementInputsParams{ID: e.BotContext.BotID, Revision: int32(e.BotContext.BotRevision)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b := &botPlacement{id: e.BotContext.BotID, name: row.Name, home: firstString(row.HomeHost, pds18Host()), spare: row.SpareHost, after: botSpareAfter}
	if b.home == "" { // the Fleet server is unknown: the named spare is then the one named host
		b.home, b.spare = b.spare, ""
	}
	if b.spare == b.home {
		b.spare = ""
	}
	if row.SpareAfterMinutes > 0 {
		b.after = time.Duration(row.SpareAfterMinutes) * time.Minute
	}
	return b, nil
}

// botStartForbidden: why a start already placed on its host may no longer go there: not a host of the bot, or a
// "bots only" mark that a run which is no bot's own now meets.
func botStartForbidden(q *Request, e *dispatchExecution) (string, error) {
	bot, err := botPlacementOf(q, e, e.Dispatch)
	if err != nil {
		return "", err
	}
	if bot != nil {
		if bot.refuses(*e.HostID) {
			return bot.refusal(*e.HostID), nil
		}
		return "", nil
	}
	accounts, err := accountRecs(q)
	if err != nil {
		return "", err
	}
	for _, a := range accounts {
		if a.Harness == e.Dispatch.Harness && slices.Contains(a.BotsOnlyHosts, *e.HostID) {
			return botsOnlyReason(a.Harness, *e.HostID), nil
		}
	}
	return "", nil
}

func botsOnlyReason(harness, host string) string {
	return readinessHarnessLabel(harness) + " on " + host + " is for bots only"
}

// botsOnly: one subscription's mark closes the host to people and tasks for its agent kind, so no other login of
// that kind on the host, a second subscription's or the host's own, is open to them.
func botsOnly(accounts []dispatchAccountRec, harness, host string) bool {
	return slices.ContainsFunc(accounts, func(a dispatchAccountRec) bool {
		return deref(a.Harness) == harness && slices.Contains(a.BotsOnlyHosts, host)
	})
}

// botHostRunEnded: a line that says work waits ends with a run; the next placement of a still waiting one writes it
// again.
func botHostRunEnded(q *Request, botID string) error {
	n, err := q.db().BotHostWaitClear(q.ctx(), botID)
	if err != nil || n == 0 {
		return err
	}
	return problemClose(q, "bot-host:"+botID)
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
	var shared *candidate
	for _, c := range cs {
		if c.Host == b.home {
			code, _ := ClassifyCauseString(c.Cause)
			free = free || c.Skipped == ""
			busy = busy || botHostBusy(code)
			if shared == nil && routeShareLiftable(c) {
				shared = c
			}
		}
	}
	if !free && shared != nil { // the named home outranks a route's share, so the spare is not taken for one
		shared.Skipped, shared.Cause = "", ""
		return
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

// botSignedIn: a subscription of the agent kind has a ready login on host; a kind with no subscription is not judged.
func botSignedIn(accounts []dispatchAccountRec, harness, host string) bool {
	managed := false
	for _, a := range accounts {
		if deref(a.Harness) == harness {
			if managed = true; deref(bindingOn(&a, host).Readiness) == "ready" {
				return true
			}
		}
	}
	return !managed
}

// botHostState: why a host does not take the bot, as a phrase after the host's name; login is a missing sign-in and
// passing a state that ends by itself.
func botHostState(cs []*candidate, accounts []dispatchAccountRec, host, harness string) (why string, login, passing bool) {
	var first *candidate
	for _, c := range cs {
		if c.Host != host || c.Skipped == "" {
			continue
		}
		switch code, _ := ClassifyCauseString(c.Cause); code {
		case RefusalHostOverloaded, RefusalHostConcurrency:
			return "is busy", false, true
		case RefusalHostUpdating:
			return "is updating", false, true
		case RefusalHostOffline:
			return "is offline", false, false
		case RefusalHostPaused:
			return "is Paused", false, false
		}
		if first == nil {
			first = c
		}
	}
	if !botSignedIn(accounts, harness, host) {
		return "has no " + readinessHarnessLabel(harness) + " login", true, false
	}
	if first == nil {
		return "cannot take it", false, false
	}
	return "cannot take it (" + strings.TrimSuffix(first.Skipped, ".") + ")", false, false
}

// report keeps the line the bot's page and Live show and, when neither host takes the bot for a reason that does not
// end by itself, the Problem on the coordinator's list. best is the route the run starts on, nil while it waits.
func (b *botPlacement) report(q *Request, accounts []dispatchAccountRec, cs []*candidate, best *candidate, projectID, harness string) error {
	if b == nil || b.home == "" {
		return nil
	}
	cause := "bot-host:" + b.id
	line, blocked, waiting := "", false, false
	switch {
	case best != nil && best.Host == b.home:
	case best != nil:
		why, _, _ := botHostState(cs, accounts, b.home, harness)
		line = fmt.Sprintf("%s %s. %s works on the spare %s.", b.home, why, b.name, b.spare)
	case slices.ContainsFunc(cs, func(c *candidate) bool {
		code, _ := ClassifyCauseString(c.Cause)
		return code == RefusalBotSpareWait
	}):
		blocked, waiting = true, true
		line = fmt.Sprintf("%s is busy. %s's work waits; the spare %s takes it after %d min. Nobody needs to act.",
			b.home, b.name, b.spare, int(b.after.Minutes()))
	default:
		blocked = true
		why, login, passing := botHostState(cs, accounts, b.home, harness)
		line = b.home + " " + why
		if b.spare == "" {
			line += "; no spare is named"
		} else {
			spareWhy, spareLogin, sparePassing := botHostState(cs, accounts, b.spare, harness)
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
	if n == 0 || !blocked || waiting {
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
