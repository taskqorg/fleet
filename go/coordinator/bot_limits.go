// What a bot's run may not do, whatever its director may (owner decision 2026-12-23,
// docs/contracts/persistent-bots.md). A new operation of this kind gets a line in botRefusedOps.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	botHandUp         = ". Hand it up: problem_escalate with kind coordinator and the reason, or, without a Problem in hand, end the run with the request in its report"
	botNoControl      = "A bot's run cannot change a bot: its settings, instructions, duty, pause or picture, its own included" + botHandUp
	botNoAccess       = "A bot's run cannot change people, access, accounts, connections, budgets, hosts or a project's apps, or archive a project" + botHandUp
	botNoDefinitions  = "A bot's run cannot publish a profile, a skill or another shared definition. Propose the change as a pull request in the repository"
	botNoClose        = "A bot's run cannot close a pull request" + botHandUp
	botNoDelete       = "A bot's run cannot delete" + botHandUp
	botNoProjectGrant = "A bot's run cannot change this project setting: %s. Merge, acceptance, approvals, access and routing are a person's" + botHandUp
)

// botGuarded: the groups of operations (contracts/ops-<group>.schema.json) that hold access. A bot's run may write in
// them only by an operation of botAllowedOps, so a new one is refused until it gets a line there.
var botGuarded = map[string]string{"accounts": botNoAccess, "people": botNoAccess, "projects": botNoAccess, "telegram": botNoAccess, "hosts": botNoAccess, "bots": botNoControl}

// botAllowedOps: the writes a bot's run may do in the guarded groups, each with its reason.
var botAllowedOps = map[string]string{
	"access_grant_ask":        "asks a person",
	"budget_ask":              "asks a person",
	"connections_key_request": "asks a person",
	"project_app_ask":         "asks a person",
	"service_grant_ask":       "asks a person",

	"access_check":                "reads a provider's answer; without the check tool on the connection it is refused",
	"account_discover":            "reads a host's model catalogue",
	"subscription_limits_refresh": "reads the limits",
	"price_refresh":               "saves only prices that the official pages confirm",

	"focus_set":                "sets the focus of a conversation inside the director's projects",
	"project_create":           "takes only the settings a new project needs (botProjectStart)",
	"project_update":           "changes only botProjectSettings",
	"project_prepare_checkout": "prepares a checkout with the host's own login",

	"bot_memory_save":       "its own memory (botRunOwnOnly)",
	"bot_run":               "itself, while not paused (botRunMayStart)",
	"bot_stop":              "itself (botRunOwnOnly)",
	"bot_task_link":         "its own tasks (botRunOwnOnly)",
	"youtrack_comment_sync": "queues Fleet's fixed comment on a task's issue",
}

// botRefusedOps: refused operations of the other groups.
var botRefusedOps = map[string]string{
	"definition_save": botNoDefinitions, "definition_create": botNoDefinitions, "definition_publish": botNoDefinitions,
	"definition_take_repository": botNoDefinitions, "definition_add_skill": botNoDefinitions,
	"lab_promote": botNoDefinitions, "lab_personal_promote": botNoDefinitions,

	"publishing_close_pr": botNoClose,

	"object_delete": botNoDelete, "system_purge": botNoDelete, "artifact_purge": botNoDelete,
	"definition_delete": botNoDelete,
}

// botRefusal: why a bot's run may not call the operation, "" when it may.
func botRefusal(name string) string {
	o := contract.Operations[name]
	group := o.Group
	if strings.HasPrefix(name, "hosts_") { // in ops-executions
		group = "hosts"
	}
	if reason := botGuarded[group]; reason != "" && !o.Read && botAllowedOps[name] == "" {
		return reason
	}
	return botRefusedOps[name]
}

// botRefusedTools: the connection tools that merge, deploy or run a pipeline again. The gateway refuses them on the
// run's token, on every connection. botWorkerTools: those the worker of a bot's task keeps, because Fleet's own CI
// rerun (publishing_rerun_failed) does not reach a GitLab project.
var (
	botRefusedTools = []string{"mr_merge", "auto_merge_enable", "pipeline_run", "pipeline_retry", "job_retry"}
	botWorkerTools  = []string{"pipeline_retry", "job_retry"}
)

// botProjectSettings: the settings a bot's run may change. Any other one, a new or unknown one too, is a person's:
// integration.autoMerge is the owner's grant for merges in the project.
var botProjectSettings = []string{"name", "description", "domain", "color", "pattern", "contextFiles", "artifact_rules", "contextSources", "environments", "worktree", "scripts", "setupStart", "cleanup"}

// behalfBot: on whose behalf a new run works, "" for nobody: the one answer, which executionInsert writes into
// works_for_bot_id. A run hands its bot on to all that it starts.
func behalfBot(q *Request, row db.ExecutionInsertParams) (string, error) {
	task := row.TaskID
	if task == nil {
		task = row.ReviewTaskID
	}
	return unscoped(q, func() (string, error) {
		starters, err := turnStarters(q, row)
		if err != nil {
			return "", err
		}
		return q.db().ExecutionBehalfBot(q.ctx(), db.ExecutionBehalfBotParams{TaskID: task, ParentExecutionID: row.ParentExecutionID, SessionID: row.SessionID,
			ExperimentID: row.ExperimentID, Starters: starters})
	})
}

// turnStarters: who started a turn, as actors: the runs it goes on with (turnContinues), or the sender of its message,
// for a trigger who fired it and who saved it. None for another kind of run, a run with a parent of its own, and any
// other start by Fleet.
func turnStarters(q *Request, row db.ExecutionInsertParams) ([]string, error) {
	if row.Kind != db.ExecutionKindAgentRun || len(q.continues) > 0 {
		return append([]string{}, q.continues...), nil
	}
	data, starters := rawObject(recOf(row.Data)), []string{}
	for _, k := range []string{"parentExecutionId", "continuationOf", "pipelineStepId", "pipelineRunId", "automationSource"} {
		if data.text(k) != "" {
			return starters, nil
		}
	}
	add := func(actor string) {
		if actor != "" && actor != "fleet" && !strings.HasPrefix(actor, "host:") {
			starters = append(starters, actor)
		}
	}
	add(data.text("traceActor"))
	if trigger := data.text("launchTriggerId"); trigger != "" {
		saver, err := q.db().AuditTriggerSaver(q.ctx(), trigger)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		add(saver)
	}
	return starters, nil
}

// turnContinues keeps for turnStarters, until the result is called, the runs whose work this turn goes on with. Only
// Fleet's own requests name one: the request id of an agent's message is the agent's choice.
func turnContinues(q *Request, requestID string, prov *agentProvenance) (func(), error) {
	none := func() {}
	if prov == nil || prov.SentBy != "Fleet" && prov.AutomationSource == "" {
		return none, nil
	}
	ids, err := unscoped(q, func() ([]string, error) {
		return q.db().TurnContinues(q.ctx(), append([]string{requestID}, prov.Folded...))
	})
	if err != nil {
		return none, err
	}
	for _, id := range ids {
		q.continues = append(q.continues, "execution:"+id)
	}
	return func() { q.continues = nil }, nil
}

// runBot: the bot a run works for ("" for none), as behalfBot answered. Worker: a run on a task outside the bot's
// conversations; it may do no more than the bot, except botWorkerTools.
func runBot(q *Request, id string) (workingBot, error) {
	if q.tx == nil { // the gate of a long operation
		var bot workingBot
		err := q.app.store.Read(q.ctx(), q, func(q *Request) (err error) { bot, err = runBot(q, id); return err })
		return bot, err
	}
	bot, err := unscoped(q, func() (db.ExecutionBotRow, error) { return q.db().ExecutionBot(q.ctx(), id) })
	return workingBot(bot), err
}

type workingBot db.ExecutionBotRow

// callingBot: runBot of the calling run; none for a person.
func callingBot(q *Request) (workingBot, error) {
	id, run := strings.CutPrefix(q.agent, "execution:")
	if !run {
		return workingBot{}, nil
	}
	bot, err := runBot(q, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return workingBot{}, fail(403, "Execution rejected")
	}
	return bot, err
}

// botWithheldAnswers: the fields of a question's data whose answer gives access, money or a higher limit. A new question
// of this kind gets its field here. A request for site access or a key is answered by a person outside a run only
// (personalDecision, mayAnswerKeyRequest).
var botWithheldAnswers = []string{"approval", "budgetAsk", "budget", "deliveryAuthority"}

// botMayAnswer: such an answer never comes from a run that works for a bot, the worker of its task included.
func botMayAnswer(q *Request, data rawObject) error {
	if !slices.ContainsFunc(botWithheldAnswers, func(k string) bool { return jsonGiven(data[k]) }) {
		return nil
	}
	if caller, err := callingBot(q); err != nil || caller.Bot == "" {
		return err
	}
	return fail(403, "A bot's run cannot give an approval, access or a higher limit, whatever its director may. The question waits for a person")
}

func botMayCall(q *Request, name string) error {
	reason := botRefusal(name)
	if reason == "" {
		return nil
	}
	if caller, err := callingBot(q); err != nil || caller.Bot == "" {
		return err
	}
	return fail(403, reason)
}

// botToolsRefused: botRefusedTools for a token of a bot's run; none for a person's token or Fleet's own.
func botToolsRefused(q *Request, executionID string) ([]string, error) {
	bot, err := runBot(q, executionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || bot.Bot == "" {
		return nil, err
	}
	if bot.Worker {
		return slices.DeleteFunc(slices.Clone(botRefusedTools), func(t string) bool { return slices.Contains(botWorkerTools, t) }), nil
	}
	return botRefusedTools, nil
}

// botMaySaveProject compares the settings with their defaults filled in, as Fleet applies them.
func botMaySaveProject(q *Request, before, after json.RawMessage) error {
	caller, err := callingBot(q)
	if err != nil || caller.Bot == "" {
		return err
	}
	was, wasUnknown, err := projectSettings(before)
	if err != nil {
		return err
	}
	now, unknown, err := projectSettings(after)
	if err != nil {
		return err
	}
	for _, k := range unknown { // inside a setting too, such as integration.<new>
		if !slices.Contains(wasUnknown, k) {
			return fail(403, fmt.Sprintf(botNoProjectGrant, k))
		}
	}
	// A setting without a default stands as it was written.
	rawWas, rawNow := recOf(before), recOf(after)
	keys := slices.Concat(settingsOrder, slices.Sorted(maps.Keys(rawWas)), slices.Sorted(maps.Keys(rawNow)))
	for _, k := range keys {
		if !slices.Contains(settingsOrder, k) {
			was[k], now[k] = rawWas[k], rawNow[k]
		}
		if !slices.Contains(botProjectSettings, k) && !sameJSON(was[k], now[k]) {
			return fail(403, fmt.Sprintf(botNoProjectGrant, k))
		}
	}
	return nil
}

// botProjectStart: a project that a bot's run creates takes only botProjectSettings and what a new project needs to work.
// Every other setting is dropped to its default and named in left, except auto-merge: its default is on, so it is
// written off. A person sets the rest.
func botProjectStart(q *Request, bundle rawObject) (left []string, err error) {
	caller, err := callingBot(q)
	if err != nil || caller.Bot == "" {
		return nil, err
	}
	settings := recOf(bundle["settings"])
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		stricter := k == "data" && rawText(settings[k]) == "personal" // than the default, internal
		if !stricter && !slices.Contains(botProjectSettings, k) && !slices.Contains([]string{"id", "repos", "roles", "placement"}, k) {
			delete(settings, k)
			left = append(left, k)
		}
	}
	if _, unknown, err := projectSettings(settings); err != nil {
		return nil, err
	} else if len(unknown) > 0 { // inside a setting
		return nil, fail(403, fmt.Sprintf(botNoProjectGrant, unknown[0]))
	}
	settings["integration"] = jsonBytes(rawObject{"autoMerge": jsonBytes(false)})
	bundle["settings"] = jsonBytes(settings)
	return left, nil
}

// botRunOwnOnly: a bot's run starts and stops only its own bot, saves only that bot's memory and links only its tasks.
func botRunOwnOnly(q *Request, botID string) error {
	if caller, err := callingBot(q); err != nil || caller.Bot == "" || caller.Bot == botID {
		return err
	}
	return fail(403, "A bot's run cannot start or stop another bot, save its memory or link its tasks"+botHandUp)
}

// botRunMayStart: botRunOwnOnly for a start, and a paused bot does not start itself.
func botRunMayStart(q *Request, bot contract.BotRecord) error {
	if err := botRunOwnOnly(q, bot.Id); err != nil || !bot.Paused {
		return err
	}
	if caller, err := callingBot(q); err != nil || caller.Bot == "" {
		return err
	}
	return fail(403, "A bot's run cannot start its bot while the bot is paused"+botHandUp)
}

// botRunMayStop: botRunOwnOnly for a stop by execution. A conversation decides whose run it is: a task worker carries
// its bot's id too, and stopping one is ordinary work.
func botRunMayStop(q *Request, executionID string) error {
	if q.agent == "" {
		return nil
	}
	e, err := q.db().ExecutionByID(q.ctx(), executionID)
	if err == nil && e.SessionID != nil {
		var bot string
		if bot, err = q.db().SessionBotID(q.ctx(), *e.SessionID); err == nil && bot != "" {
			return botRunOwnOnly(q, bot)
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the stop itself answers for an unknown run
	}
	return err
}
