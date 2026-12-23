// Persistent bot settings, scoped memory, and runtime operations.
package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

var botIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func init() {
	op("bot_list", botList)
	op("bot_get", botGet)
	op("bot_settings_save", botSettingsSave)
	op("bot_memory_save", botMemorySave)
	op("bot_run", botRunOp)
	op("bot_pause", botPauseOp)
	op("bot_stop", botStopOp)
	op("bot_runs", botRunsOp)
	op("bot_tasks", botTasksOp)
	op("bot_task_link", botTaskLinkOp)
}

type botFull struct {
	contract.BotRecord
	RevisionCreatedAt time.Time
	PausedBy          *string
	ResumedAt         *time.Time
}

func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

// botListRunState: bot_list's latest run state (empty: none; preparing reads as queued).
func botListRunState(s string) *string {
	if s == "preparing" {
		return ptr("queued")
	}
	return optStr(s)
}

// botRunStateOf: a bot run's state from its execution's (a preparing run is queued); nil without a run.
func botRunStateOf(s *db.ExecutionState) *string {
	if s == nil {
		return nil
	}
	if *s == "preparing" {
		return ptr("queued")
	}
	return ptr(string(*s))
}

// firstTime: the first time given.
func firstTime(ts ...*time.Time) *time.Time {
	for _, t := range ts {
		if t != nil {
			return t
		}
	}
	return nil
}

func botList(q *Request, r *contract.BotListRequest) (contract.BotListReply, error) {
	out := contract.BotListReply{Bots: []contract.BotListItem{}}
	if r.ProjectId != nil && projectSettingsOf(q, *r.ProjectId) == nil {
		return out, errNotFound
	}
	rows, err := q.db().BotList(q.ctx(), db.BotListParams{ProjectID: r.ProjectId, ProjectIds: r.ProjectIds, ExcludeProjectIds: r.ExcludeProjectIds})
	for _, row := range rows {
		out.Bots = append(out.Bots, contract.BotListItem{
			Id:             row.ID,
			Code:           row.Code,
			ProjectId:      row.ProjectID,
			Name:           row.Name,
			Purpose:        row.Purpose,
			Revision:       int64(row.Revision),
			Paused:         row.Paused,
			ConversationId: row.ConversationID,
			ActiveRunId:    optStr(row.ActiveRunID),
			LastRunState:   botListRunState(row.LastRunState),
			LastRunAt:      formatTimePtr(nonEpoch(row.LastRunAt.Time)),
			Avatar:         botAvatarOf(row.AvatarArtifactID, row.AvatarMediaType, row.AvatarStillArtifactID, row.AvatarGlow),
			NeedsYou:       row.NeedsYou,
			AutoColor:      nonEmptyPtr(row.AutoColor),
			Color:          nonEmptyPtr(row.IdentityColor),
			Pattern:        nonEmptyPtr(row.IdentityPattern),
		})
	}
	return out, err
}

func readBotFull(q *Request, id string) (botFull, error) {
	row, err := q.db().BotGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return botFull{}, errNotFound
	}
	if err != nil {
		return botFull{}, err
	}
	var pausedBy *string
	if row.Paused { // paused_by keeps the last pauser after a resume
		pausedBy = row.PausedBy
	}
	rec := contract.BotRecord{
		Id:             row.ID,
		Code:           row.Code,
		ProjectId:      row.ProjectID,
		Director:       row.Director,
		Revision:       int64(row.Revision),
		Memory:         row.Memory,
		MemoryRevision: int64(row.MemoryRevision),
		Paused:         row.Paused,
		ConversationId: row.ConversationID,
		PausedAt:       formatTimePtr(row.PausedAt),
		PausedBy:       pausedBy,
		ActiveRunId:    row.ActiveRunID,
		LastRunAt:      formatTimePtr(firstTime(row.LastRunStartedAt, row.LastRunAt)),
		LastRunState:   botRunStateOf(row.LastRunState),
		Avatar:         botAvatarOf(row.AvatarArtifactID, row.AvatarMediaType, row.AvatarStillArtifactID, row.AvatarGlow),
		NeedsYou:       row.NeedsYou,
		AutoColor:      nonEmptyPtr(row.AutoColor),
		Color:          nonEmptyPtr(row.IdentityColor),
		Pattern:        nonEmptyPtr(row.IdentityPattern),
		Settings: contract.BotSettings{
			Name:         row.Name,
			Purpose:      row.Purpose,
			ProfileId:    row.ProfileID,
			Instructions: row.Instructions,
			Soul:         row.Soul,
			Duty:         botDutyOf(row.Duty),
		},
	}
	return botFull{
		BotRecord:         rec,
		RevisionCreatedAt: row.RevisionCreatedAt,
		PausedBy:          row.PausedBy,
		ResumedAt:         row.ResumedAt,
	}, nil
}

// botDutyJSON: a duty as stored ({} for none).
func botDutyJSON(d *contract.BotDuty) []byte {
	if d == nil || d.Problems == nil {
		return []byte("{}")
	}
	return jsonBytes(d)
}

// botDutyOf: a stored duty, nil for none.
func botDutyOf(raw []byte) *contract.BotDuty {
	var d contract.BotDuty
	if json.Unmarshal(raw, &d) != nil || d.Problems == nil {
		return nil
	}
	return &d
}

func readBot(q *Request, id string) (contract.BotRecord, error) {
	b, err := readBotFull(q, id)
	return b.BotRecord, err
}

func botGet(q *Request, r *contract.BotGetRequest) (contract.BotGetReply, error) {
	bot, err := readBot(q, r.BotId)
	canEdit := botDirects(q, bot) == nil && botRunRefused(q) == nil
	out := contract.BotGetReply{Bot: bot, CanEdit: &canEdit}
	if err != nil || !bot.Paused {
		return out, err
	}
	waiting, err := pausedBotRequests(q, &bot.Id, false)
	if len(waiting) > 0 {
		out.Waiting = &waiting[0]
	}
	return out, err
}

func pausedBotRequests(q *Request, botID *string, resuming bool) ([]contract.PausedBotRequests, error) {
	rows, err := q.db().PausedBotRequests(q.ctx(), db.PausedBotRequestsParams{BotID: botID, Resuming: resuming})
	if err != nil {
		return nil, err
	}
	var out []contract.PausedBotRequests
	for i, row := range rows {
		if i == 0 || row.ID != rows[i-1].ID {
			out = append(out, contract.PausedBotRequests{BotCode: deref(row.Code), BotName: row.Name})
		}
		bot := &out[len(out)-1]
		bot.Requests = append(bot.Requests, row.Summary)
	}
	return out, nil
}

func botDirects(q *Request, bot contract.BotRecord) error {
	if q.person != nil && (q.person.Email == bot.Director || fullAccess(q.person)) {
		return nil
	}
	return fail(403, "Bot controls require the bot’s configuration grant or Fleet administration access")
}

// callingBot: the bot a calling run works for, "" for none: its own bot, the bot whose run started it (bot_id, written by
// resolveExecutionBotID), or the bot its task belongs to (spend_bot_id, writeExecutionRecord).
func callingBot(q *Request) (string, error) {
	id, run := strings.CutPrefix(q.agent, "execution:")
	if !run {
		return "", nil
	}
	if q.tx == nil { // the gate of a long operation
		var bot string
		err := q.app.store.Read(q.ctx(), q, func(q *Request) (err error) { bot, err = callingBot(q); return err })
		return bot, err
	}
	e, err := unscoped(q, func() (db.Execution, error) { return q.db().ExecutionByID(q.ctx(), id) })
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fail(403, "Execution rejected")
	}
	return firstString(deref(e.BotID), deref(e.SpendBotID)), err
}

// botRunRefused: a bot's run changes no bot's settings, instructions, SOUL, duty or pause (owner decision 2026-12-23).
func botRunRefused(q *Request) error {
	if caller, err := callingBot(q); err != nil || caller == "" {
		return err
	}
	return fail(403, "A bot's run cannot change the settings, instructions, duty or pause of any bot, its own included. Report what should change; a person or the coordinator changes it")
}

// botRunOwnOnly: a bot's run starts and stops only its own bot, and saves only that bot's memory.
func botRunOwnOnly(q *Request, botID string) error {
	if caller, err := callingBot(q); err != nil || caller == "" || caller == botID {
		return err
	}
	return fail(403, "A bot's run cannot start or stop another bot or save its memory. Report what is needed; a person or the coordinator does it")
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

// Deletion needs the owner's grant, and a bot's run has none: its director's rights are not enough.
func init() {
	for _, name := range []string{"object_delete", "system_purge", "artifact_purge", "project_archive", "definition_delete",
		"account_delete", "connections_delete", "hosts_remove"} {
		opGates[name] = func(q *Request) error {
			if caller, err := callingBot(q); err != nil || caller == "" {
				return err
			}
			return fail(403, "A bot's run cannot delete. Report what should be deleted and why; the owner decides")
		}
	}
}

func validateBotSettings(q *Request, settings contract.BotSettings) error {
	if strings.TrimSpace(settings.Name) == "" {
		return fail(400, "Enter a bot name")
	}
	_, err := readTrustedProfile(q, settings.ProfileId)
	return err
}

func validateBotSchedule(scheduleTime, scheduleZone string) error {
	if scheduleTime != "" {
		t, err := time.Parse("15:04", scheduleTime)
		if err != nil || t.Format("15:04") != scheduleTime {
			return fail(400, "Enter the local schedule time as HH:MM")
		}
		if scheduleZone == "" || scheduleZone == "Local" {
			return fail(400, "Enter a schedule time zone")
		}
		if _, err := time.LoadLocation(scheduleZone); err != nil {
			return fail(400, "Unknown schedule time zone")
		}
	} else if scheduleZone != "" {
		return fail(400, "Enter a schedule time with its time zone")
	}
	return nil
}

func botSettingsSave(q *Request, r *contract.BotSettingsSaveRequest) (contract.BotSettingsSaveReply, error) {
	var out contract.BotSettingsSaveReply
	var sent struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if json.Unmarshal(q.body, &sent) == nil {
		for _, k := range []string{"scheduleTime", "scheduleZone", "wakeOnNeedsYou"} {
			if _, ok := sent.Settings[k]; ok { // moved to triggers (docs/designs/fleet-triggers.md); never drop it silently
				return out, fail(400, k+" moved to triggers: use trigger_save with botId and presetId daily-reconciliation or needs-you")
			}
		}
	}
	if !botIDPattern.MatchString(r.BotId) || r.BaseRevision < 0 {
		return out, fail(400, "Expected a bot UUID and a nonnegative revision")
	}
	if err := botRunRefused(q); err != nil {
		return out, err
	}
	if projectSettingsOf(q, r.ProjectId) == nil {
		return out, errNotFound
	}
	var prevName string
	var prevDuty *contract.BotDuty
	bot, err := readBot(q, r.BotId)
	switch {
	case err == nil:
		if bot.ProjectId != r.ProjectId {
			return out, errNotFound
		}
		if err := botDirects(q, bot); err != nil {
			return out, err
		}
		if (bot.Revision == r.BaseRevision || bot.Revision-1 == r.BaseRevision) && string(jsonBytes(bot.Settings)) == string(jsonBytes(r.Settings)) {
			return contract.BotSettingsSaveReply{Bot: bot}, nil
		}
		if bot.Revision != r.BaseRevision {
			return out, fail(409, "Bot settings changed. Reload before saving")
		}
		prevName, prevDuty = bot.Settings.Name, bot.Settings.Duty
	case errors.Is(err, errNotFound):
		if r.BaseRevision != 0 {
			return out, err
		}
	default:
		return out, err
	}
	if err := validateBotSettings(q, r.Settings); err != nil {
		return out, err
	}
	// A duty decides who owns problems across projects: only the owner (a person with full access) changes it.
	if string(botDutyJSON(prevDuty)) != string(botDutyJSON(r.Settings.Duty)) && !fullAccess(q.person) {
		return out, fail(403, "Only the owner changes a bot's duty")
	}
	var changed int64
	if r.BaseRevision == 0 {
		changed, err = q.db().BotCreate(q.ctx(), db.BotCreateParams{ID: r.BotId, ProjectID: r.ProjectId, Director: q.person.Email})
	} else {
		changed, err = q.db().BotSettingsAdvance(q.ctx(), db.BotSettingsAdvanceParams{ID: r.BotId, Revision: int32(r.BaseRevision)})
	}
	if err != nil {
		return out, err
	}
	if changed != 1 {
		if r.BaseRevision == 0 {
			return out, errNotFound
		}
		return out, fail(409, "Bot settings changed. Reload before saving")
	}
	settings := r.Settings
	revision := r.BaseRevision + 1
	err = q.db().BotSettingsRevisionInsert(q.ctx(), db.BotSettingsRevisionInsertParams{
		BotID: r.BotId, Revision: int32(revision), Name: settings.Name, Purpose: settings.Purpose,
		ProfileID: settings.ProfileId, Instructions: settings.Instructions, Soul: settings.Soul, Duty: botDutyJSON(settings.Duty),
	})
	if err != nil {
		return out, err
	}
	if err := audit(q, "bot:"+r.BotId, "settingsRevision", r.BaseRevision, revision, auditExtra{ProjectID: &r.ProjectId}); err != nil {
		return out, err
	}
	saved, err := readBotFull(q, r.BotId)
	if err != nil {
		return out, err
	}
	if _, err := botConversation(q, &saved, ""); err != nil {
		return out, err
	}
	if err := problemsAdopt(q, saved.Id, settings.Duty); err != nil {
		return out, err
	}
	if r.BaseRevision > 0 && settings.Name != prevName {
		if err := q.db().BotRenameConversations(q.ctx(), db.BotRenameConversationsParams{BotID: saved.Id, Title: settings.Name}); err != nil {
			return out, err
		}
	}
	if q.app != nil {
		afterCommit(q, func() { q.app.wakeBots() })
	}
	bot, err = readBot(q, r.BotId)
	return contract.BotSettingsSaveReply{Bot: bot}, err
}

func botMemorySave(q *Request, r *contract.BotMemorySaveRequest) (contract.BotMemorySaveReply, error) {
	var out contract.BotMemorySaveReply
	if r.BaseRevision < 0 {
		return out, fail(400, "Expected a nonnegative revision")
	}
	bot, err := readBot(q, r.BotId)
	if err != nil {
		return out, err
	}
	if err := botDirects(q, bot); err != nil {
		return out, err
	}
	if err := botRunOwnOnly(q, bot.Id); err != nil {
		return out, err
	}
	if (bot.MemoryRevision == r.BaseRevision || bot.MemoryRevision-1 == r.BaseRevision) && bot.Memory == r.Memory {
		return contract.BotMemorySaveReply{Bot: bot}, nil
	}
	if bot.MemoryRevision != r.BaseRevision {
		return out, fail(409, "Bot memory changed. Reload before saving")
	}
	changed, err := q.db().BotMemoryAdvance(q.ctx(), db.BotMemoryAdvanceParams{ID: r.BotId, MemoryRevision: int32(r.BaseRevision)})
	if err != nil {
		return out, err
	}
	if changed != 1 {
		return out, fail(409, "Bot memory changed. Reload before saving")
	}
	revision := r.BaseRevision + 1
	if err := q.db().BotMemoryRevisionInsert(q.ctx(), db.BotMemoryRevisionInsertParams{BotID: r.BotId, Revision: int32(revision), Memory: r.Memory}); err != nil {
		return out, err
	}
	if err := audit(q, "bot:"+r.BotId, "memoryRevision", r.BaseRevision, revision, auditExtra{ProjectID: &bot.ProjectId}); err != nil {
		return out, err
	}
	bot, err = readBot(q, r.BotId)
	return contract.BotMemorySaveReply{Bot: bot}, err
}

// nonEpoch: a time a query gives as the epoch when there is none (BotList's LATERAL runs) as nil.
func nonEpoch(t time.Time) *time.Time {
	if t.Unix() == 0 {
		return nil
	}
	return &t
}
