// Persistent bot settings, scoped memory, and runtime operations.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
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
	op("bot_stop_all", botStopAllOp)
	op("bot_runs", botRunsOp)
	op("bot_tasks", botTasksOp)
	op("bot_task_link", botTaskLinkOp)
}

type botFull struct {
	contract.BotRecord
	RevisionCreatedAt time.Time
	PausedBy          *string
	ResumedAt         *time.Time
	directive         botDirective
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

// botRows: each bot's active and latest run come in index order (planner.go).
func botRows(q *Request, p db.BotListParams) ([]db.BotListRow, error) {
	return walkingIndex(q, func() ([]db.BotListRow, error) { return q.db().BotList(q.ctx(), p) })
}

func botList(q *Request, r *contract.BotListRequest) (contract.BotListReply, error) {
	out := contract.BotListReply{Bots: []contract.BotListItem{}}
	if r.ProjectId != nil && projectSettingsOf(q, *r.ProjectId) == nil {
		return out, errNotFound
	}
	rows, err := botRows(q, db.BotListParams{ProjectID: r.ProjectId, ProjectIds: r.ProjectIds, ExcludeProjectIds: r.ExcludeProjectIds})
	for _, row := range rows {
		var active []contract.BotActiveRun
		if err := json.Unmarshal(row.ActiveRuns, &active); err != nil {
			return out, err
		}
		out.Bots = append(out.Bots, contract.BotListItem{
			Id:             row.ID,
			Code:           row.Code,
			ProjectId:      row.ProjectID,
			Name:           row.Name,
			Purpose:        row.Purpose,
			Revision:       int64(row.Revision),
			Paused:         row.Paused,
			ConversationId: nonEmptyPtr(row.ConversationID),
			ActiveRunId:    optStr(row.ActiveRunID),
			ActiveRuns:     active,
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

// botPauser: the signature of who paused the bot, nil when it runs. An outside session pauses with the login of its person,
// which rights read; its own record of the act names the session.
func botPauser(q *Request, row db.BotGetRow) (*string, error) {
	by := deref(row.PausedBy)
	if !row.Paused || by == "" || row.PausedAt == nil { // paused_by keeps the last pauser after a resume
		return nil, nil
	}
	if by == "fleet:burst" {
		return ptr("Fleet after repeated failures"), nil
	}
	if strings.Contains(by, "@") {
		act, err := q.db().BotPauseActor(q.ctx(), "bot:"+row.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		by = firstString(act, by)
	}
	s, err := signedAs(q, by, float64(row.PausedAt.UnixMilli()))
	if err != nil {
		return nil, err
	}
	return &s.Text, nil
}

// readBotFull reads a bot once per request where the request keeps bots (q.bots): a list read asks for the same few
// bots once per row.
func readBotFull(q *Request, id string) (botFull, error) {
	if b, ok := q.bots[id]; ok {
		return b, nil
	}
	b, err := readBotRow(q, id)
	if err == nil && q.bots != nil {
		q.bots[id] = b
	}
	return b, err
}

func readBotRow(q *Request, id string) (botFull, error) {
	row, err := q.db().BotGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return botFull{}, errNotFound
	}
	if err != nil {
		return botFull{}, err
	}
	pausedBy, err := botPauser(q, row)
	if err != nil {
		return botFull{}, err
	}
	var active []contract.BotActiveRun
	if err := json.Unmarshal(row.ActiveRuns, &active); err != nil {
		return botFull{}, err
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
		ActiveRunId:    optStr(row.ActiveRunID),
		ActiveRuns:     active,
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
			HomeHost:     nonEmptyPtr(row.HomeHost),
			SpareHost:    nonEmptyPtr(row.SpareHost),
		},
	}
	directive, err := readBotDirective(q, row.ID)
	if err != nil {
		return botFull{}, err
	}
	return botFull{
		directive:         directive,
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
	canEdit := botDirects(q, bot) == nil && agentMayEditBot(q, bot.Id) == nil
	if canEdit && byAgent(q) {
		_, scopeErr := revisionWriteRun(q, bot.ProjectId)
		canEdit = scopeErr == nil
	}
	out := contract.BotGetReply{Bot: bot, CanEdit: &canEdit}
	if err != nil {
		return out, err
	}
	if r.SettingsRevision != nil || r.MemoryRevision != nil {
		if err := botDirects(q, bot); err != nil {
			return out, err
		}
		if byAgent(q) {
			if _, err := revisionWriteRun(q, bot.ProjectId); err != nil {
				return out, err
			}
		}
	}
	if r.SettingsRevision != nil {
		if *r.SettingsRevision < 1 || *r.SettingsRevision > bot.Revision {
			return out, errNotFound
		}
		row, err := q.db().BotSettingsRevisionGet(q.ctx(), db.BotSettingsRevisionGetParams{BotID: bot.Id, Revision: int32(*r.SettingsRevision)})
		if err != nil {
			return out, err
		}
		out.SettingsRevision = &contract.BotSettingsRevision{Revision: int64(row.Revision), Provenance: revisionProvenanceOf(q, row.Provenance),
			Settings: contract.BotSettings{Name: row.Name, Purpose: row.Purpose, ProfileId: row.ProfileID, Instructions: row.Instructions,
				Soul: row.Soul, Duty: botDutyOf(row.Duty), HomeHost: nonEmptyPtr(row.HomeHost), SpareHost: nonEmptyPtr(row.SpareHost)}}
	}
	if r.MemoryRevision != nil {
		if *r.MemoryRevision < 1 || *r.MemoryRevision > bot.MemoryRevision {
			return out, errNotFound
		}
		row, err := q.db().BotMemoryRevisionGet(q.ctx(), db.BotMemoryRevisionGetParams{BotID: bot.Id, Revision: int32(*r.MemoryRevision)})
		if err != nil {
			return out, err
		}
		out.MemoryRevision = &contract.BotMemoryRevision{Revision: int64(row.Revision), Memory: row.Memory, Provenance: revisionProvenanceOf(q, row.Provenance)}
	}
	if r.StandingInstructions != nil && *r.StandingInstructions {
		out.StandingInstructions, err = botStandingInstructions(q, bot.Settings.ProfileId)
		if err != nil {
			return out, err
		}
	}
	out.Model, err = botModel(q, bot)
	if err != nil || !bot.Paused {
		return out, err
	}
	waiting, err := pausedBotRequests(q, &bot.Id, false)
	if len(waiting) > 0 {
		out.Waiting = &waiting[0]
	}
	return out, err
}

// A bot reader gets only the standing instructions of its assigned profile.
func botStandingInstructions(q *Request, profileID string) (*contract.BotStandingInstructions, error) {
	if !idPattern.MatchString(profileID) {
		return nil, nil
	}
	head, err := headOf(q, "agent", profileID, false)
	if err != nil || head == nil {
		return nil, err
	}
	profile, err := contract.ParseProfile(head.Content)
	if err != nil || profile.Id != profileID {
		return nil, nil
	}
	author := head.savedBy()
	return &contract.BotStandingInstructions{Text: profile.Instructions, Revision: head.Revision, Author: author}, signText(q, author)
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
	if q.person != nil && !isViewer(q.person) &&
		(bot.ProjectId == "" || mayAccessProjectID(q.person, bot.ProjectId)) &&
		(q.person.Email == bot.Director || fullAccess(q.person)) {
		return nil
	}
	return fail(403, "Bot controls require the bot’s configuration grant or Fleet administration access")
}

// revisionWriteRun scopes configuration writes to the actual execution, even for an owner-directed agent.
func revisionWriteRun(q *Request, project string) (db.Execution, error) {
	var none db.Execution
	id, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || id == "" {
		return none, fail(403, "An agent revision requires a Fleet execution")
	}
	run, err := q.db().ExecutionByID(q.ctx(), id)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	if err != nil || run.Kind != db.ExecutionKindAgentRun || deref(run.ProjectID) != project ||
		(project != "" && !mayAccessProjectID(q.person, project)) {
		return none, fail(403, "An agent revision requires the calling execution's project")
	}
	return run, nil
}

func revisionProvenance(q *Request) ([]byte, error) {
	p := contract.RevisionProvenance{Actor: "fleet"}
	if id, ok := strings.CutPrefix(q.agent, "execution:"); ok {
		bot, err := callingBot(q)
		if err != nil {
			return nil, err
		}
		p.Actor, p.ExecutionId = "agent", &id
		if bot.Bot != "" {
			p.Actor = "bot:" + bot.Bot
		}
	} else if byAgent(q) {
		p.Actor = "agent"
	} else if personRequests(q) {
		p.Actor = "human"
	}
	p.AuthorName = ptr(actingNow(q, "fleet"))
	err := signText(q, p.AuthorName)
	return jsonBytes(p), err
}

// revisionProvenanceOf: a revision from before the name was stored for every author is named by its run or its actor.
func revisionProvenanceOf(q *Request, raw []byte) *contract.RevisionProvenance {
	var p *contract.RevisionProvenance
	if json.Unmarshal(raw, &p) != nil || p == nil || p.Actor == "" {
		return nil
	}
	if p.AuthorName == nil {
		by := p.Actor
		if p.ExecutionId != nil {
			by = "execution:" + *p.ExecutionId
		}
		if signText(q, &by) == nil {
			p.AuthorName = &by
		}
	}
	return p
}

const botSettingsApproval = "bot-settings-change"

func approveBotSettings(q *Request, run db.Execution, bot contract.BotRecord, proposed contract.BotSettings) (contract.ApprovalAskReply, error) {
	previous := bot.Settings
	digest := fmt.Sprintf("%x", sha256.Sum256(jsonBytes(proposed)))
	where := fmt.Sprintf("Bot %q (%s) in %s, settings revision %d", previous.Name, bot.Id, bot.ProjectId, bot.Revision)
	scope := approvalScope{
		RequestID: fmt.Sprintf("%s:%s:%d:%s", botSettingsApproval, bot.Id, bot.Revision, digest),
		Action:    botSettingsApproval, Risk: "radical", Where: where,
		What: fmt.Sprintf("Change bot settings from profile %q, duty %s, home %q and spare %q to profile %q, duty %s, home %q and spare %q. Proposed name %q and purpose %q",
			previous.ProfileId, botDutyJSON(previous.Duty), deref(previous.HomeHost), deref(previous.SpareHost),
			proposed.ProfileId, botDutyJSON(proposed.Duty), deref(proposed.HomeHost), deref(proposed.SpareHost), proposed.Name, proposed.Purpose),
		Rollback: fmt.Sprintf("Read settings revision %d with bot_get and save it at the current base revision", bot.Revision),
	}
	return requestApproval(q, agentExecution{ID: run.ID, SessionID: deref(run.SessionID), TaskID: deref(run.TaskID)}, bot.ProjectId, scope)
}

func validateBotSettings(q *Request, settings contract.BotSettings) error {
	if strings.TrimSpace(settings.Name) == "" {
		return fail(400, "Enter a bot name")
	}
	if _, err := readTrustedProfile(q, settings.ProfileId); err != nil {
		return err
	}
	hosts, err := executionHostIDs(q)
	if err != nil {
		return err
	}
	for _, id := range []string{deref(settings.HomeHost), deref(settings.SpareHost)} {
		if id != "" && !slices.Contains(hosts, id) {
			return fail(400, "No execution host "+id)
		}
	}
	return nil
}

// botOwnRun: a turn of a bot's conversation, not a task or pipeline run it made.
func botOwnRun(e *dispatchExecution) bool {
	return e.BotContext != nil && e.TaskID == nil && e.PipelineRunID == nil
}

// botHosts: the only two hosts a bot's own run may use, as its turn pinned them; "" "" for any other run.
func botHosts(e *dispatchExecution) (home, spare string) {
	if !botOwnRun(e) {
		return "", ""
	}
	return e.BotContext.HomeHost, e.BotContext.SpareHost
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
	if err := agentMayEditBot(q, r.BotId); err != nil {
		return out, err
	}
	if projectSettingsOf(q, r.ProjectId) == nil {
		return out, errNotFound
	}
	var run db.Execution
	if byAgent(q) {
		var err error
		run, err = revisionWriteRun(q, r.ProjectId)
		if err != nil {
			return out, err
		}
	}
	var prevName string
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
		prevName = bot.Settings.Name
	case errors.Is(err, errNotFound):
		if r.BaseRevision != 0 {
			return out, err
		}
		if !personRequests(q) || byAgent(q) {
			return out, fail(403, "A person with project access must create the bot")
		}
	default:
		return out, err
	}
	if err := validateBotSettings(q, r.Settings); err != nil {
		return out, err
	}
	dutyChanged := string(botDutyJSON(bot.Settings.Duty)) != string(botDutyJSON(r.Settings.Duty))
	authorityChanged := r.Settings.ProfileId != bot.Settings.ProfileId ||
		deref(r.Settings.HomeHost) != deref(bot.Settings.HomeHost) || deref(r.Settings.SpareHost) != deref(bot.Settings.SpareHost)
	human := personRequests(q) && !byAgent(q)
	if !human && (r.Settings.Instructions != bot.Settings.Instructions || r.Settings.Soul != bot.Settings.Soul) {
		return out, fail(403, "Operator directives and SOUL require a person with the configuration grant")
	}
	if byAgent(q) && (dutyChanged || authorityChanged) {
		if deref(run.SessionID) == "" {
			return out, fail(403, "Bot settings approval requires a calling conversation")
		}
		approval, err := approveBotSettings(q, run, bot, r.Settings)
		if err != nil {
			return out, err
		}
		if approval.State != contract.ApprovalStateApproved {
			return contract.BotSettingsSaveReply{Bot: bot, ApprovalQuestionId: approval.QuestionId, ApprovalState: &approval.State}, nil
		}
	} else if dutyChanged && (!human || !q.person.Owner) {
		return out, fail(403, "Only the Fleet owner in person changes a bot's duty")
	} else if authorityChanged && !human {
		return out, fail(403, "Changing a bot's profile or execution hosts requires a person or a scoped approval")
	}
	provenance, err := revisionProvenance(q)
	if err != nil {
		return out, err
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
		HomeHost: deref(settings.HomeHost), SpareHost: deref(settings.SpareHost), Provenance: provenance,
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
	if byAgent(q) {
		if _, err := revisionWriteRun(q, bot.ProjectId); err != nil {
			return out, err
		}
		caller, err := callingBot(q)
		if err != nil {
			return out, err
		}
		if caller.Bot != bot.Id {
			return out, fail(403, "An agent can save working memory only for the bot it works for")
		}
	}
	if (bot.MemoryRevision == r.BaseRevision || bot.MemoryRevision-1 == r.BaseRevision) && bot.Memory == r.Memory {
		return contract.BotMemorySaveReply{Bot: bot}, nil
	}
	if bot.MemoryRevision != r.BaseRevision {
		return out, fail(409, "Bot memory changed. Reload before saving")
	}
	provenance, err := revisionProvenance(q)
	if err != nil {
		return out, err
	}
	changed, err := q.db().BotMemoryAdvance(q.ctx(), db.BotMemoryAdvanceParams{ID: r.BotId, MemoryRevision: int32(r.BaseRevision)})
	if err != nil {
		return out, err
	}
	if changed != 1 {
		return out, fail(409, "Bot memory changed. Reload before saving")
	}
	revision := r.BaseRevision + 1
	if err := q.db().BotMemoryRevisionInsert(q.ctx(), db.BotMemoryRevisionInsertParams{BotID: r.BotId, Revision: int32(revision), Memory: r.Memory, Provenance: provenance}); err != nil {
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
