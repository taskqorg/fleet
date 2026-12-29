// Persistent bot runtime: shared wake admission, Home conversation lifecycle, daily schedule & Needs you triggers,
// pause/stop lifecycle controls, and Runs observability.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

func (a *App) wakeBots() {
	if a == nil {
		return
	}
	a.ensureRuntime()
	select {
	case a.botWakeCh <- struct{}{}:
	default:
	}
}

// botExecutionContext is pinned onto each execution in a bot's conversations so dispatch uses the exact settings
// revision, memory revision, hosts and execution project of that turn. The execution is the bot run: Cause is the wake that
// started it (manual, schedule, needs_you; empty: a message).
type botExecutionContext struct {
	BotID          string `json:"botId"`
	BotRevision    int64  `json:"botRevision"`
	MemoryRevision int64  `json:"memoryRevision"`
	ProjectID      string `json:"projectId"`
	Name           string `json:"name"`
	Purpose        string `json:"purpose,omitempty"`
	Instructions   string `json:"instructions,omitempty"`
	Soul           string `json:"soul,omitempty"`
	Memory         string `json:"memory,omitempty"`
	Cause          string `json:"cause,omitempty"`
	HomeHost       string `json:"homeHost,omitempty"`
	SpareHost      string `json:"spareHost,omitempty"`
	ProblemsDuty   bool   `json:"problemsDuty,omitempty"`
	LegacyQuiet    *bool  `json:"quiet,omitempty"` // retained verdicts from before automationQuiet
	// Directive is the temporary operator directive revision of this turn; its expiry is judged when the turn starts.
	Directive *botDirective `json:"directive,omitempty"`
}

func botContextOf(b *botFull, cause string) *botExecutionContext {
	instructions := b.Settings.Instructions
	problemsDuty := b.Settings.Duty != nil && b.Settings.Duty.Problems != nil
	if problemsDuty {
		instructions += "\n\n" + problemRecoveryDuty
	}
	spare := deref(b.Settings.SpareHost) // the home not named is the Fleet server
	var directive *botDirective
	if b.directive.Revision > 0 {
		directive = &b.directive
	}
	return &botExecutionContext{
		Directive:      directive,
		HomeHost:       firstString(deref(b.Settings.HomeHost), pds18Host(), spare),
		SpareHost:      spare,
		BotID:          b.Id,
		BotRevision:    b.Revision,
		MemoryRevision: b.MemoryRevision,
		ProjectID:      b.ProjectId,
		Name:           b.Settings.Name,
		Purpose:        b.Settings.Purpose,
		Instructions:   instructions,
		Soul:           b.Settings.Soul,
		Memory:         b.Memory,
		Cause:          cause,
		ProblemsDuty:   problemsDuty,
	}
}

const problemRecoveryDuty = `For task recovery Problems you own, read problem_get for recovery eligibility and blockers, then inspect the current task, execution and scoped publishing status. Act on an eligible action with problem_recover; Fleet checks again when applying it. The options are to retry within the current budget, offer the eligible result under the project and task acceptance rules, complete an installed delivery with a named gap using complete_with_gap, fail idle work with an evidence-based reason, or supersede an idle duplicate fixed by a completed sibling task’s verified installed PR. When complete_with_gap is eligible, use it after confirming the remaining gap from retained evidence. When the check could not see an event that has not happened yet (missing_fixture, expired_observation_window), name it in notOccurred: with rule the task closes and a follow-up starts when a Problem of that rule opens; with nextLookAt it stays open and this Problem comes back to you then. If no check was admitted, include the observed admission or evidence blocker in the reason. This duty authorizes those technical decisions on tasks you do not manage. Preserve the current director, grants, Holds, dependencies and active work. Read back uncertain external effects and leave them untouched while unknown. Use problem_escalate only when the owner must give money, access, a deletion or a design choice, or when a result would be lost; name that need and say in plain words what he has to decide.`

// formatBotInstructions: the bot's part of a turn's developer instructions. A fresh native thread gets the memory body
// once. A resumed thread holds that body and the bot's own saves, so its text names no memory revision and no memory
// save changes it: the executor appends changed instructions to a resumed thread whole, and every copy stays in the
// thread's history. applyBotContext names the revision in the turn's request instead.
func formatBotInstructions(base string, bc *botExecutionContext, resumed bool) string {
	if bc == nil {
		return base
	}
	parts := []string{}
	if s := strings.TrimSpace(base); s != "" {
		parts = append(parts, s)
	}
	header := fmt.Sprintf("Bot %s (id %s, settings rev %d, memory rev %d, project %s)", bc.Name, bc.BotID, bc.BotRevision, bc.MemoryRevision, bc.ProjectID)
	if resumed {
		header = fmt.Sprintf("Bot %s (id %s, settings rev %d, project %s)", bc.Name, bc.BotID, bc.BotRevision, bc.ProjectID)
	}
	if strings.TrimSpace(bc.Purpose) != "" {
		header += ": " + strings.TrimSpace(bc.Purpose)
	}
	parts = append(parts, header)
	parts = append(parts, "Current operator directives:\n"+firstString(strings.TrimSpace(bc.Instructions), "None."))
	if text := bc.Directive.instruction(nowMs()); text != "" {
		parts = append(parts, text)
	}
	if strings.TrimSpace(bc.Soul) != "" {
		parts = append(parts, "Bot SOUL:\n"+strings.TrimSpace(bc.Soul))
	}
	read := fmt.Sprintf("bot_get {\"botId\":\"%s\"} returns the current text (bot.memory) and its revision (bot.memoryRevision); bot_memory_save saves it.", bc.BotID)
	switch {
	case resumed:
		parts = append(parts, fmt.Sprintf("Bot project memory (%s) is not repeated on each turn of this thread. Each request ends with the current memory revision. "+
			"Read the memory before relying on it when its text is not in this thread (it is given when a thread starts, and a compacted thread can drop it) "+
			"or when the revision is newer than the last one you read or saved in this thread. %s", bc.ProjectID, read))
	case strings.TrimSpace(bc.Memory) != "":
		parts = append(parts, fmt.Sprintf("Bot project memory (%s), revision %d. %s\n%s", bc.ProjectID, bc.MemoryRevision, read, strings.TrimSpace(bc.Memory)))
	}
	return strings.Join(parts, "\n\n")
}

// applyBotContext adds the bot's settings and memory to a turn's start payload. A fresh native thread gets the memory
// body in its instructions. A resumed Codex thread keeps its developer context, so it gets the stable text and the
// memory revision after its request; that needs bot_get in the run. Other harnesses take the instructions anew on
// every turn and keep the body there.
func applyBotContext(p *contract.StartPayload, bc *botExecutionContext) {
	resumed := deref(p.NativeSessionId) != "" && deref(p.Harness) == "codex" && slices.ContainsFunc(p.FleetOperations, func(raw json.RawMessage) bool {
		return jsonPathString(raw, "name") == "bot_get"
	})
	p.Instructions = ptr(formatBotInstructions(deref(p.Instructions), bc, resumed))
	if text := deref(p.Text); resumed && strings.TrimSpace(text) != "" {
		p.Text = ptr(fmt.Sprintf("%s\n\n[Fleet: bot memory is at revision %d.]", text, bc.MemoryRevision))
	}
}

func resolvePersonLive(q *Request, email string) (*Person, error) {
	if q.tx != nil {
		// The caller's row scope can hide the recipient's roster and grants.
		// Restore it before checking project access or admitting any wake.
		p, err := unscoped(q, func() (*Person, error) {
			if txWrites(q.tx) {
				return resolveAccessShareTx(q.ctx(), q.tx, email)
			}
			return resolveAccessTx(q.ctx(), q.tx, email)
		})
		var he *HTTPError
		if asHTTP(err, &he) && he.Code == 403 {
			return nil, nil
		}
		return p, err
	}
	if q.app != nil && q.app.store != nil {
		p, err := q.app.resolveAccess(q.ctx(), email)
		var he *HTTPError
		if asHTTP(err, &he) && he.Code == 403 {
			return nil, nil
		}
		return p, err
	}
	return q.peopleSnapshot().person(email), nil
}

func verifyPersonProjectAccess(q *Request, email, projectID, missingMsg, revokedMsg string) error {
	return verifyProjectActor(q, email, projectID, missingMsg, revokedMsg, false)
}

func verifyProjectActor(q *Request, email, projectID, missingMsg, revokedMsg string, write bool) error {
	liveDir, err := resolvePersonLive(q, email)
	if err != nil {
		return err
	}
	if liveDir == nil {
		return fail(403, missingMsg)
	}
	if (write && !mayWriteProject(liveDir)) || (projectID != "" && !mayAccessProjectID(liveDir, projectID)) {
		return fail(403, revokedMsg)
	}
	return nil
}

func botAuthorityCheck(q *Request, b *botFull) error {
	return checkBotAuthority(q, b.Director, b.ProjectId, b.Settings.ProfileId)
}

func checkBotAuthority(q *Request, director, project, profile string) error {
	if err := verifyProjectActor(q, director, project,
		"Bot director is no longer a person of this Fleet",
		"Bot director no longer has access to project "+project, true,
	); err != nil {
		return err
	}
	_, err := readTrustedProfile(q, profile)
	return err
}

// storedBotAuthority checks the bot's director and profile and returns its project. Every agent tool call asks this, so it
// reads these three fields, not the bot's runs and memory (BotGet).
func storedBotAuthority(q *Request, botID string) (string, error) {
	b, err := unscoped(q, func() (db.BotAuthorityInputsRow, error) {
		return q.db().BotAuthorityInputs(q.ctx(), botID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fail(403, "Bot no longer exists")
	}
	if err != nil {
		return "", err
	}
	return b.ProjectID, checkBotAuthority(q, b.Director, b.ProjectID, b.ProfileID)
}

func verifyQueuedBotAuthority(q *Request, botID, projectID, directedBy string) error {
	if botID != "" {
		botProject, err := storedBotAuthority(q, botID)
		if err != nil {
			return err
		}
		if projectID != "" && botProject != projectID {
			return fail(403, "Bot execution project mismatch")
		}
	}
	if directedBy != "" {
		if err := verifyProjectActor(q, directedBy, projectID,
			"Bot director no longer has project access",
			"Bot director no longer has write access to the project", true,
		); err != nil {
			return err
		}
	}
	return nil
}

// botConversation: the bot's conversation for a subject (fleet-conversations.md#rules), created when it has none and
// opened again when archived. The empty subject resolves the legacy destination for bot-addressed messages and Run now.
// botSubjectLock: the lock of the one conversation per (bot, subject); a caller waking several subjects in one
// transaction takes them all before the first session lock (triggerSend).
func botSubjectLock(botID, subject string) string { return "bot-subject:" + botID + ":" + subject }

func botConversation(q *Request, b *botFull, subject string) (agentSession, error) {
	if err := acquireTxLock(q, botSubjectLock(b.Id, subject)); err != nil { // one conversation per (bot, subject)
		return agentSession{}, err
	}
	id, err := q.db().BotConversationBySubject(q.ctx(), db.BotConversationBySubjectParams{BotID: &b.Id, Subject: strPtr(subject)})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return agentSession{}, err
	}
	if err == nil {
		s, err := sessionMaybe(q, id)
		if err != nil || s == nil {
			return agentSession{}, err
		}
		if s.ArchivedAt != nil {
			s.ArchivedAt = nil
			if err := sessionPut(q, s); err != nil {
				return agentSession{}, err
			}
		}
		return *s, nil
	}
	profile, err := readTrustedProfile(q, b.Settings.ProfileId)
	if err != nil {
		return agentSession{}, err
	}
	branch := true
	s := agentSession{ID: newID(), CreatedAt: nowMs(), AgentConfig: jsonBytes(profile), Access: "write", Branch: &branch,
		ProjectID: b.ProjectId, DirectedBy: b.Director, BotID: b.Id}
	if err := sessionPut(q, &s); err != nil {
		return agentSession{}, err
	}
	// A wake over several subjects holds earlier subjects' session locks already (triggerSend); this session is new.
	if err := acquireNewObjectLock(q, "session:"+s.ID); err != nil {
		return agentSession{}, err
	}
	title, titleBy := b.Settings.Name, "bot"
	if subject != "" {
		if err := q.db().SessionSetSubject(q.ctx(), db.SessionSetSubjectParams{ID: s.ID, Subject: &subject}); err != nil {
			return agentSession{}, err
		}
		if title, err = subjectTitle(q, subject); err != nil {
			return agentSession{}, err
		}
		titleBy = "subject"
	}
	if _, err := q.db().TitleRename(q.ctx(), db.TitleRenameParams{ID: s.ID, Title: title, TitleBy: titleBy}); err != nil {
		return agentSession{}, err
	}
	return s, nil
}

// subjectTitle: a new conversation's title from its subject: the task's title, the question's text, Host <id>, the
// trigger's name; never the raw key.
func subjectTitle(q *Request, subject string) (string, error) {
	kind, id, _ := strings.Cut(subject, ":")
	var p db.SessionViewThreadItemsParams
	switch kind {
	case "task":
		p.TaskIds = []string{id}
	case "question":
		p.QuestionIds = []string{id}
	case "trigger":
		if t, err := q.db().TriggerGet(q.ctx(), id); err == nil && t.Name != "" {
			return t.Name, nil
		}
		return "Trigger", nil
	default:
		return threadTitle(subject, ""), nil
	}
	rows, err := q.db().SessionViewThreadItems(q.ctx(), p)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if r.Title != "" {
			line, _, _ := strings.Cut(strings.TrimSpace(r.Title), "\n")
			return clip(line, 120), nil
		}
	}
	return threadTitle(subject, ""), nil
}

var errBotPendingTransition = fail(409, "The bot conversation has a pending profile or project change outside its assigned route.")

// syncBotSessionCompatibility continues the native session when project, workspace, host, profile and account are
// compatible, and otherwise creates a retained handoff scoped to the bot's execution project.
func syncBotSessionCompatibility(q *Request, s *agentSession, b *botFull) error {
	if s.PendingTransition != nil {
		if !botTransitionMatches(s, b) {
			return errBotPendingTransition
		}
		return nil
	}
	curProf, hasProf := s.profile()
	if !hasProf || curProf.ID != b.Settings.ProfileId || s.ProjectID != b.ProjectId {
		priorPerson := q.person
		q.person = q.peopleSnapshot().person(b.Director)
		if q.person == nil {
			q.person = priorPerson
			return fail(403, "Bot director is no longer a person of this Fleet")
		}
		_, err := agentTransition(q, agentTransitionArgs{
			SessionID: s.ID,
			ProfileID: b.Settings.ProfileId,
			ProjectID: jsonBytes(b.ProjectId),
		})
		q.person = priorPerson
		if err != nil {
			return err
		}
		fresh, err := sessionLocked(q, s.ID)
		if err != nil {
			return err
		}
		*s = fresh
		return nil
	}
	return refreshProfile(q, s)
}

type botPermissionWait struct{ *HTTPError }

// prepareBotSessionForTurn rechecks bot authority and snapshots the context when the turn can start.
// An existing transition is applied by agentEnqueue.
func prepareBotSessionForTurn(q *Request, s *agentSession, starting bool) (*botExecutionContext, error) {
	row, err := unscoped(q, func() (db.BotTurnInputsRow, error) {
		return q.db().BotTurnInputs(q.ctx(), s.BotID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	b := botFull{BotRecord: contract.BotRecord{
		Id:             row.ID,
		ProjectId:      row.ProjectID,
		Director:       row.Director,
		Revision:       int64(row.Revision),
		MemoryRevision: int64(row.MemoryRevision),
		Memory:         row.Memory,
		Settings: contract.BotSettings{
			ProfileId:    row.ProfileID,
			Name:         row.Name,
			Purpose:      row.Purpose,
			Instructions: row.Instructions,
			Soul:         row.Soul,
			Duty:         botDutyOf(row.Duty),
			HomeHost:     nonEmptyPtr(row.HomeHost),
			SpareHost:    nonEmptyPtr(row.SpareHost),
		},
	}}
	if err := botAuthorityCheck(q, &b); err != nil {
		var denied *HTTPError
		if asHTTP(err, &denied) && denied.Code == 403 {
			return nil, &botPermissionWait{denied}
		}
		return nil, err
	}
	if !starting {
		return nil, nil
	}
	if err := syncBotSessionCompatibility(q, s, &b); err != nil {
		return nil, err
	}
	if b.directive, err = unscoped(q, func() (botDirective, error) { return readBotDirective(q, b.Id) }); err != nil {
		return nil, err
	}
	return botContextOf(&b, ""), nil
}

func checkTechnicalBlockerBot(q *Request, b *botFull, project string) error {
	profileID := firstString(presetSettingsOf(projectSettingsOf(q, project)).Roles["pm"], "pm")
	if b.ProjectId != project || b.Settings.ProfileId != profileID {
		return fail(409, blockerPMUnavailable)
	}
	profile, err := readTrustedProfile(q, profileID)
	if err != nil {
		var denied *HTTPError
		if asHTTP(err, &denied) && denied.Code == 400 {
			return fail(409, blockerPMUnavailable)
		}
		return err
	}
	if !agentView[dispatchAgentProfile](profile).FleetOperations {
		return fail(409, blockerPMUnavailable)
	}
	return nil
}

func botTransitionMatches(s *agentSession, b *botFull) bool {
	pending := s.PendingTransition
	if pending == nil {
		return true
	}
	current, _ := s.profile()
	projectTarget, _ := jsonText(pending.ProjectID)
	return firstString(pending.ProfileID, current.ID) == b.Settings.ProfileId &&
		(len(pending.ProjectID) == 0 || projectTarget == b.ProjectId)
}

func effectiveBotWorkingDir(explicitDir string, projectRaw json.RawMessage, host string) string {
	if explicitDir != "" {
		return explicitDir
	}
	if len(projectRaw) == 0 || host == "" {
		return ""
	}
	var rs runSettings
	if json.Unmarshal(projectRaw, &rs) != nil {
		return ""
	}
	for _, env := range rs.Environments {
		if env.HostID == host && env.CheckoutPath != "" {
			return env.CheckoutPath
		}
	}
	return ""
}

// checkBotDispatchCompatibility verifies authority and native session project/workspace/host/profile/account compatibility at dispatch time.
func checkBotDispatchCompatibility(q *Request, e *dispatchExecution, liveSession *dispatchSession, host, effectiveAccount string, d dispatchSpec) error {
	isBot := e.BotContext != nil || deref(liveSession.BotID) != ""
	if !isBot {
		return nil
	}
	pid := deref(d.ProjectID)
	botID := deref(liveSession.BotID)
	if botID == "" && e.BotContext != nil {
		botID = e.BotContext.BotID
	}
	if err := verifyQueuedBotAuthority(q, botID, pid, deref(e.DirectedBy)); err != nil {
		return err
	}
	if e.FreshContext {
		return nil // no native session to carry over
	}
	native := deref(liveSession.NativeSessionID)
	if native == "" && (deref(d.Last) == "" || deref(d.Last) == host) {
		return nil
	}
	var snap projectSnapshot
	if jsonGiven(e.ProjectSnapshot) {
		_ = lenientDecode(e.ProjectSnapshot, &snap)
	}
	var homeHarness string
	if d.Homes != nil && d.Last != nil {
		homeHarness = d.Harness
	}
	last, err := q.db().BotLastSessionDispatch(q.ctx(), db.BotLastSessionDispatchParams{
		SessionID: &liveSession.ID, ID: e.ID, HomeHarness: homeHarness,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	projectChanged, hostChanged, workspaceChanged, profileChanged, accountChanged := false, false, false, false, false
	if errors.Is(err, pgx.ErrNoRows) {
		hostChanged = deref(d.Last) != "" && deref(d.Last) != host
	} else {
		projectChanged = last.ProjectID != "" && pid != "" && last.ProjectID != pid
		hostChanged = (last.HostID != "" && last.HostID != host) || (deref(d.Last) != "" && deref(d.Last) != host)
		prevDir := effectiveBotWorkingDir(last.WorkingDirectory, last.WorkspaceProject, last.HostID)
		currDir := effectiveBotWorkingDir(deref(d.WorkingDirectory), snap.Settings, host)
		workspaceChanged = last.WorkspaceKey != deref(d.WorkspaceKey) || prevDir != currDir
		profileChanged = last.Harness != "" && d.Harness != "" && last.Harness != d.Harness
		accountChanged = last.AccountBinding != effectiveAccount
	}
	// The native session of a batch knows nothing of the turns before it: this turn gets them with the history.
	afterBatch := false
	if reporter := nativeReporter(liveSession); reporter != "" {
		batch, err := executionMaybeAs[dispatchExecution](q, reporter)
		if err != nil {
			return err
		}
		afterBatch = batch != nil && batch.FreshContext
	}
	if !projectChanged && !hostChanged && !workspaceChanged && !profileChanged && !accountChanged && !afterBatch {
		return nil
	}
	// Bounded, as the other handoffs dispatch makes on its own: this runs under DISPATCH, and reading every reply of
	// the conversation held that lock for 15 s and 68 s on bot conversations of 529 and 1090 runs whose runs changed
	// host (2026-11-30, C-DAM-570 and C-FLT-941), with every GLOBAL writer queued behind a receipt waiting for it.
	turns, err := transcriptRecent(q, liveSession.ID, pid, e.ID)
	if err != nil {
		return err
	}
	sess := agentSession{
		ID:               liveSession.ID,
		AgentConfig:      liveSession.AgentConfig,
		Account:          deref(liveSession.Account),
		ProjectID:        pid,
		WorkingDirectory: deref(d.WorkingDirectory),
		WorkspaceKey:     deref(d.WorkspaceKey),
	}
	source := "host " + firstString(last.HostID, deref(d.Last))
	switch {
	case projectChanged:
		source = "project " + last.ProjectID
	case profileChanged:
		source = "profile change"
	case accountChanged:
		source = "account change"
	case workspaceChanged:
		source = "workspace change"
	case afterBatch:
		source = "conversation before the last batch"
	}
	// An account change alone keeps the account's own native thread of this conversation, as a session transition
	// does (sessionTransition): resume it with the turns since its last run.
	if accountChanged && effectiveAccount != "" && !projectChanged && !hostChanged && !workspaceChanged && !profileChanged && !afterBatch && !d.NativeStale {
		native, since, err := botAccountThread(q, e, liveSession, effectiveAccount, host, effectiveBotWorkingDir(deref(d.WorkingDirectory), snap.Settings, host), d, turns)
		if err != nil {
			return err
		}
		if native != "" {
			// The delta carries every turn since the account's last run, also those before the bound of the read above.
			if err := transcriptFillReplies(q, since); err != nil {
				return err
			}
			h, err := makeHandoff(q, &sess, since, "delta_since_target_last_seen", source)
			if err != nil {
				return err
			}
			liveSession.NativeSessionID = &native
			if h != nil {
				liveSession.PendingHandoffID = h.ID
			}
			return dispatchSessionPut(q, liveSession)
		}
	}
	h, err := makeHandoff(q, &sess, turns, "bot_compatibility_handoff", source)
	if err != nil {
		return err
	}
	liveSession.NativeSessionID = nil
	delete(liveSession.rest, "nativeSessionId")
	if projectChanged {
		delete(liveSession.rest, "nativeSessions")
	}
	if h != nil {
		liveSession.PendingHandoffID = h.ID
	}
	return dispatchSessionPut(q, liveSession)
}

// botAccountThread: the native thread the account binding's latest run of this conversation ran a turn on, when that
// run was in the dispatch's host, project, harness, workspace and directory, and the turns
// after it; "" when the account has no such thread. Only a succeeded latest run proves the thread: a failed run
// records the thread it was asked to resume even when the harness refused it.
func botAccountThread(q *Request, e *dispatchExecution, s *dispatchSession, binding, host, dir string, d dispatchSpec, turns []agentTurn) (string, []agentTurn, error) {
	sid := s.ID
	x, err := q.db().BotAccountLastDispatch(q.ctx(), db.BotAccountLastDispatchParams{
		SessionID: &sid, ID: e.ID, Binding: binding, SinceSeq: s.PMRolloverSeq,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil
	} else if err != nil {
		return "", nil, err
	}
	if !x.Succeeded || x.NativeSessionID == "" || x.HostID != host || x.ProjectID != deref(d.ProjectID) || x.Harness != d.Harness || x.WorkspaceKey != deref(d.WorkspaceKey) ||
		effectiveBotWorkingDir(x.WorkingDirectory, x.WorkspaceProject, x.HostID) != dir {
		return "", nil, nil
	}
	since, ok := turnsSince(turns, x.ID, e.ID)
	if !ok {
		return "", nil, nil
	}
	return x.NativeSessionID, since, nil
}

// turnsSince: the turns after the run `after`, without the run now starting (its request follows the handoff); false
// when the transcript does not hold `after`.
func turnsSince(turns []agentTurn, after, current string) ([]agentTurn, bool) {
	for i, t := range turns {
		if t.executionID == after {
			since := []agentTurn{}
			for _, t := range turns[i+1:] {
				if t.executionID != current {
					since = append(since, t)
				}
			}
			return since, true
		}
	}
	return nil, false
}

func botRunRowToContract(r db.BotRunsListRow, linkedTaskIDs []string) contract.BotRunRecord {
	if linkedTaskIDs == nil {
		linkedTaskIDs = []string{}
	}
	var failure *contract.Failure
	if r.State == "failed" || r.State == "cancelled" {
		failure = executionFailure(deref(r.Problem), r.Reason)
	}
	var automation *contract.BotAutomationRef
	if r.TriggerID != "" {
		automation = &contract.BotAutomationRef{Id: r.TriggerID, Name: r.TriggerName}
		if r.TriggerRevision > 0 {
			automation.Revision = ptr(int64(r.TriggerRevision))
		}
	}
	return contract.BotRunRecord{
		Id:             r.ID,
		BotId:          r.BotID,
		ProjectId:      r.ProjectID,
		BotRevision:    r.BotRevision,
		MemoryRevision: r.MemoryRevision,
		SessionId:      r.SessionID,
		ExecutionId:    optStr(r.ExecutionID),
		Cause:          contract.BotRunCause(r.Cause),
		State:          contract.BotRunState(r.State),
		Observation:    contract.BotRunObservation(r.Observation),
		Quiet:          r.Quiet,
		Reason:         optStr(r.Reason),
		SentBy:         optStr(r.SentBy),
		Source:         optStr(r.Source),
		HostId:         r.HostID,
		Problem:        r.Problem,
		Failure:        failure,
		CreatedAt:      r.CreatedAt.Time.UTC().Format(time.RFC3339Nano),
		StartedAt:      formatTimePtr(r.StartedAt),
		EndedAt:        formatTimePtr(r.EndedAt),
		LinkedTaskIds:  linkedTaskIDs,
		Automation:     automation,
	}
}

// readBotRun: one retained bot wake, including a skip with no execution.
func readBotRun(q *Request, id string) (contract.BotRunRecord, error) {
	rows, err := botRunsList(q, db.BotRunsListParams{ID: &id, Lim: 1})
	if err != nil {
		return contract.BotRunRecord{}, err
	}
	if len(rows) == 0 {
		return contract.BotRunRecord{}, errNotFound
	}
	senders, err := botRunSenders(q, rows[:1])
	if err != nil {
		return contract.BotRunRecord{}, err
	}
	signed := func(taskIDs []string) contract.BotRunRecord {
		run := botRunRowToContract(rows[0], taskIDs)
		run.SentBy = senders[0]
		return run
	}
	if rows[0].ExecutionID == "" {
		return signed(nil), nil
	}
	links, err := q.db().BotTasksByRunIDs(q.ctx(), []string{id})
	if err != nil {
		return contract.BotRunRecord{}, err
	}
	taskIDs := make([]string, 0, len(links))
	for _, l := range links {
		taskIDs = append(taskIDs, l.TaskID)
	}
	return signed(taskIDs), nil
}

// botRunSenders: the signature of who asked for each run: the run or the outside session that did, else the stored sender.
func botRunSenders(q *Request, rows []db.BotRunsListRow) ([]*string, error) {
	entries, out := make([]contract.HistoryEntry, len(rows)), make([]*string, len(rows))
	for i, row := range rows {
		sender := senderOf(row.SentBy, row.TraceActor)
		entries[i] = contract.HistoryEntry{Actor: &sender, At: float64(row.CreatedAt.Time.UnixMilli())}
	}
	err := resolveHistoryActors(q, entries)
	for i, e := range entries {
		out[i] = nonEmpty(e.Actor)
	}
	return out, err
}

// botWakeProvenance is captured on admission and carried through queued turns.
type botWakeProvenance struct {
	Cause          string        `json:"cause"`
	Name           string        `json:"name,omitempty"`
	Revision       int32         `json:"revision,omitempty"`
	Instance       int64         `json:"instance,omitempty"`
	PMChange       *pmChangeWake `json:"pmChange,omitempty"`
	FocusedProblem string        `json:"focusedProblem,omitempty"`
	Addressed      bool          `json:"addressed,omitempty"`
	// Generated are the parts of the message that Fleet wrote itself, records it quotes included. Placement does not
	// read paths in them (taskPathText).
	Generated []string `json:"generated,omitempty"`
}

type botWakeReq struct {
	Cause          string
	DedupKey       string
	LegacyKey      string
	Text           string
	SentBy         string
	Source         string
	Trigger        *db.Trigger
	At             time.Time
	FocusedProblem string // an automatic diagnosis records a pass in its idle Problem conversation
	Thread         string // the subject the wake belongs to (threads_bot.go changeThread); "" the bot's conversation without one
	PMChange       *pmChangeWake
	Addressed      bool
	FleetText      bool // Text is Fleet's own wording, not a person's or a record's instruction (botWakeProvenance.Generated)
}

// admitBotWake: a wake's turn in the bot's conversation for its subject (Run now, a trigger). A busy conversation
// queues the message as its next turn (fleet-conversations.md#rules); a paused bot's trigger wake is logged in
// trigger_log and not sent. Reply: the run (nil when queued or skipped), the conversation, and whether the wake was
// sent (a run started or a message queued). A dedup key already used returns its run, not sent.
func admitBotWake(q *Request, b *botFull, req botWakeReq) (run *contract.BotRunRecord, sessionID string, admitted bool, err error) {
	refusal := obs.ReasonUnknown
	if req.Source == "trigger" {
		_, span := obs.Start(obs.WithRun(q.ctx(), obs.Run{ProjectID: b.ProjectId}), "bot.wake.admission", obs.KindCheck)
		span.Set("fleet.bot_id", b.Id)
		if req.Trigger != nil {
			span.Set("fleet.trigger_id", req.Trigger.ID)
		}
		defer func() {
			span.Set("fleet.session_id", sessionID)
			switch {
			case err != nil:
				status, _, _ := errorAnswer(err)
				span.RecordDecision(obs.HTTPDecision(status, err))
			case admitted || run != nil:
				if run != nil {
					span.ExecutionID = run.ExecutionId
				}
				span.RecordDecision(obs.NewDecision(obs.DecisionOK, obs.ReasonNone))
			default:
				span.RecordDecision(obs.NewDecision(obs.DecisionRefused, refusal))
			}
			span.End(nil)
		}()
	}
	if req.DedupKey != "" {
		id, err := q.db().BotRunByRequest(q.ctx(), db.BotRunByRequestParams{BotID: &b.Id, RequestID: &req.DedupKey})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, "", false, err
		}
		if err == nil {
			rec, err := readBotRun(q, id)
			return &rec, deref(rec.SessionId), false, err
		}
	}
	triggerID := ""
	wake := &botWakeProvenance{Cause: req.Cause, PMChange: req.PMChange, FocusedProblem: req.FocusedProblem, Addressed: req.Addressed}
	if t := req.Trigger; t != nil {
		triggerID = t.ID
		wake.Name, wake.Revision, wake.Instance = t.Name, t.Revision, t.CreatedAt.UnixMicro()
	}
	s, err := botConversation(q, b, req.Thread)
	if err != nil {
		return nil, "", false, err
	}
	if err := acquireTxLock(q, "session:"+s.ID); err != nil {
		return nil, "", false, err
	}
	if s, err = sessionLocked(q, s.ID); err != nil {
		return nil, "", false, err
	}
	rid := firstString(req.DedupKey, "bot:"+newID())
	// One turn at a time per conversation; a bot's conversations run in parallel (fleet-conversations.md#rules).
	activeExec, err := agentActive(q, s.ID)
	if err != nil {
		return nil, "", false, err
	}
	if req.FocusedProblem != "" {
		if activeExec != nil {
			return nil, s.ID, false, nil
		}
		busy, err := taskSessionBusy(q, s.ID)
		if err != nil || busy {
			return nil, s.ID, false, err
		}
	}
	text := req.Text
	if req.FocusedProblem != "" {
		rows, err := q.db().ProblemWakeFamilies(q.ctx(), []string{req.FocusedProblem})
		if err != nil || len(rows) == 0 {
			return nil, s.ID, false, err
		}
		if reasons := rows[0].Reasons; reasons != "" {
			text += "\n" + quotedNote + reasons
		}
	}
	if req.FleetText {
		wake.Generated = []string{text}
	}
	var problems, questions []string
	below := ""
	if req.Thread == problemsSubject && req.Source == "trigger" {
		if activeExec != nil {
			refusal = obs.ReasonConflict
			return nil, s.ID, false, nil
		}
		queued, err := q.db().TriggerWakeQueued(q.ctx(), s.ID)
		if err != nil || queued {
			if queued {
				refusal = obs.ReasonConflict
			}
			return nil, s.ID, false, err
		}
		at := req.At
		if at.IsZero() {
			at = time.Now()
		}
		var lines []string
		lines, problems, questions, err = wakeBatch(q, b.Id, at)
		n := len(problems) + len(questions)
		if err != nil || n == 0 {
			return nil, s.ID, false, err
		}
		text = fmt.Sprintf("Fleet: %d items for you in project %s. "+quotedNote+"\n\n%s", n, b.ProjectId, strings.Join(lines, "\n\n"))
		if below, err = errorsBelowBar(q, b.Id); err != nil {
			return nil, s.ID, false, err
		}
		if below != "" {
			text += "\n\n" + below
		}
		wake.Generated = []string{text} // replaces the caller's head
	}
	if t := req.Trigger; t != nil {
		text += fmt.Sprintf("\n\nTrigger %s (revision %d)", t.Name, t.Revision)
		if t.Text != "" {
			text += "\n" + t.Text
		}
	}
	if req.Source == "trigger" && req.Cause != "manual" {
		if digest := botOperationsDigest(b); digest != "" {
			text += "\n\n" + digest
			wake.Generated = append(wake.Generated, digest)
		}
	}
	pending, err := pendingConversationOwnerInput(q, s, true)
	if err != nil {
		return nil, s.ID, false, err
	}
	if pending && len(problems)+len(questions) > 0 {
		return nil, s.ID, false, nil // a person's message goes first; the items stay pending
	}
	if activeExec != nil || pending {
		_, err := agentSubmitFrom(q, &contract.MessageSendRequest{SessionId: &s.ID, RequestId: &rid, Text: &text}, req.Source, triggerID, wake, nil, asks(q, fleetWake))
		if errors.Is(err, errBotAutomationsPaused) || errors.Is(err, errBotRuleDisabled) {
			return nil, s.ID, false, logBlockedTrigger(q, s, req.Trigger, firstString(req.LegacyKey, rid), req.Cause, err)
		}
		return nil, s.ID, err == nil, err
	}
	if err := botAuthorityCheck(q, b); err != nil {
		return nil, "", false, err
	}
	if err := syncBotSessionCompatibility(q, &s, b); err != nil {
		return nil, "", false, err
	}
	provenance := &agentProvenance{SentBy: req.SentBy, Source: req.Source, TriggerID: triggerID, BotWake: wake}
	e, err := agentEnqueue(q, &s, text, rid, nil, struct {
		BotContext *botExecutionContext `json:"botContext,omitempty"`
	}{botContextOf(b, req.Cause)}, "", provenance, asks(q, fleetWake))
	if errors.Is(err, errBotAutomationsPaused) && addressedBotRequest(triggerID, rid, wake) {
		if logErr := logBlockedTrigger(q, s, req.Trigger, firstString(req.LegacyKey, rid), req.Cause, err); logErr != nil {
			return nil, s.ID, false, logErr
		}
		_, err = agentSubmitFrom(q, &contract.MessageSendRequest{SessionId: &s.ID, RequestId: &rid, Text: &text}, req.Source, triggerID, wake, nil, asks(q, fleetWake))
		return nil, s.ID, err == nil, err
	}
	if errors.Is(err, errBotAutomationsPaused) || errors.Is(err, errBotRuleDisabled) {
		return nil, s.ID, false, logBlockedTrigger(q, s, req.Trigger, firstString(req.LegacyKey, rid), req.Cause, err)
	}
	if err != nil {
		return nil, "", false, err
	}
	focused := req.FocusedProblem != ""
	if focused {
		problems = []string{req.FocusedProblem}
	}
	if len(questions) > 0 {
		if err := q.db().RunQuestionsGiven(q.ctx(), db.RunQuestionsGivenParams{Ids: questions, ExecutionID: e.ID}); err != nil {
			return nil, "", false, err
		}
	}
	if below != "" {
		if err := audit(q, "bot:"+b.Id, "errors-below-bar", nil, e.ID, auditExtra{ProjectID: &b.ProjectId}); err != nil {
			return nil, "", false, err
		}
	}
	if len(problems)+len(questions) > 0 {
		if err := recordProblemWake(q, problems, e.ID, focused); err != nil {
			return nil, "", false, err
		}
	}
	if q.app != nil {
		afterCommit(q, func() { q.app.wakeDispatch() })
	}
	rec, err := readBotRun(q, e.ID)
	return &rec, s.ID, true, err
}

func botRunOp(q *Request, r *contract.BotRunRequest) (contract.BotRunReply, error) {
	var out contract.BotRunReply
	b, err := readBotFull(q, r.BotId)
	if err != nil {
		return out, err
	}
	if err := botDirects(q, b.BotRecord); err != nil {
		return out, err
	}
	if err := botRunMayStart(q, b.BotRecord); err != nil {
		return out, err
	}
	dedupKey := ""
	if rid := strings.TrimSpace(deref(r.RequestId)); rid != "" {
		dedupKey = "manual:" + rid
	}
	text := strings.TrimSpace(deref(r.Text))
	if text == "" {
		text = fmt.Sprintf("Fleet: manual run requested for %s (%s). Inspect your project state and handle any open work.", b.Settings.Name, b.ProjectId)
	}
	var trigger *db.Trigger
	if r.AutomationId != nil {
		saved, err := getBotTrigger(q, b.Id, *r.AutomationId)
		if err != nil {
			return out, err
		}
		if saved.PresetID == youtrackPreset {
			return out, fail(409, "YouTrack triggers run only for verified YouTrack activity")
		}
		if saved.Shadow {
			return out, fail(409, "Shadow triggers record observations through trigger_run")
		}
		if dedupKey != "" {
			dedupKey = "trigger:" + saved.ID + ":" + dedupKey
		}
		trigger = &saved
	}
	subject := ""
	if trigger != nil {
		subject = "trigger:" + trigger.ID // a trigger's Run now: its own conversation, as its timed wakes
	}
	run, sessionID, admitted, err := admitBotWake(q, &b, botWakeReq{
		Trigger:  trigger,
		Cause:    "manual",
		DedupKey: dedupKey,
		Text:     text,
		SentBy:   director(q),
		Source:   "bot_run",
		Thread:   subject,
	})
	if err != nil {
		return out, err
	}
	fresh, err := readBot(q, b.Id)
	if err != nil {
		return out, err
	}
	return contract.BotRunReply{Bot: fresh, Run: run, SessionId: sessionID, Admitted: admitted}, nil
}

func botPauseOp(q *Request, r *contract.BotPauseRequest) (contract.BotPauseReply, error) {
	var out contract.BotPauseReply
	b, err := readBotFull(q, r.BotId)
	if err != nil {
		return out, err
	}
	if err := botDirects(q, b.BotRecord); err != nil {
		return out, err
	}
	// Pausing stops another bot's work; resuming its own would lift the pause that holds against it.
	check := botRunMayStart
	if r.Paused {
		check = func(q *Request, bot contract.BotRecord) error { return agentMayStopBot(q, bot.Id) }
	}
	if err := check(q, b.BotRecord); err != nil {
		return out, err
	}
	prev := b.Paused
	if prev != r.Paused {
		var resumeSession agentSession
		if !r.Paused {
			resumeSession, err = botConversation(q, &b, "bot-resume")
			if err != nil {
				return out, err
			}
			if err := acquireTxLock(q, "session:"+resumeSession.ID); err != nil {
				return out, err
			}
		}
		by := actor(q, "fleet")
		if err := q.db().BotSetPaused(q.ctx(), db.BotSetPausedParams{ID: b.Id, Paused: r.Paused, PausedBy: &by}); err != nil {
			return out, err
		}
		if err := audit(q, "bot:"+b.Id, "paused", prev, r.Paused, auditExtra{ProjectID: &b.ProjectId, Reason: deref(r.Reason)}); err != nil {
			return out, err
		}
		if !r.Paused {
			if err := problemsAdoptOnResume(q, b.Id); err != nil {
				return out, err
			}
			cursor, err := head(q.ctx(), q.tx)
			if err != nil {
				return out, err
			}
			if err := q.db().BotResumeRules(q.ctx(), db.BotResumeRulesParams{BotID: b.Id, Cursor: cursor}); err != nil {
				return out, err
			}
			text, err := botResumeText(q, &b)
			if err != nil {
				return out, err
			}
			_, err = agentSubmit(q, &contract.MessageSendRequest{SessionId: &resumeSession.ID,
				RequestId: ptr("bot-resume:" + newID()), Text: &text}, "wake", fleetFor(q, fleetWake))
			if err != nil {
				return out, err
			}
			if q.app != nil {
				afterCommit(q, func() { q.app.wakeBots() })
			}
		}
	}
	fresh, err := readBot(q, b.Id)
	return contract.BotPauseReply{Bot: fresh}, err
}

func botResumeText(q *Request, b *botFull) (string, error) {
	text := "Fleet: your automations resumed. Check current records before acting."
	dir, err := resolvePersonLive(q, b.Director)
	if err != nil || !mayAccessProjectID(dir, b.ProjectId) {
		return text, err
	}
	tasks, err := q.db().BotResumeTaskState(q.ctx(), &b.ProjectId)
	if err != nil {
		return "", err
	}
	waiting, err := pausedBotRequests(q, &b.Id, true)
	if err != nil {
		return "", err
	}
	lines := []string{text, fmt.Sprintf("Open tasks in your project (%d)", len(tasks))}
	for _, task := range tasks {
		lines = append(lines, fmt.Sprintf("- %s %s (%s)", task.Code, task.Title, task.State))
	}
	if len(waiting) > 0 {
		lines = append(lines, fmt.Sprintf("Addressed requests still waiting: %d. Read open questions and assigned Problems.", len(waiting[0].Requests)))
	}
	return strings.Join(lines, "\n"), nil
}

// stopBotRuns uses the standard execution stop lifecycle for a snapshot of the bot’s active turns.
func stopBotRuns(q *Request, botID string, limit *int32, expected *string) ([]contract.BotStopAllOutcome, error) {
	b, err := readBot(q, botID)
	if err != nil {
		return nil, err
	}
	if err := botDirects(q, b); err != nil {
		return nil, err
	}
	if err := agentMayStopBot(q, b.Id); err != nil {
		return nil, err
	}
	ids, err := q.db().BotRunsActive(q.ctx(), db.BotRunsActiveParams{BotID: &b.Id, Lim: limit})
	if err != nil {
		return nil, err
	}
	if expected != nil && len(ids) > 0 && ids[0] != *expected {
		return nil, fail(409, "The active run changed. Review the bot’s runs and try again")
	}
	out := make([]contract.BotStopAllOutcome, 0, len(ids))
	for _, id := range ids {
		rep, err := requestExecutionStop(q, id, false)
		if err != nil {
			return nil, err
		}
		if err := settleBotRun(q, id); err != nil {
			return nil, err
		}
		out = append(out, contract.BotStopAllOutcome{ExecutionId: id, Stop: rep.Stop})
	}
	return out, nil
}

func botStopOp(q *Request, r *contract.BotStopRequest) (contract.BotStopReply, error) {
	out := contract.BotStopReply{BotId: r.BotId}
	stops, err := stopBotRuns(q, r.BotId, ptr(int32(1)), r.ExpectedExecutionId)
	if err != nil || len(stops) == 0 {
		return out, err
	}
	out.Stopped, out.Stop = true, &stops[0].Stop
	rec, err := readBotRun(q, stops[0].ExecutionId)
	if err != nil {
		return out, err
	}
	out.Run = &rec
	return out, nil
}

func botStopAllOp(q *Request, r *contract.BotStopAllRequest) (contract.BotStopAllReply, error) {
	stops, err := stopBotRuns(q, r.BotId, nil, nil)
	return contract.BotStopAllReply{BotId: r.BotId, Outcomes: stops}, err
}

// botRunsList reads BotRunsList walking execution_bot_run_created: sorting every bot run instead loads each run's
// large data to compute the sort key.
func botRunsList(q *Request, p db.BotRunsListParams) ([]db.BotRunsListRow, error) {
	return walkingIndex(q, func() ([]db.BotRunsListRow, error) { return q.db().BotRunsList(q.ctx(), p) })
}

func botRunsOp(q *Request, r *contract.BotRunsRequest) (contract.BotRunsReply, error) {
	out := contract.BotRunsReply{Runs: []contract.BotRunRecord{}}
	if r.BotId != nil && *r.BotId != "" {
		if _, err := readBot(q, *r.BotId); err != nil {
			return out, err
		}
	}
	if r.ProjectId != nil && *r.ProjectId != "" && projectSettingsOf(q, *r.ProjectId) == nil {
		return out, errNotFound
	}
	var afterSeq *int64
	var afterID *string
	if r.After != nil && *r.After != "" {
		parts := strings.SplitN(*r.After, ":", 2)
		if len(parts) != 2 || parts[1] == "" {
			return out, fail(400, "Invalid bot runs cursor")
		}
		if _, err := strconv.ParseInt(parts[0], 10, 64); err != nil {
			return out, fail(400, "Invalid bot runs cursor")
		}
		cursor, err := readBotRun(q, parts[1])
		if err != nil {
			if errors.Is(err, errNotFound) {
				return out, fail(400, "Invalid bot runs cursor")
			}
			return out, err
		}
		// Resolve the observation by id so cursors from the former execution
		// sequence still continue at the same row in wake history.
		at, err := time.Parse(time.RFC3339Nano, cursor.CreatedAt)
		if err != nil {
			return out, err
		}
		seq := at.UnixMicro()
		afterSeq = &seq
		afterID = &parts[1]
	}
	limit := int64(50)
	if r.Limit != nil {
		limit = *r.Limit
		if limit < 1 {
			return out, fail(400, "Expected limit >= 1")
		}
		if limit > 200 {
			limit = 200
		}
	}
	var state, cause, obs *string
	if r.State != nil {
		s := string(*r.State)
		state = &s
	}
	if r.Cause != nil {
		c := string(*r.Cause)
		cause = &c
	}
	if r.Observation != nil {
		o := string(*r.Observation)
		obs = &o
	}
	rows, err := botRunsList(q, db.BotRunsListParams{
		ID:                r.RunId,
		BotID:             r.BotId,
		TriggerID:         r.AutomationId,
		ProjectID:         r.ProjectId,
		ProjectIds:        r.ProjectIds,
		ExcludeProjectIds: r.ExcludeProjectIds,
		State:             state,
		Cause:             cause,
		Observation:       obs,
		Quiet:             r.Quiet,
		AfterSeq:          afterSeq,
		AfterID:           afterID,
		Lim:               int32(limit + 1),
	})
	if err != nil {
		return out, err
	}
	if int64(len(rows)) > limit {
		out.HasMore = true
		rows = rows[:limit]
	}
	runIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if q.person != nil && !mayAccessProjectID(q.person, row.ProjectID) {
			continue
		}
		if row.ExecutionID != "" {
			runIDs = append(runIDs, row.ExecutionID)
		}
	}
	linkedByRun := map[string][]string{}
	if len(runIDs) > 0 {
		links, err := q.db().BotTasksByRunIDs(q.ctx(), runIDs)
		if err != nil {
			return out, err
		}
		for _, l := range links {
			linkedByRun[l.ExecutionID] = append(linkedByRun[l.ExecutionID], l.TaskID)
		}
	}
	senders, err := botRunSenders(q, rows)
	if err != nil {
		return out, err
	}
	for i, row := range rows {
		if q.person != nil && !mayAccessProjectID(q.person, row.ProjectID) {
			continue
		}
		run := botRunRowToContract(row, linkedByRun[row.ID])
		run.SentBy = senders[i]
		out.Runs = append(out.Runs, run)
	}
	if out.HasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		next := fmt.Sprintf("%d:%s", last.Seq, last.ID)
		out.NextAfter = &next
	}
	return out, nil
}

func linkBotTask(q *Request, botID, taskID, projectID, kind, createdBy string, sessionID, executionID *string) error {
	if botID == "" || taskID == "" {
		return nil
	}
	return q.db().BotTaskUpsert(q.ctx(), db.BotTaskUpsertParams{
		BotID:       botID,
		TaskID:      taskID,
		ProjectID:   projectID,
		LinkKind:    kind,
		CreatedBy:   createdBy,
		SessionID:   sessionID,
		ExecutionID: executionID,
	})
}

func botTaskLinkToContract(botID, botName, taskID, projectID string, sessionID, execID *string, kind, createdBy string, createdAt time.Time) contract.BotTaskLink {
	return contract.BotTaskLink{
		BotId:       botID,
		BotName:     botName,
		CreatedAt:   createdAt.UTC().Format(time.RFC3339Nano),
		CreatedBy:   createdBy,
		ExecutionId: execID,
		LinkKind:    contract.BotTaskLinkKind(kind),
		ProjectId:   projectID,
		SessionId:   sessionID,
		TaskId:      taskID,
	}
}

func botTaskRowToContract(r db.BotTasksListRow) contract.BotTaskRecord {
	byState := map[string]int64{}
	if len(r.ExecutionsByState) > 0 {
		_ = json.Unmarshal(r.ExecutionsByState, &byState)
	}
	if byState == nil {
		byState = map[string]int64{}
	}
	return contract.BotTaskRecord{
		AcceptedAt:        formatTimePtr(r.AcceptedAt),
		AcceptedBy:        r.AcceptedBy,
		BotId:             r.BotID,
		BotName:           r.BotName,
		CreatedAt:         r.CreatedAt.UTC().Format(time.RFC3339Nano),
		CreatedBy:         r.CreatedBy,
		ExecutionCount:    r.ExecutionCount,
		ExecutionId:       r.ExecutionID,
		ExecutionsByState: byState,
		LinkKind:          contract.BotTaskLinkKind(r.LinkKind),
		OpenQuestions:     r.OpenQuestions,
		PauseReason:       r.PauseReason,
		Priority:          r.Priority,
		ProjectId:         r.ProjectID,
		SessionId:         r.SessionID,
		State:             r.State,
		TaskCode:          r.TaskCode,
		TaskId:            r.TaskID,
		Title:             r.Title,
		UpdatedAt:         r.UpdatedAt.UTC().Format(time.RFC3339Nano),
		WaitReason:        r.WaitReason,
	}
}

func botTaskLinkOp(q *Request, r *contract.BotTaskLinkRequest) (contract.BotTaskLinkReply, error) {
	var out contract.BotTaskLinkReply
	if r.BotId == "" || r.TaskId == "" {
		return out, fail(400, "Expected botId and taskId")
	}
	b, err := readBotFull(q, r.BotId)
	if err != nil {
		return out, err
	}
	if q.agent != "" {
		if err := botAuthorityCheck(q, &b); err != nil {
			return out, err
		}
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return out, err
	}
	if deref(t.ProjectID) != b.ProjectId {
		return out, fail(400, "Task project does not match bot project")
	}
	kind := string(contract.BotTaskLinkKindManaged)
	if r.LinkKind != nil {
		if !r.LinkKind.Valid() {
			return out, fail(400, "Invalid linkKind")
		}
		kind = string(*r.LinkKind)
	}
	var sessionID, execID *string
	if id := deref(r.ExecutionId); id != "" {
		run, err := readBotRun(q, id)
		if err != nil {
			return out, err
		}
		if run.BotId != b.Id {
			return out, fail(400, "Bot run does not belong to bot")
		}
		sessionID, execID = run.SessionId, &run.Id
	} else if callerExec := strings.TrimPrefix(q.agent, "execution:"); callerExec != "" && q.agent != callerExec {
		if run, err := readBotRun(q, callerExec); err == nil && run.BotId == b.Id {
			sessionID, execID = run.SessionId, &run.Id
		} else if err != nil && !errors.Is(err, errNotFound) {
			return out, err
		}
	}
	if err := linkBotTask(q, b.Id, t.ID, b.ProjectId, kind, actor(q, director(q)), sessionID, execID); err != nil {
		return out, err
	}
	row, err := q.db().BotTaskGet(q.ctx(), db.BotTaskGetParams{BotID: b.Id, TaskID: t.ID})
	if err != nil {
		return out, err
	}
	out.Link = botTaskLinkToContract(row.BotID, row.BotName, row.TaskID, row.ProjectID, row.SessionID, row.ExecutionID, row.LinkKind, row.CreatedBy, row.CreatedAt)
	return out, nil
}

func botTasksOp(q *Request, r *contract.BotTasksRequest) (contract.BotTasksReply, error) {
	out := contract.BotTasksReply{Tasks: []contract.BotTaskRecord{}}
	if r.BotId == "" {
		return out, fail(400, "Expected botId")
	}
	botCtx, botRead := obs.Start(q.ctx(), "bot_tasks.resolve", obs.KindInternal)
	projectID, err := q.db().BotTaskListProject(botCtx, r.BotId)
	botRead.End(err)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, errNotFound
	}
	if err != nil {
		return out, err
	}
	if q.person != nil && !mayAccessProjectID(q.person, projectID) {
		return out, errNotFound
	}
	var afterSeq *int64
	var afterTaskID *string
	if r.After != nil && *r.After != "" {
		parts := strings.SplitN(*r.After, ":", 2)
		if len(parts) != 2 || parts[1] == "" {
			return out, fail(400, "Invalid bot tasks cursor")
		}
		seq, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || seq < 0 {
			return out, fail(400, "Invalid bot tasks cursor")
		}
		afterSeq = &seq
		afterTaskID = &parts[1]
	}
	limit := int64(50)
	if r.Limit != nil {
		limit = *r.Limit
		if limit < 1 {
			limit = 1
		}
		if limit > 200 {
			limit = 200
		}
	}
	pageCtx, pageRead := obs.Start(q.ctx(), "bot_tasks.page", obs.KindInternal)
	rows, err := q.db().BotTasksList(pageCtx, db.BotTasksListParams{
		BotID:       r.BotId,
		State:       r.State,
		AfterSeq:    afterSeq,
		AfterTaskID: afterTaskID,
		Lim:         int32(limit + 1),
	})
	pageRead.End(err)
	if err != nil {
		return out, err
	}
	if int64(len(rows)) > limit {
		out.HasMore = true
		rows = rows[:limit]
	}
	var accepted []string
	var stored []*string
	for _, row := range rows {
		if stored = append(stored, row.AcceptedBy); strings.Contains(deref(row.AcceptedBy), "@") {
			accepted = append(accepted, row.TaskID)
		}
	}
	acts, err := outsideActs(q, accepted, nil, stored...)
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		if q.person != nil && !mayAccessProjectID(q.person, row.ProjectID) {
			continue
		}
		row.AcceptedBy = personOr(row.AcceptedBy, acts, "task:"+row.TaskID+" completed")
		out.Tasks = append(out.Tasks, botTaskRowToContract(row))
	}
	if out.HasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		next := fmt.Sprintf("%d:%s", last.Seq, last.TaskID)
		out.NextAfter = &next
	}
	return out, nil
}

// getBotTrigger: the trigger id of the bot, errNotFound when it is another target's or absent.
func getBotTrigger(q *Request, botID, id string) (db.Trigger, error) {
	t, err := q.db().TriggerGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deref(t.BotID) != botID) {
		return t, errNotFound
	}
	return t, err
}
