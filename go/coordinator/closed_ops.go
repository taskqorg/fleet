// The one list of what no agent does, whoever it works for (owner decision 2026-12-25,
// docs/contracts/persistent-bots.md#closed-to-every-agent). Everything else is open to an agent as to its director.
package main

import (
	"errors"
	"slices"
	"strings"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// closedToAgents: the operations no agent may call, by what each would do. Accepting or reviewing own work and widening
// rights through project settings depend on the target: mayDecideTask, publishing_record_code_review and
// agentMaySaveProject. Stopping another's work: agentMayStop and agentMayStopBot.
// Open to a run, but not offered on the Hub: host_diagnose and host_diagnosis, whose report carries the host's log and names the
// work of every project on that host, also of one closed to outside agents; and
// task_live_check_attach, with which an outside session could attach its own evidence for its own work and so close the task.
// Installation harness preference uses balance_agent_preference_set with an owner approval.
// The person's own right decides every call of an operation that is not here.
//
// The source of each line. The owner accepted one sentence on 2026-12-25 (translated): "Closed to agents: keys, money, the access
// of people; removing for good; messages to live users; widening its own rights; accepting and checking its own work; stopping the
// work of others. An agent may do the rest if the person it works for may." He named no operation: each name is an agent's reading
// of that sentence. A line that the sentence does not cover says "no words of the owner found". On 2026-12-29 he opened the general
// balance, bots' instructions, connecting and disconnecting a YouTrack project, the pause and limits of connections, and a
// subscription's fee and plan name.
var closedToAgents = func() map[string]string {
	out := map[string]string{}
	for _, line := range []struct{ what, names string }{
		// "keys". account_connect also binds a login that it finds on a host to the subscription, whose runs then use it.
		{"reach a key value", `account_connect connections_key_add connections_key_move connections_key_state connections_set_http
			connections_token_create connections_token_revoke connections_token_set hosts_register hosts_rotate_secret
			project_app_key_take project_app_rotate service_grant_enroll service_grant_maintain service_grant_take telegram_link_code`},
		// No words of the owner found: it orders keys and shows none.
		{"reach a key value", `connections_set_key_policy`},
		// "money". access_onboard also sets a connection's budget and opens a new connection to every project.
		{"change money or a budget", `access_onboard budget_delete budget_set`},
		// "the access of people". A method that lab_promote publishes carries its host, account and profile to people who may not
		// set them. youtrack_project_connect has its own check: agentMayConnectYoutrack.
		{"change the access of people", `access_grant_people access_grant_revoke agent_connection_disconnect
			agent_connections_revoke_person lab_promote local_agent_disconnect people_set people_update person_group_change
			project_app_revoke project_app_set project_initial_access_revoke project_person_groups_change service_grant_revoke
			telegram_person_set`},
		// "removing for good".
		{"remove anything for good", `account_delete artifact_purge connections_delete definition_delete hosts_remove object_delete
			project_archive system_purge trigger_delete`},
		// No words of the owner found: it removes a checkout from one host.
		{"remove anything for good", `host_project_remove`},
		// "widening its own rights".
		{"widen its own rights", `access_server_add connections_set_access connections_set_tools definition_create definition_save`},
		// No words of the owner found.
		{"widen its own rights", `definition_add_skill definition_publish definition_take_repository transport_authorize`},
	} {
		for _, name := range strings.Fields(line.names) {
			out[name] = line.what
		}
	}
	return out
}()

// agentRefusedTools: the connection tools no run holds: they pass around the human-stop check of
// publishing_request_merge. The text that the owner accepted on 2026-12-25 names it: merging past the checks stays closed.
var agentRefusedTools = []string{"mr_merge", "auto_merge_enable"}

const handUp = ". Hand it up: problem_escalate with kind coordinator and the reason, when your tools offer it and you hold a Problem; otherwise end the run or your answer with the request"

func closed(what string) error { return fail(403, "Closed to every agent: it cannot "+what+handUp) }

// byAgent: a run, or an outside agent on a person's hub connection, whose browser operations carry no q.agent.
func byAgent(q *Request) bool { return q.agent != "" || q.hubFleet != nil }

// agentAccountFields: what an agent writes with account_update (owner decision 2026-12-29): the plan's name and the monthly fee that
// the owner named. The holder, the pause, the thresholds and every other field stay with a person.
var agentAccountFields = []string{"accountId", "plan", "monthlyFeeUsd"}

// installationWide: open to agents, but they change the whole installation, so a general bot (generalBotProfiles) does not call them.
var installationWide = []string{"account_update", "balance_set", "balance_undo", "connections_set_intake", "connections_set_limits"}

// agentMayCall is asked at the one gate of every operation (authorizeOp).
func agentMayCall(q *Request, name string) error {
	if what := closedToAgents[name]; what != "" && byAgent(q) {
		// The owner's Hub may change direct service assignments. The audience operation checks the exact targets.
		if name != accessGrantPeopleOp || !grantAudienceHubCall(q) {
			return closed(what)
		}
	}
	if q.botHome != "" && slices.Contains(installationWide, name) {
		return fail(403, "This bot changes nothing outside project "+q.botHome)
	}
	return nil
}

// agentMayConnectYoutrack: a binding gives its YouTrack reviewer the rights of a Fleet person ("the access of people", 2026-12-25).
// A person makes the first connection and names both; an agent changes or reconnects it with the same two,
// and does not turn on agentHandoff, with which agents' own assignments start tasks.
func agentMayConnectYoutrack(q *Request, saved, next db.YoutrackBinding) error {
	switch {
	case !byAgent(q):
		return nil
	case saved.ID == "" || saved.ReviewerUserID != next.ReviewerUserID || saved.ReviewerPerson != next.ReviewerPerson:
		return closed("change the access of people: a person names the YouTrack reviewer and whose rights the tasks get")
	case next.AgentHandoff && !saved.AgentHandoff:
		return closed("widen its own rights: a person turns agentHandoff on")
	}
	return nil
}

// withheldAnswers: the fields of a question's data whose answer gives access, money or a higher limit. A new question of
// this kind gets its field here. Only a person it is addressed to answers it. Source: "money" and "the access of people"
// (2026-12-25); for deliveryAuthority no words of the owner found.
var withheldAnswers = []string{"approval", "budgetAsk", "budget", "deliveryAuthority"}

func agentMayAnswer(q *Request, data rawObject) error {
	if !byAgent(q) || !slices.ContainsFunc(withheldAnswers, func(k string) bool { return jsonGiven(data[k]) }) {
		return nil
	}
	return closed("give an approval, access or a higher limit; the question waits for a person")
}

// agentMayStopBot: a run stops or pauses only the bot it works for ("stopping the work of others", 2026-12-25).
func agentMayStopBot(q *Request, botID string) error {
	if !byAgent(q) {
		return nil
	}
	if caller, err := callingBot(q); err != nil || caller.Bot == botID {
		return err
	}
	return closed("stop another agent's work")
}

// agentMayEditBot: a bot's settings name its profile and projects, so its own run does not save them ("widening its own rights",
// 2026-12-25).
func agentMayEditBot(q *Request, botID string) error {
	if caller, err := callingBot(q); err != nil || caller.Bot != botID {
		return err
	}
	return closed("widen its own rights")
}

// agentMayStop: a run stops only itself, its conversation's runs and what they started ("stopping the work of others", 2026-12-25).
func agentMayStop(q *Request, executionID string) error {
	if !byAgent(q) {
		return nil
	}
	self, run := strings.CutPrefix(q.agent, "execution:")
	if !run {
		return closed("stop another agent's work")
	}
	caller, err := getExecution(q, self)
	if err != nil {
		return err
	}
	seen, next := map[string]bool{}, []string{executionID}
	for len(next) > 0 {
		id := next[0]
		next = next[1:]
		if id == "" || seen[id] {
			continue
		}
		if id == self {
			return nil
		}
		seen[id] = true
		e, err := getExecution(q, id)
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errNotFound) {
			if id == executionID {
				return nil // the stop itself answers for an unknown run
			}
			continue
		}
		if err != nil {
			return err
		}
		next = append(next, e.ParentExecutionID)
		if e.SessionID == "" {
			continue
		}
		if e.SessionID == caller.SessionID {
			return nil
		}
		s, err := sessionByID(q, e.SessionID)
		if err != nil {
			return err
		}
		next = append(next, s.CreatedByExecutionID, s.ParentExecutionID)
	}
	return closed("stop another agent's work")
}
