package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	readerWatchSource       = "reader-watch"
	readerUnavailablePrefix = "problem:reader-unavailable:"
)

type readerUnavailableGroup struct {
	bots              []string
	nonPersonBots     []string
	problemCodes      []string
	questionCodes     []string
	details           []string
	projectCounts     map[string]int
	hasNonPersonPause bool
}

type recoveryBlockedRecord struct {
	PausedBot  string                           `json:"pausedBot"`
	ObservedAt string                           `json:"observedAt"`
	Actions    []contract.ProblemRecoveryAction `json:"actions"`
}

// reconcileUnavailableReaders enforces the reader-availability invariant (owner decision, 2026-12-09):
// every open Problem and every open question has an addressee able to act now.
// When a bot addressee is paused, stopped, or silent past its escalation time, the item moves to
// another running bot with the same duty if one exists, otherwise to the owner via one grouped
// unowned critical Problem per root cause (reusing the existing critical SLA escalation path).
func reconcileUnavailableReaders(q *Request, now time.Time) (map[string]bool, error) {
	duties, err := problemDuties(q)
	if err != nil {
		return nil, err
	}
	// Read bot availability with deleted rows visible so tombstoned (stopped) bots are detected
	// accurately by tombstoned_at IS NOT NULL with their real name and director.
	if err := q.db().TxShowDeleted(q.ctx(), "on"); err != nil {
		return nil, err
	}
	problems, err := q.db().ProblemsBotAddressees(q.ctx())
	var questions []db.QuestionsBotAddresseesRow
	if err == nil {
		questions, err = q.db().QuestionsBotAddressees(q.ctx())
	}
	if resetErr := q.db().TxShowDeleted(q.ctx(), "off"); resetErr != nil && err == nil {
		err = resetErr
	}
	if err != nil {
		return nil, err
	}

	groupedIDs := map[string]bool{}
	deferredCauses := map[string]bool{}
	groups := map[string]*readerUnavailableGroup{}
	type activeReader struct {
		botName   string
		problemID string
		projectID string
		busy      bool
	}
	activeSilent := map[string]activeReader{}
	addGroup := func(cause, botName, probCode, qCode, projectID, detail string, nonPersonPause bool) {
		g := groups[cause]
		if g == nil {
			g = &readerUnavailableGroup{projectCounts: map[string]int{}}
			groups[cause] = g
		}
		if botName != "" && !slices.Contains(g.bots, botName) {
			g.bots = append(g.bots, botName)
		}
		added := false
		if probCode != "" && !slices.Contains(g.problemCodes, probCode) {
			g.problemCodes = append(g.problemCodes, probCode)
			added = true
		}
		if qCode != "" && !slices.Contains(g.questionCodes, qCode) {
			g.questionCodes = append(g.questionCodes, qCode)
			added = true
		}
		if added && projectID != "" {
			g.projectCounts[projectID]++
		}
		if detail != "" {
			g.details = append(g.details, detail)
		}
		if nonPersonPause {
			g.hasNonPersonPause = true
			if botName != "" && !slices.Contains(g.nonPersonBots, botName) {
				g.nonPersonBots = append(g.nonPersonBots, botName)
			}
		}
	}

	wokeBots := false
	for _, p := range problems {
		if p.HasOpenEscalation || p.Source == connectionHealthSource {
			continue
		}
		threshold := dutyNewMinutes * time.Minute
		if p.Severity == string(contract.ProblemSeverityCritical) {
			threshold = problemCriticalSLA
		}
		// D2 counting action: phase change (excluding Fleet-assigned stuck) or work linked.
		// A note alone does not count.
		hasAction := (p.Phase != "new" && p.Phase != "stuck") || strings.TrimSpace(p.Work) != ""
		reason := readerUnavailableReason(p.OwnerPaused, p.OwnerStopped, hasAction, p.ReaderSince.Time, now, threshold)
		if reason == "" {
			continue
		}
		cancelled, busy, err := deliveryRecoveryTaskFence(q, p.Source, p.Cause, p.Data)
		if err != nil {
			return nil, err
		}
		if cancelled {
			continue
		}
		if reason == "silent" && p.OwnerActive {
			activeSilent[problemCode(p.Seq)] = activeReader{
				botName: firstString(p.OwnerName, deref(p.OwnerBotID)), problemID: p.ID, projectID: deref(p.ProjectID), busy: busy,
			}
			continue
		}
		if busy {
			groupedIDs[p.ID] = true
			deferredCauses[reason] = true
			if reason == "paused" {
				deferredCauses["recovery-blocked"] = true
			}
			continue
		}
		ownerID := deref(p.OwnerBotID)
		if nextBot := nextRunningDutyBot(q, duties, deref(p.ProjectID), ownerID); nextBot != "" {
			if err := q.db().ProblemReassignOwner(q.ctx(), db.ProblemReassignOwnerParams{ID: p.ID, OwnerBotID: nextBot}); err != nil {
				return nil, err
			}
			if err := audit(q, "problem:"+problemCode(p.Seq), "owner_bot_id", ownerID, nextBot, auditExtra{
				ProjectID: p.ProjectID, Reason: "reader " + reason,
			}); err != nil {
				return nil, err
			}
			wokeBots = true
			continue
		}
		botName := firstString(p.OwnerName, ownerID)
		code := problemCode(p.Seq)
		personPaused := reason == "paused" && botPausedByPerson(p.OwnerPaused, p.OwnerPausedBy)
		// Owner decision (2026-12-10): a bot paused by a person raises no owner question about its backlog,
		// except an item that is critical and past its deadline, which may still be asked naming that item.
		criticalPastDeadline := personPaused && p.Severity == string(contract.ProblemSeverityCritical) &&
			!now.Before(problemCriticalSince(p).Add(problemCriticalSLA))
		if !criticalPastDeadline {
			groupedIDs[p.ID] = true
		}
		if p.Source == "task-recovery" {
			actions, allBlocked, err := evaluateTaskRecoveryAllBlocked(q, dbProblemFromAddressee(p))
			if err != nil {
				return nil, err
			}
			if allBlocked {
				note := formatRecoveryBlockedNote(botName, actions)
				rec := recoveryBlockedRecord{
					PausedBot:  botName,
					ObservedAt: now.UTC().Format(time.RFC3339),
					Actions:    actions,
				}
				if err := q.db().ProblemRecordRecoveryBlocked(q.ctx(), db.ProblemRecordRecoveryBlockedParams{
					ID: p.ID, Note: note, RecoveryBlocked: jsonBytes(rec),
				}); err != nil {
					return nil, err
				}
				// D4: a Problem with no eligible action becomes one held task against its rule.
				tracked := false
				if strings.TrimSpace(p.Work) != "" {
					var err error
					if tracked, err = problemTaskOpen(q, p.Work); err != nil {
						return nil, err
					}
				}
				if !tracked {
					ruleKey := readerWatchNoActionRuleKey(p)
					taskCode, err := ensureProblemHeldTask(q, "Reader watch: no eligible action for "+ruleKey,
						fmt.Sprintf("Resolve blocked rule %s (%s): %s", ruleKey, code, note))
					if err != nil {
						return nil, err
					}
					if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Work: &taskCode}); err != nil {
						return nil, err
					}
					if err := refreshProblemTaskBrief(q, taskCode); err != nil {
						return nil, err
					}
					if err := audit(q, "problem:"+code, "work", p.Work, taskCode, auditExtra{ProjectID: p.ProjectID}); err != nil {
						return nil, err
					}
				}
				addGroup("recovery-blocked", botName, code, "", deref(p.ProjectID), fmt.Sprintf("%s (%s): %s", code, botName, note), !personPaused)
				continue
			}
		}
		// D4: a miss where a counting action was eligible stays with the duty bot (never asks the owner).
		addGroup(reason, botName, code, "", deref(p.ProjectID), "", reason == "paused" && !personPaused)
	}

	for _, row := range questions {
		reason := readerUnavailableReason(row.BotPaused, row.BotStopped, false, row.ReaderSince.Time, now, dutyNewMinutes*time.Minute)
		if reason == "" {
			continue
		}
		if reason == "silent" && row.BotActive {
			activeSilent[firstString(row.Code, row.ID)] = activeReader{botName: firstString(row.BotName, row.BotID), projectID: deref(row.EffectiveProjectID)}
			continue
		}
		if nextBot := nextRunningDutyBot(q, duties, deref(row.EffectiveProjectID), row.BotID); nextBot != "" {
			if err := q.db().QuestionReassignBot(q.ctx(), db.QuestionReassignBotParams{Holder: "bot:" + nextBot, ID: row.ID}); err != nil {
				return nil, err
			}
			if err := audit(q, "question:"+row.ID, "addressed_to", "bot:"+row.BotID, "bot:"+nextBot, auditExtra{
				ProjectID: row.EffectiveProjectID, Reason: "reader " + reason,
			}); err != nil {
				return nil, err
			}
			wokeBots = true
			continue
		}
		personPaused := reason == "paused" && botPausedByPerson(row.BotPaused, row.BotPausedBy)
		addGroup(reason, firstString(row.BotName, row.BotID), "", firstString(row.Code, row.ID), deref(row.EffectiveProjectID), "", reason == "paused" && !personPaused)
	}

	if wokeBots && q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}

	held, err := q.db().ProblemsOpenOf(q.ctx(), db.ProblemsOpenOfParams{Prefix: ptr(readerUnavailablePrefix)})
	if err != nil {
		return nil, err
	}
	openByCause := make(map[string]string, len(held))
	for _, h := range held {
		openByCause[h.Cause] = h.ID
	}

	// An active turn defers a first escalation, but proves no progress on a previously
	// grouped item. Keep that item in the same occurrence until its own state changes.
	// Keep the individual SLA exclusion even when a task lock defers the group refresh.
	if id := openByCause[readerUnavailablePrefix+"silent"]; id != "" && len(activeSilent) > 0 {
		p, err := q.db().ProblemGet(q.ctx(), id)
		if err != nil {
			return nil, err
		}
		var previous struct {
			ProblemCodes  []string `json:"problemCodes"`
			QuestionCodes []string `json:"questionCodes"`
		}
		if err := json.Unmarshal(p.Data, &previous); err != nil {
			return nil, err
		}
		onlyActive := groups["silent"] == nil
		for _, code := range previous.ProblemCodes {
			if reader, ok := activeSilent[code]; ok {
				addGroup("silent", reader.botName, code, "", reader.projectID, "", false)
				groupedIDs[reader.problemID] = true
				deferredCauses["silent"] = deferredCauses["silent"] || reader.busy
			}
		}
		for _, code := range previous.QuestionCodes {
			if reader, ok := activeSilent[code]; ok {
				addGroup("silent", reader.botName, "", code, reader.projectID, "", false)
			}
		}
		if onlyActive && groups["silent"] != nil {
			groupedIDs[id] = true
		}
	}

	for _, causeKey := range []string{"paused", "stopped", "silent", "recovery-blocked"} {
		cause := readerUnavailablePrefix + causeKey
		if deferredCauses[causeKey] {
			if id, ok := openByCause[cause]; ok {
				groupedIDs[id] = true
			}
			delete(openByCause, cause)
		}
		g := groups[causeKey]
		if g == nil || (len(g.problemCodes) == 0 && len(g.questionCodes) == 0) {
			continue
		}
		if deferredCauses[causeKey] {
			continue
		}
		text := formatReaderUnavailableText(causeKey, g)
		totalItems := int64(len(g.problemCodes) + len(g.questionCodes))
		// D4: reader-watch is never routed to HAL0 and never creates an owner question.
		severity := contract.ProblemSeverityNormal
		payload := struct {
			Reason        string         `json:"reason"`
			Bots          []string       `json:"bots"`
			NonPersonBots []string       `json:"nonPersonBots,omitempty"`
			ProblemCodes  []string       `json:"problemCodes,omitempty"`
			QuestionCodes []string       `json:"questionCodes,omitempty"`
			ProblemCount  int            `json:"problemCount"`
			QuestionCount int            `json:"questionCount"`
			ProjectCounts map[string]int `json:"projectCounts"`
			Details       []string       `json:"details,omitempty"`
		}{
			Reason:        causeKey,
			Bots:          g.bots,
			NonPersonBots: g.nonPersonBots,
			ProblemCodes:  g.problemCodes,
			QuestionCodes: g.questionCodes,
			ProblemCount:  len(g.problemCodes),
			QuestionCount: len(g.questionCodes),
			ProjectCounts: g.projectCounts,
			Details:       g.details,
		}
		prob := Problem{
			Cause:       cause,
			Text:        text,
			Severity:    severity,
			Unowned:     true,
			RefreshText: true,
			RefreshData: true,
			Count:       totalItems,
			SeenAt:      &now,
			Data:        payload,
		}
		if id, ok := openByCause[cause]; ok {
			data, err := problemData(readerWatchSource, prob)
			if err != nil {
				return nil, err
			}
			if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{
				ID: id, Tally: ptr(int32(min(totalItems, 1<<31-1))), ObservedAt: tsOf(&now),
				Text: &text, Data: data, Severity: ptr(string(severity)),
			}); err != nil {
				return nil, err
			}
			if err := q.db().ProblemClearReaderWatchOwner(q.ctx(), id); err != nil {
				return nil, err
			}
			fresh, err := q.db().ProblemGet(q.ctx(), id)
			if err != nil {
				return nil, err
			}
			// D4: reader-watch never creates or keeps an owner question.
			openRows, err := q.db().ProblemOpenQuestions(q.ctx(), db.ProblemOpenQuestionsParams{
				ProblemID: fresh.ID, QuestionID: fresh.QuestionID,
			})
			if err != nil {
				return nil, err
			}
			if len(openRows) > 0 {
				ids := make([]string, 0, len(openRows))
				for _, row := range openRows {
					ids = append(ids, row.ID)
				}
				if err := questionsWithdrawReason(q, ids, "reader-watch-no-owner-question"); err != nil {
					return nil, err
				}
			}
			delete(openByCause, cause)
			continue
		}
		if err := problemRaise(q, readerWatchSource, prob); err != nil {
			return nil, err
		}
	}

	if len(openByCause) > 0 {
		gone := make([]string, 0, len(openByCause))
		for _, id := range openByCause {
			gone = append(gone, id)
		}
		slices.Sort(gone)
		if err := problemsCloseIDs(q, gone, "cleared"); err != nil {
			return nil, err
		}
	}
	return groupedIDs, nil
}

func readerWatchNoActionRuleKey(p db.ProblemsBotAddresseesRow) string {
	if strings.HasPrefix(p.Cause, "problem:task-recovery:") {
		parts := strings.Split(p.Cause, ":")
		if len(parts) >= 4 && parts[len(parts)-1] != "" {
			return "task-recovery:" + parts[len(parts)-1]
		}
	}
	return firstString(p.Rule, p.Source)
}

func readerUnavailableReason(paused, stopped, hasAction bool, since, now time.Time, threshold time.Duration) string {
	switch {
	case stopped:
		return "stopped"
	case paused:
		return "paused"
	case !hasAction && !since.IsZero() && !now.Before(since.Add(threshold)):
		return "silent"
	default:
		return ""
	}
}

// botPausedByPerson reports whether the bot's pause was set by a person (human email actor)
// rather than Fleet automation (e.g. fleet:burst) or an agent (e.g. execution:...).
func botPausedByPerson(paused bool, pausedBy string) bool {
	return paused && strings.Contains(pausedBy, "@") && !strings.Contains(pausedBy, ":")
}

// problemCriticalSince matches ProblemsCriticalDue's deadline anchor: max(phase_at, readerMovedAt).
func problemCriticalSince(p db.ProblemsBotAddresseesRow) time.Time {
	since := p.PhaseAt
	var d struct {
		ReaderMovedAt string `json:"readerMovedAt"`
	}
	if len(p.Data) > 0 && json.Unmarshal(p.Data, &d) == nil && d.ReaderMovedAt != "" {
		if moved, err := time.Parse(time.RFC3339Nano, d.ReaderMovedAt); err == nil && moved.After(since) {
			since = moved
		}
	}
	return since
}

// formatReaderUnavailableQuestionText formats a stable owner question without volatile counts, bot lists, or item lists.
func formatReaderUnavailableQuestionText(p db.Problem) string {
	code := problemCode(p.Seq)
	var d struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(p.Data, &d)
	reason := d.Reason
	if reason == "" {
		reason = strings.TrimPrefix(p.Cause, readerUnavailablePrefix)
	}
	switch reason {
	case "paused":
		return fmt.Sprintf("Waiting on you: a duty bot was paused by Fleet with no running fallback duty. Check %s to resume the bot or act on waiting items. (%s, only you can do this)", code, code)
	case "stopped":
		return fmt.Sprintf("Waiting on you: a duty bot is stopped with no running fallback duty. Check %s to reassign or act on waiting items. (%s, only you can do this)", code, code)
	case "silent":
		return fmt.Sprintf("Waiting on you: a duty bot took no recorded action within the escalation window. Check %s for waiting items. (%s, only you can do this)", code, code)
	case "recovery-blocked":
		return fmt.Sprintf("Waiting on you: task recovery is blocked while a duty bot is paused. Check %s for blocked actions. (%s, only you can do this)", code, code)
	default:
		return fmt.Sprintf("Waiting on you: a duty bot is unavailable. Check %s. (%s, only you can do this)", code, code)
	}
}

func nextRunningDutyBot(q *Request, duties []problemDuty, projectID, excludeBotID string) string {
	active := make([]problemDuty, 0, len(duties))
	for _, d := range duties {
		if d.paused || d.bot == excludeBotID {
			continue
		}
		if q.app != nil {
			p := q.peopleSnapshot().person(d.director)
			if p == nil || isViewer(p) || (d.project != "" && !mayAccessProjectID(p, d.project)) || (projectID != "" && !mayAccessProjectID(p, projectID)) {
				continue
			}
		}
		active = append(active, d)
	}
	if projectProblemDuty(duties, projectID) != "" {
		return projectProblemDuty(active, projectID)
	}
	for _, d := range active {
		if d.system {
			return d.bot
		}
	}
	return ""
}

func dbProblemFromAddressee(p db.ProblemsBotAddresseesRow) db.Problem {
	return db.Problem{
		ID: p.ID, Seq: p.Seq, Cause: p.Cause, Source: p.Source, Rule: p.Rule, ProjectID: p.ProjectID,
		Text: p.Text, Data: p.Data, State: p.State, Phase: p.Phase, OwnerBotID: p.OwnerBotID,
		Note: p.Note, Work: p.Work, QuestionID: p.QuestionID, Count: p.Count, Misses: p.Misses,
		OpenedAt: p.OpenedAt, SeenAt: p.SeenAt, PhaseAt: p.PhaseAt, ClosedAt: p.ClosedAt,
		CloseReason: p.CloseReason, Reopened: p.Reopened, WokenAt: p.WokenAt, WakeReason: p.WakeReason,
		QuietWakes: p.QuietWakes, StallSince: p.StallSince, StallStage: p.StallStage,
		StallDeadline: p.StallDeadline, StallPassID: p.StallPassID, Severity: p.Severity,
		SnoozedUntil: p.SnoozedUntil, TombstonedAt: p.TombstonedAt,
	}
}

func formatRecoveryBlockedNote(botName string, actions []contract.ProblemRecoveryAction) string {
	parts := make([]string, 0, len(actions))
	for _, a := range actions {
		reason := strings.TrimSpace(deref(a.Reason))
		if reason != "" {
			parts = append(parts, fmt.Sprintf("%s (%s: %s)", a.Action, a.Status, reason))
		} else {
			parts = append(parts, fmt.Sprintf("%s (%s)", a.Action, a.Status))
		}
	}
	return fmt.Sprintf("Owner %s is paused and every recovery action is blocked or needs evidence: %s", botName, strings.Join(parts, "; "))
}

func formatReaderUnavailableText(causeKey string, g *readerUnavailableGroup) string {
	bots := strings.Join(g.bots, ", ")
	if bots == "" {
		bots = "bot"
	}
	var counts []string
	if n := len(g.problemCodes); n > 0 {
		counts = append(counts, fmt.Sprintf("%d %s (%s)", n, pluralWord(n, "Problem", "Problems"), previewCodes(g.problemCodes, 6)))
	}
	if n := len(g.questionCodes); n > 0 {
		counts = append(counts, fmt.Sprintf("%d %s (%s)", n, pluralWord(n, "question", "questions"), previewCodes(g.questionCodes, 6)))
	}
	items := strings.Join(counts, " and ")
	switch causeKey {
	case "paused":
		return fmt.Sprintf("Waiting on you: %s paused with no running fallback duty. %s need attention. Resume the bot or act on the items.", bots, items)
	case "stopped":
		return fmt.Sprintf("Waiting on you: %s stopped with no running fallback duty. %s need attention.", bots, items)
	case "silent":
		return fmt.Sprintf("Waiting on you: %s took no recorded action within the escalation window. %s need attention.", bots, items)
	case "recovery-blocked":
		summary := strings.Join(g.details, " | ")
		return fmt.Sprintf("Waiting on you: task recovery blocked while %s is paused (%s). %s", bots, items, cutRunes(summary, 600))
	default:
		return fmt.Sprintf("Waiting on you: %s unavailable (%s).", bots, items)
	}
}

func previewCodes(codes []string, limit int) string {
	if len(codes) <= limit {
		return strings.Join(codes, ", ")
	}
	return fmt.Sprintf("%s +%d more", strings.Join(codes[:limit], ", "), len(codes)-limit)
}

func pluralWord(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// isBotResumableByCaller checks whether botID is paused (not tombstoned) and the caller may direct it.
func isBotResumableByCaller(q *Request, botID string) bool {
	b, err := readBotFull(q, botID)
	if errors.Is(err, errNotFound) || errors.Is(err, pgx.ErrNoRows) || err != nil {
		return false
	}
	return b.Paused && botDirects(q, b.BotRecord) == nil
}
