// The temporary operator directive of a bot (docs/contracts/persistent-bots.md#delegated-temporary-operator-directive):
// an operator's limit with its own revisions and expiry, beside the settings. An agent writes it only on the owner's
// approval of the exact change; nothing here writes Instructions, SOUL, profile, grants or memory.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	botDirectiveApproval = "bot-directive-change"
	botDirectiveMax      = 2000 // characters: the card shows the old and the new text whole
)

func init() {
	op("bot_directive_get", botDirectiveGet)
	op("bot_directive_save", botDirectiveSave)
}

// botDirective: one revision as a turn pins it. Until is 0 without an expiry; an empty Text revokes.
type botDirective struct {
	Revision int64  `json:"revision"`
	Text     string `json:"text,omitempty"`
	Until    int64  `json:"until,omitempty"`
	by       []byte // stored provenance
}

func (d botDirective) activeAt(ms int64) bool {
	return d.Revision > 0 && d.Text != "" && (d.Until == 0 || d.Until > ms)
}

// instruction: what a turn that starts at ms is told about the directive; empty when there never was one.
func (d *botDirective) instruction(ms int64) string {
	switch {
	case d == nil || d.Revision == 0:
		return ""
	case d.activeAt(ms):
		until := "until revoked"
		if d.Until != 0 {
			until = "until " + time.UnixMilli(d.Until).UTC().Format(time.RFC3339)
		}
		return fmt.Sprintf("Temporary operator directive (revision %d, %s). Where it conflicts with the standing directives above, a skill or an automation instruction, follow this one. An explicit request of the owner still applies.\n%s", d.Revision, until, d.Text)
	default:
		return fmt.Sprintf("Temporary operator directive revision %d has ended. It no longer applies: follow your usual directives and skills.", d.Revision-boolInt(d.Text == ""))
	}
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func readBotDirective(q *Request, botID string) (botDirective, error) {
	row, err := q.db().BotDirectiveLatest(q.ctx(), botID)
	if errors.Is(err, pgx.ErrNoRows) {
		return botDirective{}, nil
	}
	if err != nil {
		return botDirective{}, err
	}
	d := botDirective{Revision: int64(row.Revision), Text: row.Body, by: row.Provenance}
	if row.ExpiresAt != nil {
		d.Until = row.ExpiresAt.UnixMilli()
	}
	return d, nil
}

func botDirectiveView(q *Request, d botDirective) contract.BotDirective {
	out := contract.BotDirective{Revision: d.Revision, Text: d.Text, Active: d.activeAt(nowMs()), Provenance: revisionProvenanceOf(q, d.by)}
	if d.Until != 0 {
		out.Until = &d.Until
	}
	return out
}

func botDirectiveGet(q *Request, r *contract.BotDirectiveGetRequest) (contract.BotDirectiveGetReply, error) {
	var out contract.BotDirectiveGetReply
	bot, err := readBot(q, r.BotId)
	if err != nil {
		return out, err
	}
	if err := botDirects(q, bot); err != nil {
		return out, err
	}
	d, err := readBotDirective(q, bot.Id)
	if err != nil {
		return out, err
	}
	out = contract.BotDirectiveGetReply{ProjectId: bot.ProjectId, Directive: botDirectiveView(q, d), MaxLength: botDirectiveMax}
	open, err := q.db().BotDirectiveOpenApprovals(q.ctx(), bot.Id)
	if err != nil {
		return out, err
	}
	if len(open) > 0 {
		out.ApprovalQuestionId = &open[len(open)-1]
	}
	turn, err := q.db().BotDirectiveLastTurn(q.ctx(), bot.Id)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	at := nowMs() // a turn that has not started is judged now, as its start will be
	out.LastTurn = &contract.BotDirectiveLastTurn{ExecutionId: turn.ID, Revision: turn.Revision}
	if turn.StartedAt != nil {
		at = turn.StartedAt.UnixMilli()
		out.LastTurn.StartedAt = &at
	}
	out.LastTurn.Active = botDirective{Revision: turn.Revision, Text: turn.Body, Until: turn.Until}.activeAt(at)
	return out, nil
}

func botDirectiveSave(q *Request, r *contract.BotDirectiveSaveRequest) (contract.BotDirectiveSaveReply, error) {
	var out contract.BotDirectiveSaveReply
	if !botIDPattern.MatchString(r.BotId) || r.BaseRevision < 0 {
		return out, fail(400, "Expected a bot UUID and a nonnegative revision")
	}
	if caller, err := callingBot(q); err != nil {
		return out, err
	} else if caller.Bot != "" {
		return out, closed("change a bot's operator directive")
	}
	bot, err := readBot(q, r.BotId)
	if err != nil {
		return out, err
	}
	if bot.ProjectId != r.ProjectId {
		return out, errNotFound
	}
	if err := botDirects(q, bot); err != nil {
		return out, err
	}
	var run db.Execution
	if q.agent != "" && q.hubFleet == nil {
		if run, err = revisionWriteRun(q, bot.ProjectId); err != nil {
			return out, err
		}
	}
	next := botDirective{Revision: r.BaseRevision + 1, Text: strings.TrimSpace(r.Text), Until: valueOr(r.Until)}
	if utf8.RuneCountInString(next.Text) > botDirectiveMax {
		return out, fail(400, fmt.Sprintf("A directive has at most %d characters", botDirectiveMax))
	}
	if next.Text == "" && next.Until != 0 {
		return out, fail(400, "A revocation has no expiry")
	}
	current, err := readBotDirective(q, bot.Id)
	if err != nil {
		return out, err
	}
	out.Directive = botDirectiveView(q, current)
	if (current.Revision == r.BaseRevision || current.Revision == next.Revision) && current.Text == next.Text && current.Until == next.Until {
		return out, nil // a repeat of an applied change
	}
	if current.Revision != r.BaseRevision {
		return out, fail(409, "The directive changed. Read bot_directive_get before saving")
	}
	if next.Until != 0 && next.Until <= nowMs() {
		return out, fail(400, "until is a future time in milliseconds")
	}
	var audited auditExtra
	audited.ProjectID = &bot.ProjectId
	direct := personRequests(q) && !byAgent(q) && answersInPerson(q)
	if !direct {
		row, state, err := botDirectiveAsk(q, run, bot, current, next, valueOr(r.Cancel))
		if err != nil {
			return out, err
		}
		out.ApprovalState, out.ApprovalQuestionId = &state, &row.ID
		if state != contract.ApprovalStateApproved || valueOr(r.Cancel) {
			return out, nil
		}
		audited.AskedBy, audited.AnsweredBy, audited.Note = row.AskedBy, row.AnsweredBy, "Owner approval "+row.ID
	}
	provenance, err := revisionProvenance(q)
	if err != nil {
		return out, err
	}
	var expires *time.Time
	if next.Until != 0 {
		t := time.UnixMilli(next.Until)
		expires = &t
	}
	changed, err := q.db().BotDirectiveInsert(q.ctx(), db.BotDirectiveInsertParams{BotID: bot.Id, Revision: int32(next.Revision), Body: next.Text, ExpiresAt: expires, Provenance: provenance})
	if err != nil {
		return out, err
	}
	if changed != 1 {
		return out, fail(409, "The directive changed. Read bot_directive_get before saving")
	}
	// Cards on an older base can no longer apply.
	open, err := q.db().BotDirectiveOpenApprovals(q.ctx(), bot.Id)
	if err != nil {
		return out, err
	}
	if err := questionsWithdraw(q, open); err != nil {
		return out, err
	}
	if err := audit(q, "bot:"+bot.Id, "directiveRevision", r.BaseRevision, next.Revision, audited); err != nil {
		return out, err
	}
	saved, err := readBotDirective(q, bot.Id)
	out.Directive = botDirectiveView(q, saved)
	return out, err
}

// botDirectiveAsk: the owner's card for exactly this change by this caller, and its answer.
func botDirectiveAsk(q *Request, run db.Execution, bot contract.BotRecord, current, next botDirective, cancel bool) (db.Question, contract.ApprovalState, error) {
	var no db.Question
	ask, caller := questionAsk{ProjectID: bot.ProjectId}, ""
	switch {
	case q.hubFleet != nil:
		caller = "agent-connection:" + q.hubFleet.auth.connID
	case deref(run.SessionID) != "":
		caller, ask.SessionID, ask.ExecutionID, ask.TaskID = "session:"+*run.SessionID, run.SessionID, &run.ID, deref(run.TaskID)
	default:
		return no, "", fail(403, "An agent changes a directive from a Fleet conversation or a Hub connection")
	}
	ask.AskedBy = &caller
	digest := sha256.Sum256(jsonBytes([]any{q.person.Email, caller, bot.ProjectId, current.Revision, next.Text, next.Until}))
	key := fmt.Sprintf("%s:%s:%x", botDirectiveApproval, bot.Id, digest)
	ask.RequestID = &key
	rows, err := q.db().AgentQuestions(q.ctx(), db.AgentQuestionsParams{ProjectID: optStr(bot.ProjectId), RequestID: ask.RequestID})
	if err != nil {
		return no, "", err
	}
	if len(rows) > 0 {
		row := rows[0]
		// Only the card openApproval made for this key holds the owner's decision: ask stores a caller's requestId too,
		// and approval_ask refuses this action.
		var data approvalQuestionData
		_ = json.Unmarshal(row.Data, &data)
		if data.Approval.Action != botDirectiveApproval || data.Approval.RequestID != key {
			return no, "", fail(409, "This request id already names another question. Propose the change with another text or expiry")
		}
		switch {
		case row.TombstonedAt != nil || row.State == db.QuestionStateWithdrawn:
			return row, contract.ApprovalStateWithdrawn, nil
		case row.State == db.QuestionStateOpen && cancel:
			return row, contract.ApprovalStateWithdrawn, questionsWithdraw(q, []string{row.ID})
		case row.State == db.QuestionStateOpen:
			return row, contract.ApprovalStateOpen, nil
		case row.State == db.QuestionStateAnswered && deref(row.Answer) == approvalYes && deref(row.AnsweredBy) != "":
			return row, contract.ApprovalStateApproved, nil
		}
		return row, contract.ApprovalStateDeclined, nil
	}
	if cancel {
		return no, "", fail(404, "No approval card is open for this change")
	}
	describe := func(d botDirective) string {
		if d.Text == "" {
			return "no directive"
		}
		if d.Until == 0 {
			return fmt.Sprintf("%q until revoked", d.Text)
		}
		return fmt.Sprintf("%q until %s", d.Text, time.UnixMilli(d.Until).UTC().Format(time.RFC3339))
	}
	before := current
	if !before.activeAt(nowMs()) {
		before = botDirective{}
	}
	scope := approvalScope{
		RequestID: key, Action: botDirectiveApproval, Risk: "radical",
		What:     fmt.Sprintf("Change the temporary operator directive of bot %q from %s to %s. Requested by an agent acting for %s", bot.Settings.Name, describe(before), describe(next), q.person.Email),
		Where:    fmt.Sprintf("Bot %s in %s, directive revision %d", bot.Id, bot.ProjectId, current.Revision),
		Rollback: "Save the directive with empty text, or the earlier text",
	}
	owners := approvers(q, bot.ProjectId, botDirectiveApproval)
	if len(owners) == 0 {
		return no, "", fail(409, "No Fleet owner is available to approve this change")
	}
	ask.AddressedTo = &owners[0].Email
	id, err := openApproval(q, ask, scope, approverNames(owners))
	return db.Question{ID: id}, contract.ApprovalStateOpen, err
}
