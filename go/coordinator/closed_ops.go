// The one list of what no agent does, whoever it works for (owner decision 2026-12-25,
// docs/contracts/persistent-bots.md#closed-to-every-agent). Everything else is open to an agent as to its director.
package main

import (
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// closedToAgents: the operations no agent may call, by what each would do. Accepting or reviewing own work and widening
// rights through project settings depend on the target: mayDecideTask, publishing_record_code_review and
// agentMaySaveProject. Stopping another's work: agentMayStop and agentMayStopBot.
// Open to a run, but not offered on the Hub: host_diagnose and host_diagnosis, whose report carries the host's log and names the
// work of every project on that host, also of one closed to outside agents; and
// task_live_check_attach, with which an outside session could attach its own evidence for its own work and so close the task.
// Installation harness preference uses balance_agent_preference_set with an owner approval. The capacity numbers of placement
// have balance_capacity_set (owner decision 2026-12-29). Both general balance writes stay closed.
var closedToAgents = func() map[string]string {
	out := map[string]string{}
	for what, names := range map[string]string{
		"reach a key value": `account_connect connections_key_add connections_key_move connections_key_state connections_set_http
			connections_set_key_policy connections_token_create connections_token_revoke connections_token_set hosts_register
			hosts_rotate_secret project_app_key_take project_app_rotate service_grant_enroll service_grant_maintain service_grant_take
			telegram_link_code`,
		"change money or a budget": `account_create account_quotas_link account_update balance_set balance_undo budget_delete
			budget_set price_add price_refresh`,
		"change the access of people": `access_grant_people access_grant_revoke agent_connection_disconnect agent_connections_revoke_person
			local_agent_disconnect people_access_sync people_set people_update person_group_change project_app_revoke
			project_app_set project_initial_access_revoke project_person_groups_change service_grant_revoke telegram_person_set`,
		"remove anything for good": `account_delete artifact_purge connections_delete definition_delete hosts_remove object_delete
			project_archive host_project_remove publishing_close_pr system_purge trigger_delete`,
		"widen its own rights": `access_onboard access_server_add connections_create connections_set_access connections_set_intake
			connections_set_limits connections_set_tools definition_add_skill definition_create definition_publish definition_save
			definition_take_repository lab_promote transport_authorize youtrack_hooks_connect
			youtrack_project_connect youtrack_project_disconnect`,
	} {
		for _, name := range strings.Fields(names) {
			out[name] = what
		}
	}
	return out
}()

// agentRefusedTools: the connection tools no run holds: they pass around the human-stop check of
// publishing_request_merge.
var agentRefusedTools = []string{"mr_merge", "auto_merge_enable"}

const handUp = ". Hand it up: problem_escalate with kind coordinator and the reason, when your tools offer it and you hold a Problem; otherwise end the run or your answer with the request"

func closed(what string) error { return fail(403, "Closed to every agent: it cannot "+what+handUp) }

// byAgent: a run, or an outside agent on a person's hub connection, whose browser operations carry no q.agent.
func byAgent(q *Request) bool { return q.agent != "" || q.hubFleet != nil }

// agentMayCall is asked at the one gate of every operation (authorizeOp).
func agentMayCall(q *Request, name string) error {
	if what := closedToAgents[name]; what != "" && byAgent(q) {
		return closed(what)
	}
	return nil
}

// withheldAnswers: the fields of a question's data whose answer gives access, money or a higher limit. A new question of
// this kind gets its field here. Only a person it is addressed to answers it.
var withheldAnswers = []string{"approval", "budgetAsk", "budget", "deliveryAuthority"}

func agentMayAnswer(q *Request, data rawObject) error {
	if !byAgent(q) || !slices.ContainsFunc(withheldAnswers, func(k string) bool { return jsonGiven(data[k]) }) {
		return nil
	}
	return closed("give an approval, access or a higher limit; the question waits for a person")
}

// agentMayStopBot: a run stops or pauses only the bot it works for.
func agentMayStopBot(q *Request, botID string) error {
	if !byAgent(q) {
		return nil
	}
	if caller, err := callingBot(q); err != nil || caller.Bot == botID {
		return err
	}
	return closed("stop another agent's work")
}

// agentMayEditBot: a bot's settings name its profile and projects, so its own run does not save them.
func agentMayEditBot(q *Request, botID string) error {
	if caller, err := callingBot(q); err != nil || caller.Bot != botID {
		return err
	}
	return closed("widen its own rights")
}

// agentMayStop: a run stops only itself, its conversation's runs and what they started.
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
