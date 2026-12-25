// What a bot's run may not do, whatever its director may (owner decision 2026-12-23,
// docs/contracts/persistent-bots.md). A new operation of this kind gets a line in botRefusedOps. A merge request of its
// own work is not one: the project's integration.autoMerge grants it, to a bot's run as to any other (botPromptLine).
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
	// botPersonMay: what the run tells a person who asked for the act.
	botPersonMay      = ". If a person asked for it: this run is limited because a bot started it or wrote its task's text. The person can do it himself, or start a new conversation or task of his own"
	botHandUp         = ". Hand it up: problem_escalate with kind coordinator and the reason, or, without a Problem in hand, end the run with the request in its report" + botPersonMay
	botNoControl      = "A bot's run cannot change a bot: its settings, instructions, duty, pause or picture, its own included" + botHandUp
	botNoAccess       = "A bot's run cannot change people, access, accounts, connections, budgets, hosts or a project's apps, or archive a project" + botHandUp
	botNoDefinitions  = "A bot's run cannot publish a profile, a skill or another shared definition. Propose the change as a pull request in the repository" + botPersonMay
	botNoClose        = "A bot's run cannot close a pull request" + botHandUp
	botNoDelete       = "A bot's run cannot delete" + botHandUp
	botNoProjectGrant = "A bot's run cannot change this project setting: %s. The settings for merge, acceptance, approvals, access, routing and the setup and teardown of a workspace are a person's: propose the value to him" + botHandUp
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

// botRefusedTools: the connection tools that merge, deploy, run a pipeline again or change a server. The gateway refuses them on the
// run's token, on every connection. botWorkerTools: those the worker of a bot's task keeps, because Fleet's own CI
// rerun (publishing_rerun_failed) does not reach a GitLab project.
var (
	botRefusedTools = []string{"mr_merge", "auto_merge_enable", "pipeline_run", "pipeline_retry", "job_retry", "server_restart", "server_release"}
	botWorkerTools  = []string{"pipeline_retry", "job_retry"}
)

// botLimitLine: the line in the prompt of a run that works for a bot. The tools of botRefusedTools are missing from its
// tool list, so no refusal explains them. botPromptLine ends it with the project's answer on merging.
const (
	botLimitLine = "This run works for a bot: a bot started it or wrote its task's text. So it has no tool to deploy, run a pipeline or restart a server's service, and Fleet refuses it changes of access, settings and approvals. If a person asks for one of these, say so: the person can do it himself, or start a new conversation or task of his own."
	botMergeOwn  = " Merging is different: integration.autoMerge is on in this project, so this run merges its own work. After green checks and a passing independent review, request the merge yourself with publishing_request_merge (request_merge in the project-publishing tools) and do not ask anybody. The merge tools of a connection stay refused."
	botMergeNone = " It does not merge either: that takes the project setting integration.autoMerge and a run that publishes the work."
)

// botPromptLine: botLimitLine, ended by what the run's own start payload says about merging. The executor makes the
// publishing tools from that payload and the profile list (projectRequirements).
func botPromptLine(p *contract.StartPayload, profile string) string {
	var s publishingProjectSettings
	err := lenientDecode(jsonBytes(p.Project), &s)
	if e := s.Execution; err == nil && !isTrue(p.ReadOnly) && e != nil && e.Forge && (len(e.Profiles) == 0 || slices.Contains(e.Profiles, profile)) && s.autoMerge() {
		return botLimitLine + botMergeOwn
	}
	return botLimitLine + botMergeNone
}

// generalBotProfiles: the general bots (config/agents/bot-*.json). Their runs read every project that the director may
// read and write only in their own (docs/contracts/persistent-bots.md#general-bots).
var generalBotProfiles = []string{"bot-claude", "bot-codex", "bot-antigravity"}

// generalBotHome: the project of the general bot that this run works for, "" for every other run. A task's worker is
// not one, and neither is a run in another project, which only a task created there can start.
func generalBotHome(q *Request, executionID, project string) (string, error) {
	run, err := runBot(q, executionID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (run.Bot == "" || run.Worker) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	bot, err := unscoped(q, func() (botFull, error) { return readBotFull(q, run.Bot) })
	if errors.Is(err, errNotFound) {
		return "", nil
	}
	if err != nil || bot.ProjectId != project || !slices.Contains(generalBotProfiles, bot.Settings.ProfileId) {
		return "", err
	}
	return bot.ProjectId, nil
}

// generalBotReads: the reads that their contract does not mark as read, because they run as long operations.
var generalBotReads = []string{"telemetry_trace", "telemetry_findings", "telemetry_disk", "execution_host_pressure",
	"ci_job_host_pressure", "gitlab_ci_pipeline", "host_diagnose", "host_read", "host_health", "host_metrics_series"}

// bindGeneralBot sets what a general bot's call reaches. A read reaches every project of the director. A write keeps to
// the bot's project, rows included, except task_create: a task is how it asks for a change elsewhere.
func (q *Request) bindGeneralBot(home, name string, args json.RawMessage) error {
	if contract.Operations[name].Read || slices.Contains(generalBotReads, name) || name == "project_readiness" && jsonPathString(args, "mode") == "status" {
		q.botReads = true
		return nil
	}
	if name == "task_create" {
		return nil
	}
	if p := jsonPathString(args, "projectId"); p != "" && p != home {
		return fail(403, "This bot changes nothing outside project "+home+". Create a task in the other project with task_create")
	}
	q.botHome = home
	return nil
}

// botProjectSettings: the settings a bot's run may change. Any other one, a new or unknown one too, is a person's:
// integration.autoMerge is the owner's grant for merges in the project, and scripts, setupStart and cleanup decide what
// runs on a host around each later run.
var botProjectSettings = []string{"name", "description", "domain", "color", "pattern", "contextFiles", "artifact_rules", "contextSources", "environments", "worktree"}

// behalfBot: on whose behalf a new run works, "" for nobody: the one answer, which executionInsert writes into
// works_for_bot_id. A run hands its bot on to all that it starts.
func behalfBot(q *Request, row db.ExecutionInsertParams, from starter) (string, error) {
	if len(from) == 0 {
		return "", fmt.Errorf("execution %s: nobody is named as its starter", row.ID)
	}
	task := row.TaskID
	if task == nil {
		task = row.ReviewTaskID
	}
	return unscoped(q, func() (bot string, err error) {
		if task != nil {
			if bot, err = q.db().TaskTextBot(q.ctx(), *task); err != nil {
				return "", err
			}
		}
		return q.db().ExecutionBehalfBot(q.ctx(), db.ExecutionBehalfBotParams{TaskBot: bot, ParentExecutionID: row.ParentExecutionID, SessionID: row.SessionID,
			ExperimentID: row.ExperimentID, Starters: from})
	})
}

// takesTaskText: the run gets the task's text now, at its placement, as it reads now (taskStartText).
func takesTaskText(q *Request, executionID, taskID string) error {
	_, err := unscoped(q, func() (string, error) {
		bot, err := q.db().TaskTextBot(q.ctx(), taskID)
		if err != nil || bot == "" {
			return "", err
		}
		return bot, q.db().ExecutionTakesTaskBot(q.ctx(), db.ExecutionTakesTaskBotParams{ID: executionID, Bot: bot})
	})
	return err
}

// taskEdited records who changed which fields of the task. It is how Fleet knows whose text a run on the task gets
// (TaskTextBot). The values stay in the task. by: the run that wrote the text, when the caller only applies it.
func taskEdited(q *Request, t db.Task, by string, next db.TaskUpdateFieldsParams) error {
	var fields []string
	for _, f := range []struct {
		name    string
		changed bool
	}{
		{"title", next.Title != nil && *next.Title != t.Title},
		{"expectedOutcome", next.ExpectedOutcome != nil && *next.ExpectedOutcome != deref(t.ExpectedOutcome)},
		{"liveCheck", next.LiveCheck != nil && liveCheckWriteChanges(t, *next.LiveCheck)},
		{"priority", next.Priority != nil && *next.Priority != t.Priority},
		{"resultDestination", next.ResultDestination != nil && *next.ResultDestination != deref(t.ResultDestination)},
		{"notBefore", next.SetNotBefore},
		{"repositoryId", next.SetRepository && deref(next.RepositoryID) != deref(t.RepositoryID)},
	} {
		if f.changed {
			fields = append(fields, f.name)
		}
	}
	if len(fields) == 0 {
		return nil
	}
	if by != "" {
		writer := *q
		writer.agent, q = "execution:"+by, &writer
	}
	return audit(q, "task:"+t.ID, "edited", nil, fields, auditExtra{ProjectID: t.ProjectID})
}

// starter: who started a run, as actors: runs ("execution:<id>"), people, or Fleet itself ("fleet:<reason>"). Every
// start names one: whoever wrote the text that the run gets, whoever sends it on. A person who sends, posts, answers or
// retries is that writer. Only for Fleet alone does the bot follow from whoever opened the conversation
// (ExecutionBehalfBot). Whose text the task is, executionInsert adds itself (TaskTextBot). Made by asks, fleetFor,
// goesOnWith, childEnd and actedBy only.
type starter []string

// fleetReason: why Fleet starts a run by itself, and why no run stands behind it.
type fleetReason string

const (
	fleetHostJob  fleetReason = "host-job"  // a check or a copy on a host that Fleet itself needs; no agent works in it
	fleetWake     fleetReason = "wake"      // Fleet tells a conversation what happened, in its own words
	fleetRecovery fleetReason = "recovery"  // the run before it stopped, and Fleet's timer continues the task
	fleetReview   fleetReason = "review"    // a review round that Fleet's rule or a person's answer opens
	fleetDelivery fleetReason = "delivery"  // the forge or the live site changed, not a run
	fleetTask     fleetReason = "task"      // a task's first start, when it becomes ready; who wrote the task counts beside this
	fleetSchedule fleetReason = "schedule"  // the clock fires a trigger; who saved it is named beside this
	fleetPipeline fleetReason = "pipeline"  // a person or the Lab starts the pipeline, outside any run
	fleetLab      fleetReason = "lab"       // the Lab's own queue; its experiment names who asked (ExecutionBehalfBot)
	fleetToolCall fleetReason = "tool-call" // a call on a person's token or by Fleet, outside any run
	fleetDerived  fleetReason = "derived"   // queued by a release that named no starter; Fleet derived it (startedFrom)
)

// fleetActor: Fleet's own act, by the closed list of names that Fleet writes for itself: "" and "operator" stand for a
// request without a login. Any other name is a run or a login that Fleet admitted: a person, his outside agent, or a
// machine such as site-agents that acts for one. A name that nobody knows counts as such a login too: a limit needs a
// bot's run behind it, and a new login must not lose its rights only because this list does not know it.
func fleetActor(actor string) bool {
	return slices.Contains([]string{"", "fleet", "Fleet", "operator"}, actor) || strings.HasPrefix(actor, "fleet:") || strings.HasPrefix(actor, "system:")
}

// actedBy: the start of a recorded actor, or Fleet's own (fleetActor).
func actedBy(actor string, why fleetReason) starter {
	if fleetActor(actor) {
		return starter{"fleet:" + string(why)}
	}
	return starter{actor}
}

// asks: the run or the login that makes this request, or whose recorded decision it carries out; Fleet for neither.
func asks(q *Request, why fleetReason) starter {
	switch {
	case q.asker != "":
		return actedBy(q.asker, why)
	case q.agent == "" && q.host != nil:
		return actedBy("", why)
	}
	return actedBy(actor(q, ""), why)
}

// fleetFor: Fleet's own start. In a request that a run makes, it is that run's. It is a login's when it carries out what
// that login decided (sendsPersonDecision, carriesPerson); any other request of a login leaves it Fleet's.
func fleetFor(q *Request, why fleetReason) starter {
	if by := asks(q, why); q.decided || strings.HasPrefix(by[0], "execution:") {
		return by
	}
	return actedBy("", why)
}

// fleetStart: nobody but Fleet is named.
func fleetStart(from starter) bool { return fleetActor(from[0]) && len(from) == 1 }

// goesOnWith: a start that goes on with the work of a run; Fleet's when there is none.
func goesOnWith(run string, why fleetReason) starter {
	if run == "" {
		return actedBy("", why)
	}
	return starter{"execution:" + run}
}

// childEnd: the end of a run in a conversation that another run opened. The report is the ended run's text.
func childEnd(run, openedBy string) starter {
	return goesOnWith(openedBy, fleetWake).and(goesOnWith(run, fleetWake))
}

// triggerSaver: who saved the trigger last. A run that saved it wrote its text; a person's trigger stays the person's.
func triggerSaver(q *Request, id string) (starter, error) {
	by, err := q.db().AuditTriggerSaver(q.ctx(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return actedBy(by, fleetSchedule), nil
}

// limitsSteer: the text works for a bot, and the running turn for nobody. Joined to that turn it would get around the
// limits, so it waits for a turn of its own.
func limitsSteer(q *Request, session, running string, from starter) (bool, error) {
	run, err := runBot(q, running)
	if err != nil || run.Bot != "" {
		return false, err
	}
	bot, err := unscoped(q, func() (string, error) {
		return q.db().ExecutionBehalfBot(q.ctx(), db.ExecutionBehalfBotParams{SessionID: &session, Starters: from})
	})
	return bot != "", err
}

func (s starter) and(other starter) starter { return slices.Concat(s, other) }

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
	return fail(403, "A bot's run cannot give an approval, access or a higher limit, whatever its director may. The question waits for a person"+botPersonMay)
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
