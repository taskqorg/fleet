// Whom a run works for, who started it, and the few limits that are a bot's own (docs/contracts/persistent-bots.md).
// What is closed to every agent: closed_ops.go.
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

// noProjectGrant: agentMaySaveProject's refusal.
const noProjectGrant = "An agent cannot change this project setting: %s. It is a person's: propose the value to him" + handUp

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

// botRead: the call only reads.
func botRead(name string, args json.RawMessage) bool {
	return contract.Operations[name].Read || slices.Contains(generalBotReads, name) || name == "project_readiness" && jsonPathString(args, "mode") == "status"
}

// readsPastFocus: a read of the Fleet duty bot or of a PM that names a project within its director's grants. Focus is a
// filter that the run itself can move there with focus_set (projectSetCheck asks the same grant), so it does not refuse
// the read. A viewer's PM cannot call focus_set, so its focus stays. execution_status is left out: whose session it may
// read is a rule of ownership, not of focus.
func readsPastFocus(profile string, director *Person, name string, args json.RawMessage) bool {
	project := jsonPathString(args, "projectId")
	return (profile == fleetOpsProfileID || profile == "pm" && !isViewer(director)) && project != "" && name != "execution_status" && botRead(name, args) && mayAccessProjectID(director, project)
}

// bindGeneralBot sets what a general bot's call reaches. A read reaches every project of the director. A write keeps to
// the bot's project, rows included, except task_create: a task is how it asks for a change elsewhere.
func (q *Request) bindGeneralBot(home, name string, args json.RawMessage) error {
	if botRead(name, args) {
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
		{"placement", next.SetPlacement},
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

func (s starter) and(other starter) starter { return slices.Concat(s, other) }

// runBot: the bot a run works for ("" for none), as behalfBot answered. Worker: a run on a task outside the bot's
// conversations.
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

// inPersonSettings: what only a signed-in person changes, on every route. Such a setting decides what an agent may accept or
// approve, so it stays closed to a service login that agents share, too.
var inPersonSettings = [][2]string{{"approvals"}, {"integration", "visualAcceptance"}, {"integration", "visualConditions"}}

// agentMaySaveProject compares the settings with their defaults filled in, as Fleet applies them. No agent changes the
// merge and acceptance grant or the approvals: that widens its own rights. A bot's run keeps to botProjectSettings.
func agentMaySaveProject(q *Request, before, after json.RawMessage) error {
	if answersInPerson(q) {
		return nil
	}
	caller, err := callingBot(q)
	if err != nil {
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
	for _, k := range inPersonSettings {
		a, b := was[k[0]], now[k[0]]
		if k[1] != "" {
			a, b = recOf(a)[k[1]], recOf(b)[k[1]]
		}
		if !sameJSON(a, b) {
			return fail(403, fmt.Sprintf(noProjectGrant, strings.TrimSuffix(k[0]+"."+k[1], ".")))
		}
	}
	if !byAgent(q) {
		return nil
	}
	previousSites, nextSites := agentView[siteAccessProject](was), agentView[siteAccessProject](now)
	if previousSites.Config != nil {
		for _, target := range previousSites.Config.Targets {
			if !isTrue(target.ExplicitSessionOnly) {
				continue
			}
			next := nextSites.target(target.Id)
			if next == nil || !isTrue(next.ExplicitSessionOnly) {
				return fail(403, fmt.Sprintf(noProjectGrant, "agentSiteAccess.targets."+target.Id+".explicitSessionOnly"))
			}
		}
	}
	if caller.Bot == "" {
		for _, k := range []string{"integration", "approvals"} {
			if !sameJSON(was[k], now[k]) {
				return fail(403, fmt.Sprintf(noProjectGrant, k))
			}
		}
		return nil
	}
	for _, k := range unknown { // inside a setting too, such as integration.<new>
		if !slices.Contains(wasUnknown, k) {
			return fail(403, fmt.Sprintf(noProjectGrant, k))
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
			return fail(403, fmt.Sprintf(noProjectGrant, k))
		}
	}
	return nil
}

// agentProjectStart: a project that an agent creates takes no merge grant and no approvals of its own; one that a bot's
// run creates takes only botProjectSettings and what a new project needs to work. A dropped setting stays at its default
// and is named in left, except auto-merge: its default is on, so it is written off. A person sets the rest.
func agentProjectStart(q *Request, bundle rawObject) (left []string, err error) {
	if answersInPerson(q) {
		return nil, nil
	}
	if !byAgent(q) {
		return nil, agentMaySaveProject(q, json.RawMessage(`{}`), bundle["settings"])
	}
	caller, err := callingBot(q)
	if err != nil {
		return nil, err
	}
	settings := recOf(bundle["settings"])
	for _, k := range slices.Sorted(maps.Keys(settings)) {
		stricter := k == "data" && rawText(settings[k]) == "personal" // than the default, internal
		kept := caller.Bot == "" && k != "integration" && k != "approvals"
		if !kept && !stricter && !slices.Contains(botProjectSettings, k) && !slices.Contains([]string{"id", "repos", "roles", "placement"}, k) {
			delete(settings, k)
			left = append(left, k)
		}
	}
	if _, unknown, err := projectSettings(settings); err != nil {
		return nil, err
	} else if caller.Bot != "" && len(unknown) > 0 { // inside a setting
		return nil, fail(403, fmt.Sprintf(noProjectGrant, unknown[0]))
	}
	settings["integration"] = jsonBytes(rawObject{"autoMerge": jsonBytes(false)})
	bundle["settings"] = jsonBytes(settings)
	return left, nil
}

// botRunMayStart: the pause of a bot's own schedule holds against its own runs.
func botRunMayStart(q *Request, bot contract.BotRecord) error {
	if !bot.Paused {
		return nil
	}
	if caller, err := callingBot(q); err != nil || caller.Bot != bot.Id {
		return err
	}
	return fail(403, "A bot's run cannot start or resume its own bot while the bot is paused"+handUp)
}
