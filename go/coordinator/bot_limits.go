// What a bot's run may not do, whatever its director may (owner decision 2026-12-23,
// docs/contracts/persistent-bots.md). A new operation of this kind gets a line in botRefusedOps.
package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	botNoControl      = "A bot's run cannot change the settings, instructions, duty or pause of any bot, its own included. Hand it up to the coordinator with the reason"
	botNoDefinitions  = "A bot's run cannot publish a profile, a skill or another shared definition. Propose the change as a pull request in the repository"
	botNoClose        = "A bot's run cannot close a pull request. Hand it up to the coordinator with the reason"
	botNoDelete       = "A bot's run cannot delete. Hand it up to the coordinator with what should be deleted and why"
	botNoAccess       = "A bot's run cannot change access or the tools of a connection. Hand it up to the coordinator with the reason"
	botNoProjectGrant = "A bot's run cannot change the project settings for merge, acceptance, approvals, access or routing. Hand it up to the coordinator with the reason: "
)

var botRefusedOps = map[string]string{
	"bot_settings_save": botNoControl, "bot_pause": botNoControl, "youtrack_project_connect": botNoControl,

	"definition_save": botNoDefinitions, "definition_create": botNoDefinitions, "definition_publish": botNoDefinitions,
	"definition_take_repository": botNoDefinitions, "definition_add_skill": botNoDefinitions,
	"lab_promote": botNoDefinitions, "lab_personal_promote": botNoDefinitions,

	"publishing_close_pr": botNoClose,

	"connections_set_tools": botNoAccess, "connections_set_access": botNoAccess, "access_grant_revoke": botNoAccess,

	"object_delete": botNoDelete, "system_purge": botNoDelete, "artifact_purge": botNoDelete, "project_archive": botNoDelete,
	"definition_delete": botNoDelete, "account_delete": botNoDelete, "connections_delete": botNoDelete, "hosts_remove": botNoDelete,
}

// botRefusedTools: the connection tools that merge, deploy or run a pipeline again. The gateway refuses them on the
// run's token, on every connection. botWorkerTools: those the worker of a bot's task keeps, because Fleet's own CI
// rerun (publishing_rerun_failed) does not reach a GitLab project.
var (
	botRefusedTools = []string{"mr_merge", "auto_merge_enable", "pipeline_run", "pipeline_retry", "job_retry"}
	botWorkerTools  = []string{"pipeline_retry", "job_retry"}
)

// botProjectSettings: the settings of settingsOrder a bot's run may change. Any other one, a new one too, is a
// person's: integration.autoMerge is the owner's grant for merges in the project.
var botProjectSettings = []string{"contextSources", "environments", "worktree", "scripts", "setupStart", "cleanup"}

// runBot: the bot a run works for ("" for none): bot_id for its own runs and the runs they started
// (resolveExecutionBotID), spend_bot_id for the worker of a task linked to the bot (writeExecutionRecord). Worker: a
// run on a task outside the bot's conversations; it may do no more than the bot, except botWorkerTools.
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

func botMayCall(q *Request, name string) error {
	reason, listed := botRefusedOps[name]
	if !listed {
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
	was, _, err := projectSettings(before)
	if err != nil {
		return err
	}
	now, _, err := projectSettings(after)
	if err != nil {
		return err
	}
	for _, k := range settingsOrder {
		if !slices.Contains(botProjectSettings, k) && !sameJSON(was[k], now[k]) {
			return fail(403, botNoProjectGrant+k)
		}
	}
	return nil
}

// botProjectStart: a project that a bot's run creates starts with auto-merge off, written into its settings, since the
// default is on. A person turns it on: botMaySaveProject refuses that to a bot.
func botProjectStart(q *Request, bundle rawObject) error {
	caller, err := callingBot(q)
	if err != nil || caller.Bot == "" {
		return err
	}
	settings := recOf(bundle["settings"])
	integration := recOf(settings["integration"])
	integration["autoMerge"] = jsonBytes(false)
	settings["integration"] = jsonBytes(integration)
	bundle["settings"] = jsonBytes(settings)
	return nil
}

// botRunOwnOnly: a bot's run starts and stops only its own bot, and saves only that bot's memory.
func botRunOwnOnly(q *Request, botID string) error {
	if caller, err := callingBot(q); err != nil || caller.Bot == "" || caller.Bot == botID {
		return err
	}
	return fail(403, "A bot's run cannot start or stop another bot or save its memory. Hand it up to the coordinator with the reason")
}

// botRunMayStart: botRunOwnOnly for a start, and a paused bot does not start itself.
func botRunMayStart(q *Request, bot contract.BotRecord) error {
	if err := botRunOwnOnly(q, bot.Id); err != nil || !bot.Paused {
		return err
	}
	if caller, err := callingBot(q); err != nil || caller.Bot == "" {
		return err
	}
	return fail(403, "A bot's run cannot start its bot while the bot is paused. Hand it up to the coordinator with the reason")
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
