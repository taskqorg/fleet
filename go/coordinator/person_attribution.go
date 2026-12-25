package main

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// personRequests: a person makes this request, not an agent run, a machine on a person's behalf, or Fleet in a
// person's name.
func personRequests(q *Request) bool {
	return q.person != nil && q.agent == "" && q.host == nil && q.caller == nil && !q.borrowedPerson &&
		!q.person.machine() && !isManagedMachinePrincipal(q.person)
}

// borrowsPerson: call it before q.person is replaced by the director a start runs for. A start that Fleet or an agent
// makes stays automatic whatever name it carries. The result restores q.
func borrowsPerson(q *Request) func() {
	before, asker := q.borrowedPerson, q.asker
	q.borrowedPerson = before || q.person == nil || q.agent != ""
	q.asker = firstString(asker, actor(q, "fleet"))
	return func() { q.borrowedPerson, q.asker = before, asker }
}

// sendsPersonDecision: the messages sent until the result is called carry the decision of the person who makes this
// request, although Fleet writes them. A machine login and an outside agent can also decide who starts a run (decided).
func sendsPersonDecision(q *Request) func() {
	before, decided := q.personDecision, q.decided
	q.personDecision = before || personRequests(q)
	q.decided = decided || !fleetStart(asks(q, fleetWake))
	return func() { q.personDecision, q.decided = before, decided }
}

// carriesPerson is sendsPersonDecision for what Fleet does later, in its own request, with what by has decided or sent:
// a recorded answer, the actor of a run. A name that Fleet can also carry in its own act needs more proof (carriesAsker).
func carriesPerson(q *Request, by string) func() {
	before, decided, asker := q.personDecision, q.decided, q.asker
	q.asker, q.decided = firstString(by, asker), decided || !fleetActor(by)
	p := q.peopleSnapshot().person(by)
	q.personDecision = before || personEmail.MatchString(by) && (p == nil || !p.machine() && !isManagedMachinePrincipal(p))
	return func() { q.personDecision, q.decided, q.asker = before, decided, asker }
}

// automaticMessage: nobody asked for the run that this message starts. It is decided once, when the message is sent, and
// kept with it: the request that later promotes the queue can be anybody's.
func automaticMessage(q *Request, taskID, source string) bool {
	switch {
	case q.personDecision:
		return false
	case q.borrowedPerson || source == "wake" || source == "trigger":
		return true
	case source == "transition":
		return !personRequests(q)
	}
	return q.agent != "" && q.agentRunTask != taskID
}

// automatic: automaticMessage of a queued message. One queued before Fleet recorded it is judged by its sender.
func (m *agentQueued) automatic() bool {
	return sentAutomatically(m.Automatic, m.SentBy, m.TraceActor)
}

func sentAutomatically(mark *bool, sentBy, traceActor string) bool {
	if mark != nil {
		return *mark
	}
	return sentBy == "Fleet" || strings.HasPrefix(traceActor, "execution:")
}

// carriesAsker is carriesPerson for the result of a run: who asked for it. The name alone proves nothing, because a timed
// trigger is sent in the name of the person who saved it: a run that started automatically is no person's act. Fleet
// never acts in the name of an outside agent, so that name does prove whose act it is. For a result that goes to a bot, a
// run that another bot run started was asked for by whoever asked for that run, back to the first one.
func carriesAsker(q *Request, executionID string, toBot bool) (func(), error) {
	none := func() {}
	for {
		asked, err := q.db().BotTurnMessage(q.ctx(), &executionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return none, nil
		}
		if err != nil {
			return none, err
		}
		if by, ok := strings.CutPrefix(asked.TraceActor, "execution:"); ok && toBot && by != executionID {
			if bot, err := q.db().ExecutionBotID(q.ctx(), by); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return none, err
			} else if bot != "" {
				executionID = by
				continue
			}
		}
		m, err := messageOf(asked.Message)
		if err != nil || sentAutomatically(m.Automatic, m.SentBy, asked.TraceActor) && !strings.HasPrefix(asked.TraceActor, "agent-connection:") {
			return none, err
		}
		if m.Source == "wake" { // a result that already answered a person's request (automaticMessage)
			before := q.personDecision
			q.personDecision = true
			return func() { q.personDecision = before }, nil
		}
		return carriesPerson(q, asked.TraceActor), nil
	}
}

// automaticTaskStart: nobody asked for this start of the task's own conversation. Not automatic: a person's message or
// decision; a start by a run of the same task; a replaced start and the steps of a pipeline that already go on.
// Independent reviews and bot conversations are separate.
func automaticTaskStart(s *agentSession, taskID string, prov *agentProvenance) bool {
	if taskID == "" || s.BotID != "" || s.ReviewTaskID != "" || s.Role == "reviewer" {
		return false
	}
	if prov == nil {
		return true
	}
	if prov.AutomationSource != "" {
		return prov.AutomationSource == "child-result"
	}
	return prov.Automatic == nil || *prov.Automatic
}
