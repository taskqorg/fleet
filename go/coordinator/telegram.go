// The Telegram channel (docs/designs/fleet-telegram.md): people talk to Fleet sessions from Telegram through the
// telegram connection, whose bot token only fleet-gateway holds. Three work kit queues and one poll:
//
//   - telegram-poll (everyWake): long-polls getUpdates and commits every update into telegram_update before the next
//     poll's offset confirms it to Telegram, so a restart neither loses nor repeats an update (pilotq L15, L16).
//   - telegram-intake: routes one update. A linked person's message goes verbatim to one Fleet session as sent by that
//     person with source telegram: the person's home conversation in a private chat, a room's work item in a group
//     (the conductor, telegramConduct). Anyone not linked gets no reply and an audit row.
//   - telegram-reply: waits for the run a delivered message started and puts its final reply into the outbox.
//   - telegram-send: sends the outbox, one item at a time per chat, in order; a send whose outcome is unknown is never
//     repeated (pilotq L11).
//
// Only replies, questions and Fleet's own short notices reach the chat; tool output, heartbeats and progress stay in
// Fleet (FLT-32).
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
)

const telegramConn = "telegram"

// telegramLongPoll: how long one getUpdates waits for an update (below the gateway's 30 s request timeout).
const telegramLongPoll = 20 * time.Second
const telegramPollEvery = 2 * time.Second
const telegramPollLimit = 100

// telegramPollStage limits shared preparation timings to the existing poll pass.
func telegramPollStage(ctx context.Context, stage string) (context.Context, *obs.Span) {
	if parent := obs.From(ctx); parent != nil && parent.Name == "pass.telegram-poll" {
		return obs.Start(ctx, "telegram.poll."+stage, obs.KindInternal)
	}
	return ctx, nil
}

// telegramSendAttempts: tries of one outbox item that fails before Telegram (gateway, key, tool) before it fails for
// good, so it does not hold the chat's later items (head-of-line, owner-tester 2026-11-25).
const telegramSendAttempts = 8

// telegramFollowUp: how long after a person's message their next one counts as its follow-up.
const telegramFollowUp = 5 * time.Minute

// backReference: words that point back at the last answer ("these", "them", "этих", "его"). Words common in any
// question ("it", "there", "там") are left out: they would glue a new question to the last work.
var backReference = regexp.MustCompile(`(^|[^\pL])(эт(от|а|о|и|их|им|ими|ого|ой|ом|у)|он[аи]|его|её|их|ему|ним|нему|them|these|those|that one|this one)([^\pL]|$)`)

// newWorkCue: words that say a message starts different work, so it never counts as a follow-up.
// forceNewWork: an explicit "new task" prefix; the message always opens new work.
var forceNewWork = regexp.MustCompile(`(?i)^\s*(нов(ая|ое) (задача|дело|вопрос)|друг(ой|ая) (вопрос|задача)|new (task|question|topic)|another (task|question))\s*[:.,—-]*\s*`)

var newWorkCue = regexp.MustCompile(`^\s*(нов(ая|ое|ый)|друг(ой|ая|ое)|отдельн|ещё одн|еще одн|new\b|another\b|separate|different)`)

// telegramChunk: Telegram's text limit is 4096 characters; the HTML form of a reply longer than this goes out in parts.
const telegramChunk = 4000

func init() {
	op("telegram_status", telegramStatus)
	op("telegram_link_code", telegramLinkCode)
	op("telegram_person_set", telegramPersonSet)
	op("telegram_people", telegramPeople)
	op("telegram_rooms", telegramRooms)
	op("telegram_room_set", telegramRoomSet)
	op("telegram_work_close", telegramWorkClose)
	kitRegister(&kitQueue{Name: "telegram-intake", Period: time.Second, Limit: 8, Due: telegramIntakeDue, Step: telegramIntakeStep,
		Retry: kitRetry{Table: "telegram_update", Key: "id", Guard: `telegram_update.attempts=$5::int`, Class: func(error) string { return "telegram_intake_failed" }}})
	kitRegister(&kitQueue{Name: "telegram-reply", Period: time.Second, Limit: 16, Workers: 4, Due: telegramReplyDue, Step: telegramReplyStep,
		Retry: kitRetry{Table: "telegram_turn", Key: "id", Guard: `telegram_turn.attempts=$5::int`, Class: func(error) string { return "telegram_reply_failed" }}})
	kitRegister(&kitQueue{Name: "telegram-send", Period: time.Second, Limit: 16, Workers: 4, Due: telegramSendDue, Step: telegramSendStep,
		Retry: kitRetry{Table: "telegram_outbox", Key: "id", Guard: `telegram_outbox.attempts=$5::int`, Class: func(error) string { return "telegram_send_failed" }}})
	onStart(func(ctx context.Context, a *App) {
		everyWake(ctx, "telegram-poll", telegramPollEvery, nil, true, func(ctx context.Context, _ bool) error { return telegramPoll(ctx, a) })
		// A healthy poll waits up to telegramLongPoll for updates before it completes, so the absence rule (rules.go,
		// rulePassMisses periods) measures it against the wait plus the long poll, not the 2 s wait alone (a
		// healthy poller opened Q-ALL-1368).
		passIntervals.Store("telegram-poll", telegramPollEvery+telegramLongPoll)
	})
}

// --- Telegram wire shapes (only the fields Fleet reads) ---

type tgUser struct {
	ID           int64  `json:"id"`
	IsBot        bool   `json:"is_bot"`
	FirstName    string `json:"first_name"`
	Username     string `json:"username"`
	LanguageCode string `json:"language_code"`
	ReadsGroups  bool   `json:"can_read_all_group_messages"` // getMe only: the bot's privacy mode is off
}

type tgChat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

type tgMessage struct {
	MessageID       int64      `json:"message_id"`
	Date            int64      `json:"date"`
	EditDate        int64      `json:"edit_date"`
	MessageThreadID int64      `json:"message_thread_id"`
	IsTopicMessage  bool       `json:"is_topic_message"`
	From            *tgUser    `json:"from"`
	Chat            tgChat     `json:"chat"`
	Text            string     `json:"text"`
	Caption         string     `json:"caption"`
	ReplyToMessage  *tgMessage `json:"reply_to_message"`
	Photo           []tgFile   `json:"photo"`
	Document        *tgFile    `json:"document"`
	Voice           *tgFile    `json:"voice"`
	Video           *tgFile    `json:"video"`
	Audio           *tgFile    `json:"audio"`
	LivePhoto       *tgFile    `json:"live_photo"`
	MediaGroup      string     `json:"media_group_id"`
	media           []tgInboundFile
	ForumTopicNew   *struct {
		Name string `json:"name"`
	} `json:"forum_topic_created"`
}

type tgCallback struct {
	ID      string     `json:"id"`
	From    tgUser     `json:"from"`
	Message *tgMessage `json:"message"`
	Data    string     `json:"data"`
}

type tgUpdate struct {
	UpdateID      int64       `json:"update_id"`
	Message       *tgMessage  `json:"message"`
	EditedMessage *tgMessage  `json:"edited_message"`
	CallbackQuery *tgCallback `json:"callback_query"`
}

// thread: the forum topic a message is in; 0 outside topics (a private chat, a plain group, General).
func (m *tgMessage) thread() int64 {
	if m.IsTopicMessage {
		return m.MessageThreadID
	}
	return 0
}

func telegramRoomID(chat, thread int64) string {
	return strconv.FormatInt(chat, 10) + ":" + strconv.FormatInt(thread, 10)
}

// telegramCurrent: a room's current conversation, its most recent open work item (nil: none). A private chat is a
// room with one person (chat id = their user id), so its ongoing chat is this too (conversation model step 5).
func telegramCurrent(q *Request, roomID string) (*db.TelegramWork, error) {
	w, err := q.db().TelegramRoomCurrent(q.ctx(), roomID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// telegramHome: the conversation of the person's private chat (the contracts' homeSessionId), nil without one.
func telegramHome(q *Request, tp db.TelegramPerson) (*string, error) {
	w, err := telegramCurrent(q, telegramRoomID(tp.TelegramUserID, 0))
	if w == nil || err != nil {
		return nil, err
	}
	return &w.SessionID, nil
}

// --- health of the poll (in memory: one coordinator polls; telegram_status reads it) ---

var telegramHealth struct {
	sync.Mutex
	polledAt           int64
	albumPolledThrough time.Time
	pollError          string
	botID              int64
	botKey             string
	menuKeySet         string
	botUsername        string
	readsGroups        bool
	menuSet            bool // the command menu is set (telegramMenu), once per start
	menuRevision       uint64
	menuRetryAt        time.Time                       // next attempt to set it
	conductor          *contract.TelegramConductorCall // the last model call
}

func telegramNote(err string) {
	telegramHealth.Lock()
	telegramHealth.polledAt, telegramHealth.pollError = nowMs(), err
	telegramHealth.Unlock()
}

// telegramCall: one call of the telegram connection as the coordinator. A variable so tests answer without a gateway.
var telegramCall = func(ctx context.Context, a *App, tool string, args any) contract.CallLine {
	token, release, err := readTokenFor(ctx, a, telegramConn, "")
	if err != nil {
		return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("no-token")}
	}
	defer release()
	t, ok := gatewayProviders[telegramConn].Tools[tool]
	return gatewayCall(ctx, token, telegramConn, tool, args, ok && t.Idempotent)
}

// telegramReady: the gateway is configured and the telegram connection takes calls. A variable so tests switch it.
var telegramReady = func(ctx context.Context, a *App) (bool, error) {
	if gatewayURL() == "" {
		return false, nil
	}
	ok := false
	err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		ok, err = q.db().ConnTakesCalls(q.ctx(), telegramConn)
		return err
	})
	return ok, err
}

// telegramPollBinding observes the database side of Telegram's gateway binding.
var telegramPollBinding = func(ctx context.Context, a *App) (db.TelegramPollBindingRow, error) {
	var binding db.TelegramPollBindingRow
	if gatewayURL() == "" {
		return binding, nil
	}
	err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		binding, err = q.db().TelegramPollBinding(q.ctx())
		return err
	})
	return binding, err
}

// tgReply: Telegram's answer envelope.
type tgReply struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func tgParse(line contract.CallLine) (tgReply, error) {
	var r tgReply
	if len(line.Output) > 0 {
		_ = json.Unmarshal(line.Output, &r)
	}
	if line.Outcome == contract.CallOutcomeOk && r.OK {
		return r, nil
	}
	cause := deref(line.ErrorCode)
	if r.Description != "" {
		cause += ": " + r.Description
	}
	if cause == "" {
		cause = string(line.Outcome)
	}
	return r, errors.New("telegram: " + cause)
}

// telegramPoll: one long poll. The offset confirms every update the journal already holds; the new ones are committed
// before the next poll confirms them.
func telegramPoll(ctx context.Context, a *App) error {
	_, readiness := telegramPollStage(ctx, "readiness")
	binding, err := telegramPollBinding(ctx, a)
	readiness.End(err)
	if err != nil || !binding.Ready {
		return err
	}
	telegramHealth.Lock()
	bot := tgMenuBot{id: telegramHealth.botID, key: telegramHealth.botKey}
	bindingChanged := telegramHealth.menuKeySet != binding.KeySet
	telegramHealth.Unlock()
	identityOK := true
	if bot.id == 0 || bindingChanged || (binding.Fingerprint != "" && bot.key != "" && bot.key != binding.Fingerprint) {
		line := telegramCall(ctx, a, "get_me", struct{}{})
		r, err := tgParse(line)
		if err != nil {
			if bot.id == 0 {
				telegramNote(err.Error())
				return nil
			}
			// A failed refresh leaves menu identity uncertain. Keep polling
			// and retry the identity check on the next pass.
			identityOK = false
		} else {
			var me tgUser
			_ = json.Unmarshal(r.Result, &me)
			telegramHealth.Lock()
			bot = tgMenuBot{id: me.ID, key: deref(line.KeyFingerprint)}
			telegramHealth.botID, telegramHealth.botKey = bot.id, bot.key
			telegramHealth.botUsername, telegramHealth.readsGroups = me.Username, me.ReadsGroups
			telegramHealth.menuSet = false
			telegramHealth.menuKeySet = binding.KeySet
			telegramHealth.Unlock()
		}
	}
	// A rotating snapshot, multiple active keys, or an older gateway can leave
	// the bot for subsequent calls uncertain. Use ordinary menu eligibility.
	menuBot := bot
	if !identityOK || binding.Fingerprint == "" || binding.Fingerprint != bot.key {
		menuBot = tgMenuBot{}
	}
	if err := telegramMenuRecover(ctx, a, menuBot.id); err != nil {
		slog.Warn("telegram: could not recover command menu availability")
		identityOK = false
	}
	telegramHealth.Lock()
	menu, retryAt, revision := telegramHealth.menuSet, telegramHealth.menuRetryAt, telegramHealth.menuRevision
	telegramHealth.Unlock()
	if identityOK && !menu && !time.Now().Before(retryAt) {
		// The menu follows the registry of this build; a refusal is logged and tried again later, never stopping intake.
		err := telegramMenu(ctx, a, menuBot)
		if err != nil {
			slog.Warn("telegram command menu not set", "err", err.Error())
		}
		telegramHealth.Lock()
		var retryAt time.Time
		if err != nil {
			retryAt = time.Now().Add(10 * time.Minute)
			if due := providerPollRetryAt(err); !due.IsZero() && due.Before(retryAt) {
				retryAt = due
			}
		}
		if err != nil || telegramHealth.menuRevision == revision {
			telegramHealth.menuRetryAt = retryAt
		}
		if telegramHealth.menuRevision == revision {
			telegramHealth.menuSet = err == nil
		}
		telegramHealth.Unlock()
	}
	var offset int64
	var albumWaiting bool
	_, observation := telegramPollStage(ctx, "offset-read")
	err = a.store.Read(ctx, nil, func(q *Request) (err error) {
		offset, err = q.db().TelegramUpdateNext(q.ctx())
		if err != nil {
			return err
		}
		albumWaiting, err = q.db().TelegramAlbumWaiting(q.ctx())
		return err
	})
	observation.End(err)
	if err != nil {
		return err
	}
	timeout := telegramLongPoll
	if albumWaiting {
		timeout = telegramPollEvery
	}
	args := tgArgs{Limit: telegramPollLimit, Timeout: ptr(int64(timeout / time.Second)), AllowedUpdates: []string{"message", "edited_message", "callback_query"}}
	if offset > 0 {
		args.Offset = &offset
	}
	// Keep the credential that Telegram polling already uses through receipt and callback feedback.
	token, release, err := readTokenFor(ctx, a, telegramConn, "")
	if err != nil {
		telegramNote("telegram: no-token")
		return nil
	}
	defer release()
	pollStarted := time.Now()
	line := gatewayCall(ctx, token, telegramConn, "get_updates", args, true)
	r, err := tgParse(line)
	receivedAt := time.Now()
	if err != nil {
		telegramNote(err.Error())
		return nil
	}
	telegramNote("")
	if key := deref(line.KeyFingerprint); binding.Fingerprint != "" && key != "" && key != bot.key {
		// The replying gateway switched since getMe or has begun proving its key.
		// Read the identity again before the next menu pass.
		telegramHealth.Lock()
		telegramHealth.menuKeySet = ""
		telegramHealth.Unlock()
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(r.Result, &raws); err != nil {
		return nil
	}
	if len(raws) == 0 {
		telegramAlbumPollComplete(pollStarted)
		return nil
	}
	if !a.updateDrain.Enter(false) {
		return nil // Telegram retains these updates until the next committed offset.
	}
	defer a.updateDrain.Leave()
	var observedBot int64
	if menuBot.key != "" && menuBot.key == deref(line.KeyFingerprint) {
		observedBot = menuBot.id
	}
	if err := telegramRecordUpdates(ctx, a, observedBot, receivedAt, raws, func(ctx context.Context, args tgArgs) contract.CallLine {
		return gatewayCall(ctx, token, telegramConn, "answer_callback_query", args, true)
	}); err != nil {
		return err
	}
	if len(raws) < telegramPollLimit {
		telegramAlbumPollComplete(pollStarted)
	}
	return nil
}

func telegramRecordUpdates(ctx context.Context, a *App, botID int64, receivedAt time.Time, raws []json.RawMessage, acknowledge func(context.Context, tgArgs) contract.CallLine) error {
	type tap struct {
		id string
		cb *tgCallback
	}
	var taps []tap
	err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		taps = taps[:0] // a transaction retry rebuilds the list from the committed inserts
		for _, raw := range raws {
			var u tgUpdate
			if json.Unmarshal(raw, &u) != nil {
				continue
			}
			p := db.TelegramUpdateAddParams{ID: "tg:" + strconv.FormatInt(u.UpdateID, 10), UpdateID: u.UpdateID, Payload: raw}
			m := firstMessage(&u)
			if m != nil {
				p.ChatID, p.MessageID = &m.Chat.ID, &m.MessageID
				if m.From != nil {
					p.FromID = &m.From.ID
				}
				if date := max(m.Date, m.EditDate); botID != 0 && m.Chat.ID != 0 && date > 0 {
					// Telegram timestamps are precise to one second. Retain
					// evidence through the end of the reported second.
					before := time.Unix(date, 0).Add(time.Second)
					p.MenuBotID, p.MenuEvidenceBefore = &botID, &before
				}
			} else if u.CallbackQuery != nil {
				p.FromID = &u.CallbackQuery.From.ID
			}
			added, err := q.db().TelegramUpdateAdd(q.ctx(), p)
			if err != nil {
				return err
			}
			if added == 0 {
				continue
			}
			if telegramPrivateCallback(u.CallbackQuery) {
				taps = append(taps, tap{p.ID, u.CallbackQuery})
			}
		}
		return kitNotify(q, "telegram-intake")
	})
	if err != nil {
		return err
	}
	// The intake worker can start now. Neither its authorization nor its write is part of the acknowledgment.
	for _, tap := range taps {
		ackCtx, span := obs.StartAt(ctx, "telegram.private-callback-ack", obs.KindCheck, receivedAt)
		reply, ackErr := tgParse(acknowledge(ackCtx, tgArgs{CallbackQueryID: tap.cb.ID}))
		if ackErr == nil && string(reply.Result) != "true" {
			ackErr = errors.New("telegram: callback acknowledgment missing")
		}
		span.End(ackErr)
		err = a.store.Write(ctx, nil, nil, func(q *Request) error {
			p := telegramCallbackOutbox(tap.id, tap.cb)
			if ackErr != nil {
				return telegramOutbox(q, p)
			}
			if err := q.db().TelegramOutboxAdd(q.ctx(), p); err != nil {
				return err
			}
			return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: p.ID, State: "sent"})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func telegramPrivateCallback(cb *tgCallback) bool {
	return cb != nil && cb.ID != "" && (strings.HasPrefix(cb.Data, "qp:") || strings.HasPrefix(cb.Data, "qf:"))
}

func telegramCallbackOutbox(updateID string, cb *tgCallback) db.TelegramOutboxAddParams {
	return db.TelegramOutboxAddParams{ID: "tap:" + updateID, ChatID: chatOf(cb), Kind: "callback",
		Payload: jsonBytes(tgArgs{CallbackQueryID: cb.ID})}
}

func firstMessage(u *tgUpdate) *tgMessage {
	if u.Message != nil {
		return u.Message
	}
	return u.EditedMessage
}

// --- intake ---

func telegramIntakeDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rs, err := q.db().TelegramUpdateDue(q.ctx(), db.TelegramUpdateDueParams{Now: now, Lim: int32(limit)})
	out := make([]*kitClaim, 0, len(rs))
	for _, r := range rs {
		out = append(out, &kitClaim{Key: r.ID, Attempts: int(r.Attempts), Guard: []any{r.Attempts}})
	}
	return out, err
}

// tgDelivered: what a delivery call reports back to its step.
type tgDelivered struct {
	err    error
	workID string
	notice string // a notice key to answer once done (a command's confirmation)
}

// tgDecided: what the conductor's model call reports back to its step.
type tgDecided struct {
	decision conductorDecision
}

// tgTarget: where one message goes: an existing session (work item or home), or a new work item / home conversation.
type tgTarget struct {
	SessionID string
	WorkID    string
	NewWork   string // the new work item's title
	NewHome   bool
}

// The title of a new work item is derived from the caption, which an album can gain after routing.
func (t tgTarget) sameDestination(other tgTarget) bool {
	if t.NewWork != "" && other.NewWork != "" {
		other.NewWork = t.NewWork
	}
	return t == other
}

func telegramIntakeStep(q *Request, now time.Time, c *kitClaim) error {
	row, err := q.db().TelegramUpdateGet(q.ctx(), c.Key)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.Outcome != "" {
		return nil
	}
	if err != nil {
		return err
	}
	var u tgUpdate
	if err := json.Unmarshal(row.Payload, &u); err != nil {
		return telegramDone(q, row.ID, "unreadable", "")
	}
	if u.CallbackQuery != nil {
		return telegramTap(q, now, c, &row, u.CallbackQuery)
	}
	if u.Message == nil {
		// An edit reaches nobody yet: the session already has the first text (the design keeps edits for FLT-36).
		return telegramDone(q, row.ID, "edited", "")
	}
	m := u.Message
	if m.From == nil || m.From.IsBot {
		return telegramDone(q, row.ID, "ignored", "")
	}
	if code, ok := strings.CutPrefix(strings.TrimSpace(m.Text), "/start "); ok && c.Result == nil {
		return telegramStart(q, &row, m, strings.TrimSpace(code))
	}
	tp, err := q.db().TelegramPersonByUser(q.ctx(), m.From.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Ignored: no reply, no session, no question (owner's rule, 2026-11-25). The journal keeps the outcome for the
		// channel's health and telegram_people.unknown, nothing else.
		return telegramDone(q, row.ID, "unknown-sender", "")
	}
	if err != nil {
		return err
	}
	p := q.app.peopleSnapshot().person(tp.Email)
	if p == nil {
		return telegramDone(q, row.ID, "no-person", "")
	}
	room, err := telegramRoomUpsert(q, db.TelegramRoomUpsertParams{ID: telegramRoomID(m.Chat.ID, m.thread()), ChatID: m.Chat.ID,
		ThreadID: m.thread(), Kind: m.Chat.Type, Title: roomTitle(m), ChatTitle: m.Chat.Title})
	if err != nil {
		return err
	}
	if m.hasMedia() {
		ready, err := telegramInboundMedia(q, now, &row, m)
		if err != nil || !ready {
			return err
		}
	}
	switch res := c.Result.(type) {
	case tgDelivered:
		if m.hasMedia() && telegramMediaRetry(res.err, c) {
			return res.err
		}
		if res.err != nil {
			if err := telegramNotice(q, room, m.MessageID, "fail:"+row.ID, tp.Language, "notDelivered", plainError(res.err)); err != nil {
				return err
			}
			return telegramDone(q, row.ID, "failed", "")
		}
		if res.notice != "" {
			if err := telegramNotice(q, room, m.MessageID, "done:"+row.ID, tp.Language, res.notice, ""); err != nil {
				return err
			}
			return telegramDone(q, row.ID, "command", "")
		}
		return telegramDone(q, row.ID, "delivered", res.workID)
	case tgNotifySaved:
		return telegramNotifyResult(q, &row, m, tp.Language, false, res)
	case tgDecided:
		return telegramApply(q, c, &row, room, m, tp, p, res.decision)
	}
	text := messageText(m)
	if text == "" && !m.hasMedia() {
		if err := telegramNotice(q, room, m.MessageID, "nofile:"+row.ID, tp.Language, "filesLater", ""); err != nil {
			return err
		}
		return telegramDone(q, row.ID, "no-text", "")
	}
	// The receipt: the message is committed (pilotq L01).
	if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "seen:" + row.ID, ChatID: m.Chat.ID, ThreadID: m.thread(), Kind: "reaction",
		EditMessageID: &m.MessageID, Payload: jsonBytes([]map[string]string{{"type": "emoji", "emoji": "👀"}})}); err != nil {
		return err
	}
	if m.hasMedia() && len(row.MediaRoute) != 0 {
		var route tgMediaRoute
		if json.Unmarshal(row.MediaRoute, &route) != nil {
			return fail(500, "Telegram media route is unreadable")
		}
		return telegramDeliver(q, c, &row, room, m, tp, p, route.Target)
	}
	// Shortcuts without a model, then answers to a question message, before any routing.
	if !m.hasMedia() {
		if handled, err := telegramCommand(q, now, c, &row, room, m, tp, p, text); err != nil {
			return err
		} else if handled {
			if c.Call != nil {
				return nil // the command acts as the person (/stop); its result comes back to this step
			}
			return telegramDone(q, row.ID, "command", "")
		}
		if r := m.ReplyToMessage; r != nil {
			qm, err := q.db().TelegramQuestionMessage(q.ctx(), db.TelegramQuestionMessageParams{ChatID: m.Chat.ID, TelegramMessageID: &r.MessageID, QuotedEditAt: r.EditDate})
			if err == nil {
				at := tgAnswerAt{private: telegramPrivateCardID(qm.ID), replied: true, chat: m.Chat.ID, thread: m.thread(), message: m.MessageID,
					revision: qm.QuestionVersion, editUnverified: qm.EditUnverified, roomID: room.ID, email: tp.Email}
				if at.revision == "" {
					at.sourceAt = qm.CreatedAt
				}
				telegramAnswer(q, c, p, qm.QuestionID, text, at)
				return nil
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if handled, err := telegramApprovalText(q, c, &row, room, m, tp, p); err != nil || handled {
			return err
		}
	}
	if m.Chat.Type == "private" {
		if !m.hasMedia() && isStatusPing(text) {
			body, err := telegramGlance(q, now, room, tp)
			if err != nil {
				return err
			}
			if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "so:" + row.ID, ChatID: room.ChatID, Kind: "text", ReplyTo: &m.MessageID, Text: body}); err != nil {
				return err
			}
			return telegramDone(q, row.ID, "status", "")
		}
		// The private room's current conversation, as a group room's work item; none (or archived): the message starts one.
		t := tgTarget{NewHome: true}
		if w, err := telegramCurrent(q, room.ID); err != nil {
			return err
		} else if w != nil {
			if s, err := sessionMaybe(q, w.SessionID); err != nil {
				return err
			} else if s != nil && s.ArchivedAt == nil {
				t = tgTarget{SessionID: s.ID, WorkID: w.ID}
			}
		}
		return telegramDeliver(q, c, &row, room, m, tp, p, t)
	}
	return telegramConduct(q, c, &row, room, m, tp, p)
}

// A chat gets one set of member menus, regardless of how many topics Fleet knows.
func telegramGroup(kind string) bool {
	return kind == "group" || kind == "supergroup"
}

func telegramRoomUpsert(q *Request, params db.TelegramRoomUpsertParams) (db.TelegramRoom, error) {
	if telegramGroup(params.Kind) {
		known, err := q.db().TelegramMenuGroupKnown(q.ctx(), params.ChatID)
		if err != nil {
			return db.TelegramRoom{}, err
		}
		if !known {
			afterCommit(q, func() { telegramMenuStale(false) })
		}
	}
	return q.db().TelegramRoomUpsert(q.ctx(), params)
}

func roomTitle(m *tgMessage) string {
	if m.ForumTopicNew != nil {
		return m.ForumTopicNew.Name
	}
	if m.thread() != 0 {
		// A topic's messages point at the topic's creation, which carries its name; the group's title is not the room's.
		if r := m.ReplyToMessage; r != nil && r.ForumTopicNew != nil {
			return r.ForumTopicNew.Name
		}
		return ""
	}
	if m.Chat.Type == "private" {
		return ""
	}
	return m.Chat.Title
}

func messageText(m *tgMessage) string {
	if m.Text != "" {
		return m.Text
	}
	return m.Caption
}

func plainError(err error) string {
	var h *HTTPError
	if errors.As(err, &h) {
		return h.Msg
	}
	return "Fleet could not deliver it"
}

func telegramDone(q *Request, id, outcome, workID string) error {
	var w *string
	if workID != "" {
		w = &workID
	}
	return q.db().TelegramUpdateDone(q.ctx(), db.TelegramUpdateDoneParams{ID: id, Outcome: outcome, WorkID: w})
}

func telegramOutbox(q *Request, p db.TelegramOutboxAddParams) (err error) {
	if stage := telegramWatchStageOf(q, telegramWatchOutbox); stage != nil {
		start := time.Now()
		defer func() { stage.record(start, err) }()
	}
	if err := q.db().TelegramOutboxAdd(q.ctx(), p); err != nil {
		return err
	}
	return kitNotify(q, "telegram-send")
}

// telegramStart: /start <code> links the sender to the person who made the code (telegram_link_code).
func telegramStart(q *Request, row *db.TelegramUpdate, m *tgMessage, code string) error {
	email, err := q.db().TelegramLinkTake(q.ctx(), code)
	if errors.Is(err, pgx.ErrNoRows) {
		return telegramDone(q, row.ID, "unknown-sender", "") // a wrong or used code answers nothing, like any stranger
	}
	if err != nil {
		return err
	}
	if err := q.db().TelegramPersonUnlinkUser(q.ctx(), db.TelegramPersonUnlinkUserParams{TelegramUserID: m.From.ID, Email: email}); err != nil {
		return err
	}
	lang := languageOf(m.From.LanguageCode)
	if err := q.db().TelegramPersonLink(q.ctx(), db.TelegramPersonLinkParams{Email: email, TelegramUserID: m.From.ID, Username: m.From.Username, Language: lang}); err != nil {
		return err
	}
	afterCommit(q, func() { telegramMenuStale(true) })
	if err := audit(q, "telegram-person:"+email, "telegramUserId", nil, m.From.ID, auditExtra{Holder: email, Reason: "linked by /start code"}); err != nil {
		return err
	}
	tp, err := q.db().TelegramPersonGet(q.ctx(), email)
	if err != nil {
		return err
	}
	name := email
	if p := q.app.peopleSnapshot().person(email); p != nil && p.Name != "" {
		name = p.Name
	}
	room := db.TelegramRoom{ChatID: m.Chat.ID, ThreadID: m.thread()}
	if err := telegramNotice(q, room, m.MessageID, "linked:"+row.ID, tp.Language, "linked", name); err != nil {
		return err
	}
	return telegramDone(q, row.ID, "linked", "")
}

// languageOf: Telegram's IETF tag reduced to its language (ru-RU: ru); Fleet's notices know en and ru.
func languageOf(tag string) string {
	l, _, _ := strings.Cut(strings.ToLower(tag), "-")
	return l
}

// telegramDeliver: the message goes verbatim to its target as sent by the person, source telegram, in the person's
// scope (a Call: it runs in its own transaction after this step). A repeat is the same request (requestId tg:<update>),
// so a crash between the call and its record delivers once.
func telegramDeliver(q *Request, c *kitClaim, row *db.TelegramUpdate, room db.TelegramRoom, m *tgMessage, tp db.TelegramPerson, p *Person, t tgTarget) error {
	a, rid := q.app, row.ID
	var route tgMediaRoute
	if m.hasMedia() {
		var err error
		route, err = telegramPinMediaRoute(q, row, room, tp, p, t)
		if err != nil {
			if telegramMediaRetry(err, c) {
				return err
			}
			c.Call = func(context.Context) any { return tgDelivered{err: err} }
			return nil
		}
		t = route.Target
	}
	c.Call = func(ctx context.Context) any {
		var out tgDelivered
		text := messageText(m)
		var attachments []string
		if m.hasMedia() {
			attachments, text, out.err = telegramStageMedia(ctx, a, route, m, text)
			if out.err != nil {
				return out
			}
		}
		pq := scopedRequest(ctx, a, p)
		workID := t.WorkID
		out.err = a.store.Write(ctx, pq, []string{GLOBAL}, func(pq *Request) error {
			if err := refreshRequestAccess(pq); err != nil {
				return err
			}
			if m.hasMedia() {
				valid, err := telegramCheckMediaRoute(pq, room.ID, m.From.ID, route)
				if err != nil {
					return err
				}
				if !valid {
					return fail(403, "The Telegram attachment destination is no longer available")
				}
			}
			if m.MediaGroup != "" {
				members, err := unscoped(pq, func() ([]db.TelegramUpdate, error) {
					return telegramAlbumRows(pq, rid, m)
				})
				if err != nil {
					return err
				}
				if len(members) != len(m.media) {
					return fail(503, "Telegram album has more members to assemble")
				}
			}
			sid, request := t.SessionID, rid
			if t.NewHome || t.NewWork != "" {
				// The first message is sent like every later one, so it too carries source telegram.
				r := contract.SessionStartRequest{RequestId: &rid, Preset: ptr("discuss")}
				project := room.ProjectHint
				if m.hasMedia() {
					project = route.Project
				}
				if project != "" && !t.NewHome {
					r.ProjectId = &project
				}
				pq.body = jsonBytes(r)
				started, err := sessionStart(pq, &r)
				if err != nil {
					return err
				}
				sid = started.SessionId
				// A new work item of a group room starts knowing what was said in the room before (Room history).
				if !t.NewHome {
					if err := roomHistoryHandoff(pq, room, sid, rid); err != nil {
						return err
					}
				}
				if _, err := agentSubmit(pq, &contract.MessageSendRequest{SessionId: &sid, RequestId: &rid, Text: &text, Attachments: attachments}, "telegram", asks(pq, fleetWake)); err != nil {
					return err
				}
				if t.NewHome {
					// The new conversation becomes the private room's current one; an archived one before it is closed.
					if err := pq.db().TelegramRoomCloseWork(pq.ctx(), room.ID); err != nil {
						return err
					}
				}
				workID = "work:" + rid
				if err := pq.db().TelegramWorkAdd(pq.ctx(), db.TelegramWorkAddParams{ID: workID, RoomID: room.ID, SessionID: sid, Title: t.NewWork, CreatedBy: tp.Email}); err != nil {
					return err
				}
				if !t.NewHome {
					// The notice is the work item's status message, edited in place afterwards (telegramWorkStatus). A room
					// whose only work this is gets none: one conversation needs no announcement (owner-tester, 2026-11-25).
					others, err := pq.db().TelegramWorkOpen(pq.ctx(), room.ID)
					if err != nil {
						return err
					}
					if len(others) > 1 {
						if err := telegramOutbox(pq, db.TelegramOutboxAddParams{ID: "notice:newwork:" + rid, ChatID: room.ChatID, ThreadID: room.ThreadID,
							Kind: "text", Text: say(tp.Language, "newWork", t.NewWork), WorkID: &workID, SessionID: &sid,
							Payload: openMarkup(tp.Language, sid)}); err != nil {
							return err
						}
					}
				}
			} else if _, err := agentSubmit(pq, &contract.MessageSendRequest{SessionId: &sid, RequestId: &rid, Text: &text, Attachments: attachments}, "telegram", asks(pq, fleetWake)); err != nil {
				return err
			}
			var work *string
			if workID != "" {
				work = &workID
				if err := pq.db().TelegramWorkTouch(pq.ctx(), workID); err != nil {
					return err
				}
				if err := telegramWorkStatus(pq, workID, rid+":start", tp.Language, say(tp.Language, "statusWorking", whomOf(pq, tp.Email, ""))); err != nil {
					return err
				}
			}
			if err := pq.db().TelegramTurnAdd(pq.ctx(), db.TelegramTurnAddParams{ID: rid, SessionID: sid, RequestID: request, WorkID: work,
				ChatID: m.Chat.ID, ThreadID: m.thread(), MessageID: m.MessageID, Email: tp.Email}); err != nil {
				return err
			}
			if m.hasMedia() {
				// The message, its reply work and the intake receipt commit together.
				if _, err := unscoped(pq, func() (bool, error) {
					if err := telegramDone(pq, rid, "delivered", workID); err != nil || c.Key == rid {
						return true, err
					}
					return true, telegramDone(pq, c.Key, "tap", workID)
				}); err != nil {
					return err
				}
			}
			return kitNotify(pq, "telegram-reply")
		})
		out.workID = workID
		if m.hasMedia() {
			out.err = telegramSafeMediaError(out.err)
		}
		return out
	}
	return nil
}

// --- the conductor (FLT-33): which work item of a group room a message belongs to ---

// conductorDecision: the conductor's answer for one message.
type conductorDecision struct {
	Choice string `json:"choice"` // a work item id, "new", or "ask"
	Title  string `json:"title"`  // the new work item's title
	Status bool   `json:"status"` // the message only asks how the chosen item stands
	err    error
}

// telegramConduct: fast paths first (a reply to a work item's message, a room with no open work); otherwise the
// conductor's model call chooses, and when it is not sure the person chooses with one tap.
func telegramConduct(q *Request, c *kitClaim, row *db.TelegramUpdate, room db.TelegramRoom, m *tgMessage, tp db.TelegramPerson, p *Person) error {
	if r := m.ReplyToMessage; r != nil {
		work := ""
		if o, err := q.db().TelegramOutboxBySent(q.ctx(), db.TelegramOutboxBySentParams{ChatID: m.Chat.ID, TelegramMessageID: &r.MessageID}); err == nil && o.WorkID != nil {
			work = *o.WorkID
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if work == "" {
			if u, err := q.db().TelegramUpdateByMessage(q.ctx(), db.TelegramUpdateByMessageParams{ChatID: &m.Chat.ID, MessageID: &r.MessageID}); err == nil {
				work = deref(u.WorkID)
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if work != "" {
			if w, err := q.db().TelegramWorkGet(q.ctx(), work); err == nil && w.ClosedAt == nil && w.RoomID == room.ID {
				if !m.hasMedia() && isStatusPing(messageText(m)) {
					if err := telegramStatusAnswer(q, time.Now(), row, room, m, tp, &w); err != nil {
						return err
					}
					return telegramDone(q, row.ID, "status", w.ID)
				}
				return telegramDeliver(q, c, row, room, m, tp, p, tgTarget{SessionID: w.SessionID, WorkID: w.ID})
			}
		}
	}
	open, err := telegramOpenForMessage(q, room.ID, m, p)
	if err != nil {
		return err
	}
	if !m.hasMedia() && isStatusPing(messageText(m)) {
		// "So?" is answered from Fleet state without waking any work item (FLT-34).
		if err := telegramStatusAnswer(q, time.Now(), row, room, m, tp, nil); err != nil {
			return err
		}
		return telegramDone(q, row.ID, "status", "")
	}
	// "Новая задача: …", "Другой вопрос: …", "New task: …" is the person's way to say "start fresh": always new work,
	// never the model's choice (owner-tester F24).
	if len(open) == 0 || forceNewWork.MatchString(strings.ToLower(messageText(m))) {
		title := workTitle(forceNewWork.ReplaceAllString(messageText(m), ""))
		if title == "" {
			title = telegramMessageTitle(m, tp.Language)
		}
		return telegramDeliver(q, c, row, room, m, tp, p, tgTarget{NewWork: title})
	}
	// Owner-tester F19: "А какая из этих трёх самая старая?" 30 s after an answer went to an older work item.
	// The author's last work item within the follow-up window. A short message that refers back ("этих", "it") goes
	// there without a model; anything else goes to the model with it as a hint, so a short new question right after
	// an answer can still open new work (owner-tester, 2026-11-25).
	hint := ""
	if low := strings.ToLower(messageText(m)); !newWorkCue.MatchString(low) {
		recent, err := q.db().TelegramAuthorRecentWork(q.ctx(), db.TelegramAuthorRecentWorkParams{ChatID: &m.Chat.ID, FromID: &m.From.ID, RoomID: room.ID,
			Since: pgtype.Timestamptz{Time: time.Now().Add(-telegramFollowUp), Valid: true}, ID: row.ID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		for _, w := range open {
			if err != nil || w.ID != recent.WorkID {
				continue
			}
			if len([]rune(low)) <= 120 && backReference.MatchString(low) {
				return telegramDeliver(q, c, row, room, m, tp, p, tgTarget{SessionID: w.SessionID, WorkID: w.ID})
			}
			hint = fmt.Sprintf("The author's previous message went to %s %s; a follow-up continues it, a question about something else is new work.\n",
				w.ID, sinceWords("en", time.Since(recent.ReceivedAt)))
		}
	}
	if m.hasMedia() {
		if len(open) == 1 {
			return telegramDeliver(q, c, row, room, m, tp, p, tgTarget{SessionID: open[0].SessionID, WorkID: open[0].ID})
		}
		return telegramApply(q, c, row, room, m, tp, p, conductorDecision{Choice: "ask"})
	}
	a, text, author := q.app, messageText(m), tp.Email
	if pp := q.app.peopleSnapshot().person(tp.Email); pp != nil && pp.Name != "" {
		author = pp.Name
	}
	lastReplies := map[string]string{}
	for _, w := range open {
		if r, err := q.db().TelegramWorkLastReply(q.ctx(), &w.ID); err == nil {
			lastReplies[w.ID] = r.Text
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	c.Call = func(ctx context.Context) any {
		return tgDecided{decision: conductorChoose(ctx, a, open, lastReplies, hint, author, text)}
	}
	return nil
}

// telegramApply: the conductor's choice for a message: attach, open new work, or ask with one tap.
func telegramApply(q *Request, c *kitClaim, row *db.TelegramUpdate, room db.TelegramRoom, m *tgMessage, tp db.TelegramPerson, p *Person, d conductorDecision) error {
	open, err := telegramOpenForMessage(q, room.ID, m, p)
	if err != nil {
		return err
	}
	for _, w := range open {
		if d.Choice == w.ID {
			if d.Status && !m.hasMedia() {
				if err := telegramStatusAnswer(q, time.Now(), row, room, m, tp, &w); err != nil {
					return err
				}
				return telegramDone(q, row.ID, "status", w.ID)
			}
			return telegramDeliver(q, c, row, room, m, tp, p, tgTarget{SessionID: w.SessionID, WorkID: w.ID})
		}
	}
	if d.Choice == "new" {
		title := strings.TrimSpace(d.Title)
		if title == "" {
			title = telegramMessageTitle(m, tp.Language)
		}
		return telegramDeliver(q, c, row, room, m, tp, p, tgTarget{NewWork: title})
	}
	// Not sure: "Is this about: [A] [B] [new]". The tap (telegramTap) routes the message.
	buttons := [][]map[string]string{}
	for i, w := range open {
		if i == 4 {
			break
		}
		pick := strconv.Itoa(i)
		if m.hasMedia() {
			pick = "t" + strings.TrimPrefix(w.ID, "work:tg:")
		}
		buttons = append(buttons, []map[string]string{{"text": clip(workLabel(q, w), 40), "callback_data": "w:" + row.ID + ":" + pick}})
	}
	buttons = append(buttons, []map[string]string{{"text": say(tp.Language, "newButton", ""), "callback_data": "w:" + row.ID + ":new"}})
	if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "ask:" + row.ID, ChatID: m.Chat.ID, ThreadID: m.thread(), Kind: "text",
		ReplyTo: &m.MessageID, Text: say(tp.Language, "which", ""), Payload: jsonBytes(tgMarkup{InlineKeyboard: buttons})}); err != nil {
		return err
	}
	return telegramDone(q, row.ID, "asked", "")
}

// telegramTap: a button tap. w:<update>:<n|new> routes an asked message; only its author's tap counts.
func telegramTap(q *Request, now time.Time, c *kitClaim, row *db.TelegramUpdate, cb *tgCallback) error {
	if c.Result == nil && !telegramPrivateCallback(cb) {
		if err := telegramOutbox(q, telegramCallbackOutbox(row.ID, cb)); err != nil {
			return err
		}
	}
	parts := strings.Split(cb.Data, ":")
	if len(parts) == 3 && parts[0] == "notify" {
		return telegramNotifyTap(q, c, row, cb, parts[1:])
	}
	if len(parts) == 3 && parts[0] == "qf" {
		return telegramFrameTap(q, now, row.ID, cb, parts[1], parts[2])
	}
	if len(parts) == 3 && (parts[0] == "q" || parts[0] == "qp") {
		return telegramQuestionTap(q, c, row, cb, parts[1], parts[2], parts[0] == "qp")
	}
	if len(parts) == 3 && (parts[0] == "j" || parts[0] == "sep") {
		return telegramOverlapTap(q, row, cb, parts[0] == "j", parts[1], parts[2])
	}
	if len(parts) != 4 || parts[0] != "w" {
		return telegramDone(q, row.ID, "tap-unknown", "")
	}
	asked, err := q.db().TelegramUpdateGet(q.ctx(), parts[1]+":"+parts[2])
	if errors.Is(err, pgx.ErrNoRows) {
		return telegramDone(q, row.ID, "tap-unknown", "")
	}
	if err != nil {
		return err
	}
	var u tgUpdate
	if json.Unmarshal(asked.Payload, &u) != nil || u.Message == nil || u.Message.From == nil || u.Message.From.ID != cb.From.ID || asked.Outcome != "asked" {
		return telegramDone(q, row.ID, "tap-ignored", "")
	}
	m := u.Message
	tp, err := q.db().TelegramPersonByUser(q.ctx(), m.From.ID)
	if err != nil {
		return telegramDone(q, row.ID, "tap-ignored", "")
	}
	p := q.app.peopleSnapshot().person(tp.Email)
	room, err := q.db().TelegramRoomGet(q.ctx(), telegramRoomID(m.Chat.ID, m.thread()))
	if p == nil || err != nil {
		return telegramDone(q, row.ID, "tap-ignored", "")
	}
	if m.hasMedia() {
		if cb.Message == nil || cb.Message.Chat.ID != m.Chat.ID || cb.Message.thread() != m.thread() {
			return telegramDone(q, row.ID, "tap-ignored", "")
		}
		card, err := q.db().TelegramOutboxGet(q.ctx(), "ask:"+asked.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var markup tgMarkup
		if card.TelegramMessageID == nil || *card.TelegramMessageID != cb.Message.MessageID || card.ChatID != m.Chat.ID || card.ThreadID != m.thread() ||
			json.Unmarshal(card.Payload, &markup) != nil || !slices.ContainsFunc(markup.InlineKeyboard, func(buttons []map[string]string) bool {
			return slices.ContainsFunc(buttons, func(button map[string]string) bool { return button["callback_data"] == cb.Data })
		}) {
			return telegramDone(q, row.ID, "tap-ignored", "")
		}
		ready, err := telegramInboundMedia(q, now, &asked, m)
		if err != nil || !ready {
			return err
		}
	}
	if res, ok := c.Result.(tgDelivered); ok {
		if m.hasMedia() && telegramMediaRetry(res.err, c) {
			return res.err
		}
		if res.err != nil {
			if err := telegramNotice(q, room, m.MessageID, "fail:"+asked.ID, tp.Language, "notDelivered", plainError(res.err)); err != nil {
				return err
			}
			if err := telegramDone(q, asked.ID, "failed", ""); err != nil {
				return err
			}
			return telegramDone(q, row.ID, "tap", "")
		}
		if err := telegramDone(q, asked.ID, "delivered", res.workID); err != nil {
			return err
		}
		return telegramDone(q, row.ID, "tap", res.workID)
	}
	open, err := telegramOpenForMessage(q, room.ID, m, p)
	if err != nil {
		return err
	}
	t, label := tgTarget{NewWork: telegramMessageTitle(m, tp.Language)}, ""
	if m.hasMedia() && parts[3] != "new" {
		id, hasID := strings.CutPrefix(parts[3], "t")
		i := slices.IndexFunc(open, func(w db.TelegramWork) bool { return w.ID == "work:tg:"+id })
		if !hasID || i < 0 {
			return telegramDone(q, row.ID, "tap-stale", "")
		}
		t, label = tgTarget{SessionID: open[i].SessionID, WorkID: open[i].ID}, open[i].Title
	} else if n, err := strconv.Atoi(parts[3]); err == nil {
		if n < 0 || n >= len(open) {
			return telegramDone(q, row.ID, "tap-stale", "")
		}
		t, label = tgTarget{SessionID: open[n].SessionID, WorkID: open[n].ID}, open[n].Title
	} else {
		label = t.NewWork
	}
	if m.hasMedia() && len(asked.MediaRoute) != 0 {
		var routed tgMediaRoute
		if json.Unmarshal(asked.MediaRoute, &routed) != nil || !routed.Target.sameDestination(t) || routed.Sender != tp.Email {
			return telegramDone(q, row.ID, "tap-stale", "")
		}
		t = routed.Target
		if t.NewWork != "" {
			label = t.NewWork
		}
	}
	if cb.Message != nil {
		if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: "asked:" + asked.ID, ChatID: cb.Message.Chat.ID, ThreadID: cb.Message.thread(), Kind: "edit",
			EditMessageID: &cb.Message.MessageID, Text: "→ " + label}); err != nil {
			return err
		}
	}
	// The asked message is delivered under its own request id, so the tap's repeat cannot deliver it twice.
	return telegramDeliver(q, c, &asked, room, m, tp, p, t)
}

func chatOf(cb *tgCallback) int64 {
	if cb.Message != nil {
		return cb.Message.Chat.ID
	}
	return cb.From.ID
}

func telegramMessageTitle(m *tgMessage, lang string) string {
	if title := workTitle(messageText(m)); title != "" || !m.hasMedia() {
		return title
	}
	if lang == "ru" {
		return "Вложение"
	}
	return "Attachment"
}

func workTitle(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return clip(line, 60)
}

// conductorModel: the conductor's model connection and model (FLEET_TELEGRAM_CONDUCTOR, "<connection>/<model>");
// by default the first OpenAI connection open to every project.
func conductorModel(ctx context.Context, a *App) (string, string) {
	if v := strings.TrimSpace(os.Getenv("FLEET_TELEGRAM_CONDUCTOR")); v != "" {
		conn, model, _ := strings.Cut(v, "/")
		return conn, model
	}
	conn := ""
	_ = a.store.Read(ctx, nil, func(q *Request) error {
		cs, err := apiConnectionAll(q)
		for _, c := range cs {
			if c.Provider == "openai" && slices.Contains(c.Access.Projects, "*") && conn == "" {
				if ok, _ := q.db().ConnTakesCalls(q.ctx(), c.Name); ok {
					conn = c.Name
				}
			}
		}
		return err
	})
	return conn, "gpt-6.2-sol"
}

// conductorChoose asks the conductor model which open work item a message belongs to. Any failure is "ask": the
// person then chooses with one tap, so a model outage never misroutes a message.
var conductorChoose = func(ctx context.Context, a *App, open []db.TelegramWork, lastReplies map[string]string, hint, author, text string) conductorDecision {
	conn, model := conductorModel(ctx, a)
	d := conductorDecision{Choice: "ask", err: errors.New("no OpenAI connection open to every project")}
	if conn != "" {
		d = conductorCall(ctx, a, conn, model, open, lastReplies, hint, author, text)
	}
	call := &contract.TelegramConductorCall{Connection: conn, Model: model, At: nowMs(), Choice: ptr(d.Choice)}
	if d.err != nil {
		call.Error = ptr(d.err.Error())
	}
	telegramHealth.Lock()
	telegramHealth.conductor = call
	telegramHealth.Unlock()
	return d
}

// conductorCall: one Responses API call; its answer is a JSON object (text.format json_object).
func conductorCall(ctx context.Context, a *App, conn, model string, open []db.TelegramWork, lastReplies map[string]string, hint, author, text string) conductorDecision {
	var items strings.Builder
	for _, w := range open {
		fmt.Fprintf(&items, "- id %s (last active %s): %s", w.ID, sinceWords("en", time.Since(w.LastAt)), w.Title)
		if last, ok := lastReplies[w.ID]; ok {
			fmt.Fprintf(&items, "; last answer: %s", clip(strings.ReplaceAll(last, "\n", " "), 200))
		}
		items.WriteString("\n")
	}
	instructions := "You are the conductor of a team chat room. People write short messages about several pieces of work. " +
		"Decide which open work item the new message belongs to. Answer only JSON {\"choice\": <work item id | \"new\" | \"ask\">, \"title\": <short title for new work, else \"\">, \"status\": <true when the message only asks how that item is going or whether it is done or live>}. " +
		"Choose \"new\" only when the message clearly starts different work; choose \"ask\" when it could belong to more than one item or you are unsure. " +
		"Short follow-ups (\"so?\", \"show mobile too\", \"ok go\") belong to the most recent item unless they name another; " +
		"a follow-up that refers back (\"these\", \"it\", \"them\", \"этих\", \"его\") belongs to the item whose last answer it refers to, usually the most recently active one."
	// The Responses API's json_object format wants the word JSON in the input itself, not only in the instructions.
	input := "Open work items, most recent first:\n" + items.String() + "\n" + hint + "New message from " + author + ":\n" + clip(text, 2000) + "\n\nAnswer with the JSON object."
	token, release, err := readTokenFor(ctx, a, conn, "")
	if err != nil {
		return conductorDecision{Choice: "ask", err: err}
	}
	defer release()
	// Reasoning tokens count against max_output_tokens: 1000 leaves room for a low-effort thought and the short answer.
	line := gatewayCall(ctx, token, conn, "create_response", struct {
		Model           string                       `json:"model"`
		Instructions    string                       `json:"instructions"`
		Input           string                       `json:"input"`
		MaxOutputTokens int                          `json:"max_output_tokens"`
		Reasoning       map[string]string            `json:"reasoning"`
		Text            map[string]map[string]string `json:"text"`
	}{model, instructions, input, 1000, map[string]string{"effort": "low"}, map[string]map[string]string{"format": {"type": "json_object"}}}, false)
	if line.Outcome != contract.CallOutcomeOk {
		cause := deref(line.ErrorCode)
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line.Output, &e) == nil && e.Error.Message != "" {
			cause += ": " + clip(e.Error.Message, 200)
		}
		return conductorDecision{Choice: "ask", err: errors.New(cause)}
	}
	var resp struct {
		Status string `json:"status"`
		Output []struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	_ = json.Unmarshal(line.Output, &resp)
	for _, o := range resp.Output {
		for _, ct := range o.Content {
			if ct.Type != "output_text" {
				continue
			}
			body := strings.TrimSpace(ct.Text)
			body = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(body, "```json"), "```"), "```")
			var d conductorDecision
			if json.Unmarshal([]byte(strings.TrimSpace(body)), &d) == nil && d.Choice != "" {
				return d
			}
		}
	}
	return conductorDecision{Choice: "ask", err: errors.New("no usable answer (response " + resp.Status + ")")}
}

// --- replies ---

func telegramReplyDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rs, err := q.db().TelegramTurnDue(q.ctx(), db.TelegramTurnDueParams{Now: now, Lim: int32(limit)})
	out := make([]*kitClaim, 0, len(rs))
	for _, r := range rs {
		out = append(out, &kitClaim{Key: r.ID, Attempts: int(r.Attempts), Guard: []any{r.Attempts}})
	}
	return out, err
}

// telegramReplyStep: while the run works the chat shows typing (pilotq L02); when it ends its final reply, and only
// that, goes to the chat as a reply to the person's message (L03, L12).
func telegramReplyStep(q *Request, now time.Time, c *kitClaim) error {
	t, err := q.db().TelegramTurnGet(q.ctx(), c.Key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Result != nil {
		telegramDraftResult(t.ID, c.Result)
		if err := q.db().TelegramTurnTyped(q.ctx(), t.ID); err != nil {
			return err
		}
		return kitSchedule(q, "telegram-reply", t.ID, now.Add(3*time.Second))
	}
	ms, err := messagesBySession(q, t.SessionID, &t.RequestID)
	if err != nil {
		return err
	}
	if len(ms) == 0 || ms[0].ExecutionID == "" {
		queued, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &t.SessionID, RequestID: &t.RequestID})
		if err != nil {
			return err
		}
		if len(queued) == 0 || queued[0].State != "queued" {
			// Withdrawn before it ran: nothing will answer it.
			if t.WorkID != nil {
				tp, _ := q.db().TelegramPersonGet(q.ctx(), t.Email)
				if err := telegramWorkEnded(q, t, tp.Language, "statusWithdrawn"); err != nil {
					return err
				}
			}
			telegramDrafts.Delete(t.ID)
			return q.db().TelegramTurnDelete(q.ctx(), t.ID)
		}
		return telegramTyping(q, now, c, t, nil)
	}
	e, err := getExecution(q, ms[0].ExecutionID)
	if err != nil {
		return err
	}
	if !e.terminal() {
		return telegramTyping(q, now, c, t, &e)
	}
	telegramDrafts.Delete(t.ID)
	tp, err := q.db().TelegramPersonGet(q.ctx(), t.Email)
	lang := ""
	if err == nil {
		lang = tp.Language
	}
	texts, err := replyText(q, e.ID)
	if err != nil {
		return err
	}
	final := ""
	for i := len(texts) - 1; i >= 0 && final == ""; i-- {
		final = strings.TrimSpace(texts[i])
	}
	if e.State != "succeeded" && stoppedOnRequest(e) {
		final = "" // a stopped run's last text is a preamble, not an answer (owner-tester, 2026-11-25)
	}
	if final == "" {
		key := "noReply"
		if e.State != "succeeded" {
			key = "runFailed"
			if stoppedOnRequest(e) {
				key = "runStoppedReply" // a person's /stop is no failure
			}
		}
		final = say(lang, key, "")
	}
	// Each answer in a room links its work item's status message.
	buttons := []map[string]string{}
	if link := conversationLink(t.SessionID); link != "" {
		buttons = append(buttons, map[string]string{"text": say(lang, "open", ""), "url": link})
	}
	if t.WorkID != nil {
		key := "statusAnswered"
		if e.State != "succeeded" {
			key = "statusFailed"
			if stoppedOnRequest(e) {
				key = "statusStopped"
			}
		}
		if err := telegramWorkEnded(q, t, lang, key); err != nil {
			return err
		}
		if sm, err := q.db().TelegramWorkStatusMessage(q.ctx(), t.WorkID); err == nil && sm.TelegramMessageID != nil {
			if link := telegramMessageLink(sm.ChatID, sm.ThreadID, *sm.TelegramMessageID); link != "" {
				buttons = append(buttons, map[string]string{"text": say(lang, "status", ""), "url": link})
			}
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	parts := chunks(final, telegramRichLimit)
	for i, part := range parts {
		p := db.TelegramOutboxAddParams{ID: fmt.Sprintf("reply:%s:%d", e.ID, i), ChatID: t.ChatID, ThreadID: t.ThreadID, Kind: "text", Text: part,
			WorkID: t.WorkID, SessionID: &t.SessionID}
		if i == 0 {
			p.ReplyTo = &t.MessageID
		}
		if i == len(parts)-1 && len(buttons) > 0 {
			p.Payload = jsonBytes(tgMarkup{InlineKeyboard: [][]map[string]string{buttons}})
		}
		if err := telegramOutbox(q, p); err != nil {
			return err
		}
	}
	return q.db().TelegramTurnDelete(q.ctx(), t.ID)
}

// stoppedOnRequest: the run ended because someone asked it to stop, not because its host was lost (an abandoned run
// is marked stop-requested too).
func stoppedOnRequest(e agentExecution) bool {
	return e.StopRequested != nil && *e.StopRequested && e.StopDetail != "abandoned"
}

// telegramTyping: typing at most every 4 s while the run works (Telegram shows it about 5 s), then look again. In a
// private chat a run that has written text shows it as a draft instead (sendRichMessageDraft, PilotQ's preview): the
// person reads what the agent is saying while it works; the draft passes, and the reply is sent as usual when the run
// ends. Groups have no drafts, so they keep typing (Quiet chat).
func telegramTyping(q *Request, now time.Time, c *kitClaim, t db.TelegramTurn, e *agentExecution) error {
	if t.TypingAt != nil && now.Sub(*t.TypingAt) < 4*time.Second {
		return kitSchedule(q, "telegram-reply", t.ID, now.Add(2*time.Second))
	}
	a := q.app
	if e != nil && t.ChatID > 0 {
		d, _ := telegramDrafts.LoadOrStore(t.ID, &tgDraft{})
		draft := d.(*tgDraft)
		if !draft.off {
			texts, err := replyText(q, e.ID)
			if err != nil {
				return err
			}
			last := ""
			for i := len(texts) - 1; i >= 0 && last == ""; i-- {
				last = strings.TrimSpace(texts[i])
			}
			if last != "" && last != draft.shown {
				draft.shown, draft.trying = last, true
				rich := []rune(last)
				if len(rich) > telegramRichLimit {
					rich = rich[:telegramRichLimit]
				}
				args := tgArgs{ChatID: t.ChatID, DraftID: tgDraftID(t.ID), RichMessage: &tgRichMessage{Markdown: tgRich(string(rich), now)}}
				c.Call = func(ctx context.Context) any { return telegramCall(ctx, a, "send_rich_message_draft", args) }
				return nil
			}
		}
	}
	args := tgArgs{ChatID: t.ChatID, Action: "typing"}
	if t.ThreadID != 0 {
		args.MessageThreadID = &t.ThreadID
	}
	c.Call = func(ctx context.Context) any { return telegramCall(ctx, a, "send_chat_action", args) }
	return nil
}

// telegramDrafts: the draft each private-chat turn shows (in memory: one coordinator sends; a restart starts over).
var telegramDrafts sync.Map // turn id -> *tgDraft

type tgDraft struct {
	shown  string // the text last sent as the draft
	trying bool   // a draft call is out
	off    bool   // Telegram refused a draft: this turn keeps typing
}

// telegramDraftResult: a refused draft turns drafts off for the turn; a failed one shows again with the next text.
func telegramDraftResult(turn string, result any) {
	d, ok := telegramDrafts.Load(turn)
	if !ok || !d.(*tgDraft).trying {
		return
	}
	draft := d.(*tgDraft)
	draft.trying = false
	if line, ok := result.(contract.CallLine); ok {
		if _, err := tgParse(line); err != nil {
			draft.shown = ""
			draft.off = strings.HasPrefix(deref(line.ErrorCode), "http-4") || deref(line.ErrorCode) == "unknown-tool"
		}
	}
}

// tgDraftID: a turn's draft id, non-zero and stable, so its updates animate as one draft.
func tgDraftID(turn string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(turn))
	return int64(h.Sum32() | 1)
}

// telegramWorkEnded: one of a work item's messages is done; when it is the last one waiting, the status message says so.
// The row lock orders the item's reply steps, so two runs ending together cannot both see the other still waiting.
func telegramWorkEnded(q *Request, t db.TelegramTurn, lang, key string) error {
	if err := q.db().TelegramWorkLock(q.ctx(), *t.WorkID); err != nil {
		return err
	}
	others, err := q.db().TelegramTurnOthers(q.ctx(), db.TelegramTurnOthersParams{WorkID: t.WorkID, ID: t.ID})
	if err != nil || others > 0 {
		return err
	}
	return telegramWorkStatus(q, *t.WorkID, t.ID+":end", lang, say(lang, key, ""))
}

// openMarkup: the [Open in Fleet] button of a conversation (nil without FLEET_BROWSER_ORIGIN).
func openMarkup(lang, sessionID string) []byte {
	link := conversationLink(sessionID)
	if link == "" {
		return nil
	}
	return jsonBytes(tgMarkup{InlineKeyboard: [][]map[string]string{{{"text": say(lang, "open", ""), "url": link}}}})
}

// telegramMessageLink: a t.me link to a message of a supergroup (chat ids -100<n>); other chats have none.
func telegramMessageLink(chat, thread, message int64) string {
	c, ok := strings.CutPrefix(strconv.FormatInt(chat, 10), "-100")
	if !ok {
		return ""
	}
	if thread != 0 {
		return fmt.Sprintf("https://t.me/c/%s/%d/%d", c, thread, message)
	}
	return fmt.Sprintf("https://t.me/c/%s/%d", c, message)
}

// telegramWorkStatus queues an edit of a work item's status message: its title and one line of where it stands. The
// sender resolves the message once the opening notice is sent (telegramSendStep); a chat's items leave in order, so
// the notice always goes first.
func telegramWorkStatus(q *Request, workID, id, lang, line string) error {
	if _, err := q.db().TelegramWorkStatusMessage(q.ctx(), &workID); errors.Is(err, pgx.ErrNoRows) {
		return nil // the room's only work item opened without a notice: it has no status message
	} else if err != nil {
		return err
	}
	w, err := q.db().TelegramWorkGet(q.ctx(), workID)
	if err != nil {
		return err
	}
	room, err := q.db().TelegramRoomGet(q.ctx(), w.RoomID)
	if err != nil {
		return err
	}
	text, err := telegramWorkText(q, w, lang, line, time.Now())
	if err != nil {
		return err
	}
	return telegramOutbox(q, db.TelegramOutboxAddParams{ID: "status:" + workID + ":" + id, ChatID: room.ChatID, ThreadID: room.ThreadID, Kind: "edit",
		Text: text, WorkID: &workID, SessionID: &w.SessionID, Payload: openMarkup(lang, w.SessionID)})
}

func conversationLink(sessionID string) string {
	if browserOrigin == "" {
		return ""
	}
	return strings.TrimRight(browserOrigin, "/") + "/conversations/" + sessionID
}

// chunks splits text into parts of at most n runes, at a line break where one is near the end of a part.
func chunks(text string, n int) []string {
	out := []string{}
	r := []rune(text)
	for len(r) > n {
		cut := n
		for i := n; i > n*3/4; i-- {
			if r[i] == '\n' {
				cut = i
				break
			}
		}
		if part := strings.TrimSpace(string(r[:cut])); part != "" {
			out = append(out, part)
		}
		r = r[cut:]
	}
	if part := strings.TrimSpace(string(r)); part != "" || len(out) == 0 {
		out = append(out, part)
	}
	return out
}

// --- outbox ---

func telegramSendDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	rs, err := q.db().TelegramOutboxDue(q.ctx(), db.TelegramOutboxDueParams{Now: now, Lim: int32(limit)})
	out := make([]*kitClaim, 0, len(rs))
	for _, r := range rs {
		out = append(out, &kitClaim{Key: r.ID, Attempts: int(r.Attempts), Guard: []any{r.Attempts}})
	}
	return out, err
}

const telegramSendInFlight = "send-in-flight:"

// telegramProblemAlertGate serializes a fresh q:/qp: card's open-state and sibling-alert check
// with withdrawal by locking the question row before TelegramOutboxFence commits.
func telegramProblemAlertGate(q *Request, questionID string) (string, error) {
	qu, err := q.db().TaskQuestionForAnswer(q.ctx(), questionID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && qu.State != db.QuestionStateOpen) {
		return "drop", nil
	}
	if err != nil {
		return "", err
	}
	sibling, err := q.db().TelegramSiblingAlertState(q.ctx(), questionID)
	if err != nil {
		return "", err
	}
	switch sibling {
	case "settled":
		return "drop", nil
	case "in_flight":
		return "defer", nil
	default:
		return "allow", nil
	}
}

func telegramSendStep(q *Request, now time.Time, c *kitClaim) error {
	o, err := q.db().TelegramOutboxGet(q.ctx(), c.Key)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && o.State != "pending" {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.HasPrefix(o.ID, "qalbum:") {
		return telegramSendDecisionMedia(q, now, c, o)
	}
	if strings.HasPrefix(o.ID, dailySummaryPrefix) {
		return telegramSendDailySummary(q, now, c, o)
	}
	if line, ok := c.Result.(contract.CallLine); ok {
		return telegramSent(q, now, o, line, false)
	}
	if result, ok := c.Result.(telegramPhotoEditResult); ok {
		return telegramSettlePhotoEdit(q, now, o, result)
	}
	photoCard := o.Kind == "photo" && telegramPrivateCardID(o.ID)
	_, ref, _ := strings.Cut(o.ID, ":")
	questionID, _, _ := strings.Cut(ref, ":")
	if _, ok := c.Result.(telegramPhotoCardResult); ok && photoCard {
		return telegramSendPhotoCard(q, now, c, o, questionID)
	}
	if o.Kind == "photo" && !photoCard {
		return telegramDecisionPhoto(q, now, c, o)
	}
	fence := photoCard || o.Kind == "text" && telegramPrivateCardID(o.ID)
	if o.Kind == "text" && strings.HasPrefix(o.ID, "qn:") {
		row, err := q.db().TaskQuestionForAnswer(q.ctx(), questionID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.State != db.QuestionStateOpen || row.Class == "information" || row.Class == "coordinator") {
			return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
		}
		if err != nil {
			return err
		}
	}
	// A queued room or /needs card whose task ended or whose problem closed is no longer in Questions: drop it before
	// it is sent (T-FLT-1223). An attempt already in flight is settled below instead.
	if o.Kind == "text" && (strings.HasPrefix(o.ID, "q:") || strings.HasPrefix(o.ID, "qn:")) && !strings.HasPrefix(deref(o.Error), telegramSendInFlight) {
		live, err := q.db().TelegramQuestionSubjectLive(q.ctx(), questionID)
		if err != nil {
			return err
		}
		if !live {
			return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
		}
	}
	if o.Kind == "text" && strings.HasPrefix(o.ID, "q:") {
		restricted, allowed, err := telegramRoomQuestionSendAllowed(q, questionID, deref(o.WorkID), now)
		if err != nil {
			return err
		}
		if restricted && !allowed && !strings.HasPrefix(deref(o.Error), telegramSendInFlight) {
			return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
		}
		if !restricted && !strings.HasPrefix(deref(o.Error), telegramSendInFlight) {
			gate, gerr := telegramProblemAlertGate(q, questionID)
			if gerr != nil {
				return gerr
			}
			switch gate {
			case "drop":
				return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
			case "defer":
				return nil
			}
		}
		fence = true
	}
	if fence && strings.HasPrefix(deref(o.Error), telegramSendInFlight) {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "unknown", Error: ptr("decision card reply unavailable after interruption"),
		})
	}
	if strings.HasPrefix(o.ID, "qclear:qp:") || strings.HasPrefix(o.ID, "qr:") || strings.HasPrefix(o.ID, "qb:") && len(o.Payload) == 0 {
		return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
	}
	mediaEdit := strings.HasPrefix(o.ID, "qmedia:")
	frameEdit := strings.HasPrefix(o.ID, "qframe:")
	if telegramPrivateCardID(o.ID) || strings.HasPrefix(o.ID, "qb:") || strings.HasPrefix(o.ID, "qrem:") || strings.HasPrefix(o.ID, "qcopy:") || strings.HasPrefix(o.ID, "qrepair:") || mediaEdit || frameEdit {
		id := questionID
		if telegramPrivateCardID(o.ID) && !strings.HasPrefix(deref(o.Error), telegramSendInFlight) {
			// A queued owner card (text or photo) whose task ended or whose problem closed is no longer in Questions: drop
			// it and its media album before the problem gate can defer it (T-FLT-1223).
			live, err := q.db().TelegramQuestionSubjectLive(q.ctx(), id)
			if err != nil {
				return err
			}
			if !live {
				if o.ID == "qp:"+id || o.ID == "qp:"+id+":resend" {
					return q.db().TelegramPrivateMediaPairDrop(q.ctx(), db.TelegramPrivateMediaPairDropParams{
						ChatID: o.ChatID, QuestionID: id,
					})
				}
				return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
			}
			gate, gerr := telegramProblemAlertGate(q, id)
			if gerr != nil {
				return gerr
			}
			switch gate {
			case "drop":
				if o.ID == "qp:"+id || o.ID == "qp:"+id+":resend" {
					return q.db().TelegramPrivateMediaPairDrop(q.ctx(), db.TelegramPrivateMediaPairDropParams{
						ChatID: o.ChatID, QuestionID: id,
					})
				}
				return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
			case "defer":
				return nil
			}
		}
		allowed, err := telegramPrivateSendAllowed(q, o, id, now)
		if err != nil {
			return err
		}
		if !allowed {
			if o.ID == "qp:"+id || o.ID == "qp:"+id+":resend" {
				return q.db().TelegramPrivateMediaPairDrop(q.ctx(), db.TelegramPrivateMediaPairDropParams{
					ChatID: o.ChatID, QuestionID: id,
				})
			}
			return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
		}
		if frameEdit {
			return telegramSendFrameEdit(q, c, o, id)
		}
		if fence {
			if err := telegramPrepareAlbumCard(q, &o, id); err != nil {
				return err
			}
		}
		if mediaEdit && o.Text == "" {
			prepared, err := telegramDecisionMediaEdit(q, &o, id)
			if err != nil {
				return err
			}
			if !prepared {
				return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
			}
		}
		payload, err := telegramCurrentPrivateMarkup(q, id, o.ChatID, o.Payload)
		if err != nil {
			return err
		}
		if !bytes.Equal(payload, o.Payload) {
			o.Payload = payload
			if err := q.db().TelegramDecisionMediaPrepare(q.ctx(), db.TelegramDecisionMediaPrepareParams{ID: o.ID, Text: o.Text, Payload: payload}); err != nil {
				return err
			}
		}
		if photoCard {
			return telegramSendPhotoCard(q, now, c, o, id)
		}
	}
	tool, args := "send_message", tgArgs{ChatID: o.ChatID}
	switch o.Kind {
	case "text":
		if rich := tgRichFormatted(o, now); rich != nil {
			tool, args.RichMessage = "send_rich_message", rich
		} else {
			args.Text, args.LinkPreview = tgFormatted(o, &args), map[string]bool{"is_disabled": true}
		}
		if o.ThreadID != 0 {
			args.MessageThreadID = &o.ThreadID
		}
		if o.ReplyTo != nil {
			args.ReplyParameters = &tgReplyTo{MessageID: *o.ReplyTo, AllowSendingWithoutReply: true}
		}
		if len(o.Payload) > 0 {
			args.ReplyMarkup = telegramReplyMarkup(o.Payload)
		}
	case "edit":
		tool, args.MessageID = "edit_message_text", o.EditMessageID
		if o.EditMessageID == nil && o.WorkID != nil {
			sm, err := q.db().TelegramWorkStatusMessage(q.ctx(), o.WorkID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err != nil || sm.TelegramMessageID == nil {
				// The opening notice was refused or its send is unknown: there is no status message to edit.
				return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: o.ID, State: "failed", Error: ptr("no status message")})
			}
			args.MessageID = sm.TelegramMessageID
		}
		if telegramDecisionCardOutbox(o.ID) || strings.HasPrefix(o.ID, "qb:") {
			original, err := telegramPhotoCardOriginal(q, o.ChatID, args.MessageID)
			if err != nil {
				return err
			}
			if original.Kind == "photo" {
				return telegramEditPhotoCaption(q, c, o, original)
			}
		}
		if rich := tgRichFormatted(o, now); rich != nil {
			args.RichMessage = rich
		} else {
			args.Text = tgFormatted(o, &args)
		}
		if len(o.Payload) > 0 {
			args.ReplyMarkup = telegramReplyMarkup(o.Payload) // an edit without its buttons would drop them
		}
	case "reaction":
		tool, args.MessageID, args.Reaction = "set_message_reaction", o.EditMessageID, json.RawMessage(o.Payload)
	case "callback":
		var cb struct {
			ID string `json:"callback_query_id"`
		}
		_ = json.Unmarshal(o.Payload, &cb)
		tool, args = "answer_callback_query", tgArgs{CallbackQueryID: cb.ID}
	}
	if deref(o.Error) == "html-refused" && telegramDecisionCardOutbox(o.ID) {
		body, keys := telegramMediaCardFallback(o.Text, o.Payload)
		args.Text, args.ReplyMarkup = ptr(tgPlain(body)), telegramReplyMarkup(keys)
	}
	if fence {
		changed, err := q.db().TelegramOutboxFence(q.ctx(), o.ID)
		if err != nil || changed == 0 {
			return err
		}
	}
	a := q.app
	c.Call = func(ctx context.Context) any {
		var edit *obs.Span
		if o.Kind == "edit" && strings.HasPrefix(o.ID, "qlog:") {
			ctx, edit = obs.Start(ctx, "telegram.private-history-edit", obs.KindCheck)
		}
		line := telegramCall(ctx, a, tool, args)
		if edit != nil {
			_, err := tgParse(line)
			edit.End(err)
		}
		return line
	}
	return nil
}

// tgRichFormatted: the item's text as a rich message (tgRich), the first form every text and edit tries; nil once
// Telegram refused it.
func tgRichFormatted(o db.TelegramOutbox, now time.Time) *tgRichMessage {
	if o.Error != nil {
		return nil
	}
	md := tgRich(o.Text, now)
	if telegramDecisionCardOutbox(o.ID) {
		// Telegram collapses adjacent paragraphs. Keep visible spacing before numbered options.
		md = telegramCardOptionBreak.ReplaceAllString(md, "  \n\u00a0  \n${1}\\. ")
	}
	if strings.HasPrefix(o.ID, "qlog:") || strings.HasPrefix(o.ID, "qend:") {
		md = strings.ReplaceAll(md, "\n\n✓ ", "  \n\u00a0  \n✓ ")
	}
	return &tgRichMessage{Markdown: md}
}

var telegramCardOptionBreak = regexp.MustCompile(`\n\n([0-9]+)\. `)

func telegramDecisionCardOutbox(id string) bool {
	prefix, _, _ := strings.Cut(id, ":")
	switch prefix {
	case "q", "qn", "qp", "qr", "qcopy", "qlog", "qend", "qrem", "qrepair", "qmedia":
		return true
	}
	return false
}

type tgRichMessage struct {
	Markdown string `json:"markdown"`
}

// tgFormatted: the item's text as Telegram HTML (tgHTML), or as plain text once Telegram refused its formatting.
func tgFormatted(o db.TelegramOutbox, args *tgArgs) *string {
	if deref(o.Error) == "html-refused" {
		return ptr(tgPlain(o.Text))
	}
	args.ParseMode = "HTML"
	return ptr(tgHTML(o.Text))
}

// tgArgs: the arguments of the Bot API calls Fleet makes; an absent field is omitted.
type tgArgs struct {
	ChatID          int64           `json:"chat_id,omitempty"`
	MessageThreadID *int64          `json:"message_thread_id,omitempty"`
	MessageID       *int64          `json:"message_id,omitempty"`
	Text            *string         `json:"text,omitempty"`
	RichMessage     *tgRichMessage  `json:"rich_message,omitempty"`
	ParseMode       string          `json:"parse_mode,omitempty"`
	ReplyParameters *tgReplyTo      `json:"reply_parameters,omitempty"`
	ReplyMarkup     json.RawMessage `json:"reply_markup,omitempty"`
	LinkPreview     map[string]bool `json:"link_preview_options,omitempty"`
	Reaction        json.RawMessage `json:"reaction,omitempty"`
	Action          string          `json:"action,omitempty"`
	CallbackQueryID string          `json:"callback_query_id,omitempty"`
	Limit           int             `json:"limit,omitempty"`
	Offset          *int64          `json:"offset,omitempty"`
	Timeout         *int64          `json:"timeout,omitempty"`
	AllowedUpdates  []string        `json:"allowed_updates,omitempty"`
	DraftID         int64           `json:"draft_id,omitempty"`
	Commands        any             `json:"commands,omitempty"`
	Scope           any             `json:"scope,omitempty"`
	LanguageCode    string          `json:"language_code,omitempty"`
}

type tgReplyTo struct {
	MessageID                int64 `json:"message_id"`
	AllowSendingWithoutReply bool  `json:"allow_sending_without_reply"`
}

// telegramCardSpec is the presentation boundary for PilotQ decision cards.
// Option order is the stored callback order and stays stable across edits.
type telegramCardSpec struct {
	Code, Context, Language, CallbackPrefix string
	QuestionVersion                         string
	Summary, Details, Wait, Reply           string
	ResultURL, FleetURL                     string
	Open, Warning, Withdrawn                bool
	Options                                 []telegramCardOption
	Answer                                  *telegramCardAnswer
}

type telegramCardOption struct {
	Value, Label, Effect, Reason string
	Recommended, Blocked         bool
	Frames                       []telegramDecisionFrame
}

type telegramCardAnswer struct {
	Value, Copy, Actor, When, Receipt string
}

func renderTelegramCard(card telegramCardSpec) (string, tgMarkup) {
	lang := card.Language
	code := firstString(telegramCardOptionText(card.Code), say(lang, "decisionQuestion", ""))
	context := firstString(telegramCardOptionText(card.Context), "Fleet")
	summary := telegramCardContext(card.Summary)
	if card.Warning {
		summary = "⚠ " + summary
	}
	lines := []string{code + " · " + context, summary, telegramCardContext(card.Details)}
	keys := tgMarkup{InlineKeyboard: [][]map[string]string{}, QuestionVersion: card.QuestionVersion}
	var buttons []map[string]string
	var options []string
	answer := ""
	if card.Answer != nil {
		answer = strings.Join(strings.Fields(telegramCardContext(card.Answer.Copy)), " ")
		answer = firstString(answer, say(lang, "decisionAnswerDetails", ""))
	}
	for i, option := range card.Options {
		number := strconv.Itoa(i + 1)
		label := firstString(telegramCardOptionText(option.Label), say(lang, "decisionOption", ""))
		caption := number + " · " + label
		effect := telegramCardOptionText(option.Effect)
		if effect == "" || !choiceEffect(effect, label) {
			effect = say(lang, "decisionEffectDetails", "")
		}
		line := number + ". "
		if option.Recommended {
			line += "★ "
		}
		line += effect
		if reason := telegramCardExcerpt(telegramCardOptionText(option.Reason), 250); option.Recommended && reason != "" {
			line += " " + reason
		}
		for _, frame := range option.Frames {
			if link := telegramDecisionFrameLink(frame, lang); link != "" {
				line += "\n" + link
			}
		}
		options = append(options, line)
		if card.Open && !option.Blocked {
			callback := card.CallbackPrefix + strconv.Itoa(i)
			if card.QuestionVersion != "" {
				callback += "~" + card.QuestionVersion
			}
			buttons = append(buttons, map[string]string{"text": caption, "callback_data": callback})
		}
		if card.Answer != nil && option.Value == card.Answer.Value {
			answer = caption
		}
	}
	lines = append(lines, strings.Join(options, "\n\n"), telegramCardContext(card.Wait), card.Reply)
	keys.InlineKeyboard = append(keys.InlineKeyboard, telegramChoiceButtonRows(buttons)...)
	var links []map[string]string
	if card.ResultURL != "" && card.ResultURL != card.FleetURL {
		links = append(links, map[string]string{"text": say(lang, "decisionEvidence", ""), "url": card.ResultURL})
	}
	if card.FleetURL != "" {
		links = append(links, map[string]string{"text": say(lang, "decisionOpen", ""), "url": card.FleetURL})
	}
	if len(links) > 0 {
		keys.InlineKeyboard = append(keys.InlineKeyboard, links)
	}
	if card.Answer != nil {
		lines = append(lines, "✓ "+say(lang, "decisionAnswered", answer+" · "+strings.Join(strings.Fields(card.Answer.Actor), " ")+", "+card.Answer.When)+card.Answer.Receipt)
	} else if card.Withdrawn {
		lines = append(lines, say(lang, "withdrawn", ""))
	}
	return telegramCardParagraphs(lines), keys
}

func telegramChoiceButtonRows(buttons []map[string]string) [][]map[string]string {
	if len(buttons) == 0 {
		return nil
	}
	longest := 0
	for _, button := range buttons {
		longest = max(longest, utf8.RuneCountInString(button["text"]))
	}
	// Estimate the space of equal-width columns, including the number and padding.
	const maxLabelRunes, rowBudget, buttonPadding = 19, 42, 4
	if longest <= maxLabelRunes && (longest+buttonPadding)*len(buttons) <= rowBudget {
		return [][]map[string]string{buttons}
	}
	rows := make([][]map[string]string, 0, len(buttons))
	for i := range buttons {
		rows = append(rows, buttons[i:i+1:i+1])
	}
	return rows
}

type tgMarkup struct {
	QuestionVersion string                `json:"questionVersion,omitempty"` // render-time stamp, kept only in the outbox
	InlineKeyboard  [][]map[string]string `json:"inline_keyboard"`
}

func telegramReplyMarkup(payload []byte) json.RawMessage {
	if !bytes.Contains(payload, []byte(`"questionVersion"`)) {
		return payload
	}
	var keys tgMarkup
	_ = json.Unmarshal(payload, &keys)
	keys.QuestionVersion = ""
	return jsonBytes(keys)
}

// telegramSent records one send. A refused message (HTTP 4xx) fails for good, a flood limit waits its retry_after, a
// send whose outcome is unknown is never repeated (a second copy is worse than a gap, pilotq L11); a refusal before
// Telegram (no key, gateway down) retries through the kit.
func telegramSent(q *Request, now time.Time, o db.TelegramOutbox, line contract.CallLine, photoEdit bool) error {
	legacyPhoto := o.Kind == "photo" && !telegramPrivateCardID(o.ID)
	r, err := tgParse(line)
	var providerEditAt *int64
	settle := func(state string, id *int64, cause *string) error {
		err := q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: o.ID, State: state, TelegramMessageID: id, Error: cause, ProviderEditAt: providerEditAt})
		if err != nil {
			return err
		}
		prefix, ref, _ := strings.Cut(o.ID, ":")
		if legacyPhoto {
			questionID, _, _ := strings.Cut(ref, ":")
			return telegramDecisionPhotoSettled(q, o, questionID)
		}
		if prefix == "qlog" || prefix == "qend" {
			ref = strings.TrimPrefix(ref, "qn:")
			questionID, _, _ := strings.Cut(ref, ":")
			return q.db().QuestionReceiptChange(q.ctx(), questionID)
		}
		return nil
	}
	if err == nil {
		var sent struct {
			MessageID int64             `json:"message_id"`
			EditDate  int64             `json:"edit_date"`
			Photo     []json.RawMessage `json:"photo"`
			Caption   string            `json:"caption"`
		}
		_ = json.Unmarshal(r.Result, &sent)
		if o.Kind == "edit" && sent.EditDate > 0 && sent.MessageID == deref64(o.EditMessageID) {
			providerEditAt = &sent.EditDate
		}
		if legacyPhoto && (sent.MessageID == 0 || len(sent.Photo) == 0) {
			return settle("unknown", nil, ptr("no photo acknowledgment"))
		}
		if legacyPhoto {
			if sent.Caption == "" || sent.Caption != clip(o.Text, 300) {
				return settle("sent", &sent.MessageID, ptr("photo caption not acknowledged"))
			}
			if err := q.db().TelegramPhotoRecordCaption(q.ctx(), db.TelegramPhotoRecordCaptionParams{
				ID: o.ID, Caption: sent.Caption,
			}); err != nil {
				return err
			}
		}
		if strings.HasPrefix(deref(o.Error), telegramSendInFlight) && sent.MessageID == 0 {
			return settle("unknown", nil, ptr("no decision card acknowledgment"))
		}
		var id *int64
		if sent.MessageID != 0 {
			id = &sent.MessageID
		} else if o.Kind == "edit" {
			id = o.EditMessageID
		}
		return settle("sent", id, nil)
	}
	code := deref(line.ErrorCode)
	cause := err.Error()
	previous, fenced := strings.CutPrefix(deref(o.Error), telegramSendInFlight)
	if fenced {
		if line.Outcome == contract.CallOutcomeUnknown {
			return settle("unknown", nil, &cause)
		}
		o.Error = strPtr(previous)
		if err := q.db().TelegramOutboxRestoreFormat(q.ctx(), db.TelegramOutboxRestoreFormatParams{
			ID: o.ID, FormatError: o.Error,
		}); err != nil {
			return err
		}
	}
	switch {
	case code == "http-429" && r.Parameters.RetryAfter > 0:
		return kitSchedule(q, "telegram-send", o.ID, now.Add(time.Duration(r.Parameters.RetryAfter)*time.Second))
	case o.Kind == "edit" && strings.Contains(r.Description, "message is not modified"):
		return settle("sent", o.EditMessageID, nil)
	case (code == "http-400" || code == "http-404" || code == "unknown-tool" || code == "not-granted") && !photoEdit && o.Error == nil && (o.Kind == "text" || o.Kind == "edit"):
		// unknown-tool, not-granted: the gateway refused the rich tool itself (a connection without send_rich_message);
		// the HTML form uses tools every connection has, so a chat never waits on a tool grant.
		// Telegram refused the rich message (its Markdown, or an app or chat without rich messages): the HTML form, in
		// parts of the HTML limit, at once (PilotQ's chain: rich, HTML, plain).
		if err := telegramRichRefused(q, o); err != nil {
			return err
		}
		return kitSchedule(q, "telegram-send", o.ID, now)
	case code == "http-400" && strings.Contains(r.Description, "can't parse entities") && deref(o.Error) != "html-refused":
		// Formatting Telegram refuses: the same text again, plain, at once.
		if err := q.db().TelegramOutboxMarkPlain(q.ctx(), o.ID); err != nil {
			return err
		}
		return kitSchedule(q, "telegram-send", o.ID, now)
	case line.Outcome == contract.CallOutcomeUnknown && (o.Kind == "text" || o.Kind == "photo"):
		return settle("unknown", nil, &cause)
	case legacyPhoto || code == "decision-frame-unavailable" || strings.HasPrefix(code, "http-4"):
		return settle("failed", nil, &cause)
	case o.Attempts >= telegramSendAttempts:
		// A chat's items leave one at a time: an item that keeps failing before Telegram would hold every later one.
		// After this many tries it fails with its cause (telegram_status.delivery shows it) and the chat moves on.
		return settle("failed", nil, &cause)
	case fenced:
		claim := kitClaim{Key: o.ID, Attempts: int(o.Attempts), Guard: []any{o.Attempts}}
		return kitOf(q.app).recordFailure(q, kitQueueNamed("telegram-send"), now, &claim, err)
	}
	return err
}

func telegramRetryStallCard(q *Request, id string, chat int64) error {
	retry, err := q.db().TelegramRetryStallCard(q.ctx(), db.TelegramRetryStallCardParams{ID: id, ChatID: chat})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := kitSchedule(q, "telegram-send", retry, time.Now()); err != nil {
		return err
	}
	return kitNotify(q, "telegram-send")
}

// telegramRichRefused moves an item to its HTML form. A text longer than one HTML message becomes parts that follow it
// in the chat's order (same created_at, ids after it); the buttons go with the last part. An edit keeps one message.
func telegramRichRefused(q *Request, o db.TelegramOutbox) error {
	parts := []string{o.Text}
	if o.Kind == "text" {
		parts = chunks(o.Text, telegramChunk)
	}
	payload := o.Payload
	compactEdit := o.Kind == "edit" && len([]rune(tgPlain(o.Text))) > telegramChunk &&
		(strings.HasPrefix(o.ID, "qrepair:") || strings.HasPrefix(o.ID, "qcopy:") ||
			strings.HasPrefix(o.ID, "qrem:") || strings.HasPrefix(o.ID, "qmedia:"))
	compactCard := false
	if len(parts) > 1 && telegramPrivateCardID(o.ID) {
		_, ref, _ := strings.Cut(o.ID, ":")
		id, _, _ := strings.Cut(ref, ":")
		_, err := q.db().TelegramOutboxGet(q.ctx(), "qalbum:"+id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		compactCard = err == nil
	}
	if compactEdit || compactCard {
		// Keep one actionable original or edit. Frame links can use the keyboard in every text format.
		body, buttons := telegramMediaCardFallback(o.Text, o.Payload)
		parts, payload = []string{body}, buttons
	}
	if len(parts) > 1 {
		payload = nil
	}
	if err := q.db().TelegramOutboxMarkRichRefused(q.ctx(), db.TelegramOutboxMarkRichRefusedParams{ID: o.ID, Text: parts[0], Payload: payload}); err != nil {
		return err
	}
	for i := 1; i < len(parts); i++ {
		p := db.TelegramOutboxAddPartParams{ID: o.ID, PartID: fmt.Sprintf("%s:%d", o.ID, i), Text: parts[i]}
		if i == len(parts)-1 {
			p.Payload = o.Payload
		}
		if err := q.db().TelegramOutboxAddPart(q.ctx(), p); err != nil {
			return err
		}
	}
	return nil
}

// --- Fleet's own notices, in the person's language ---

var telegramWords = map[string]map[string]string{
	"en": {
		"linked":          "Linked to Fleet as %s. Write here to talk to Fleet.",
		"notDelivered":    "Not delivered: %s",
		"filesLater":      "Files without text do not reach Fleet yet; add a line of text.",
		"newHome":         "The next message starts a new conversation.",
		"newWork":         "New: %s",
		"which":           "Is this about:",
		"newButton":       "Something new",
		"noReply":         "Done, without a text answer.",
		"runFailed":       "The run failed without an answer.",
		"open":            "Open in Fleet",
		"status":          "Status",
		"statusWorking":   "⏳ Working on a message from %s",
		"statusAnswered":  "✓ Answered",
		"statusFailed":    "✗ The run failed",
		"statusWithdrawn": "Message withdrawn",
	},
	"ru": {
		"linked":          "Telegram привязан к Fleet: %s. Пишите сюда, чтобы говорить с Fleet.",
		"notDelivered":    "Не доставлено: %s",
		"filesLater":      "Файлы без текста пока не доходят до Fleet; добавьте строку текста.",
		"newHome":         "Следующее сообщение начнёт новый разговор.",
		"newWork":         "Новое: %s",
		"which":           "Это про:",
		"newButton":       "Новое",
		"noReply":         "Готово, без текстового ответа.",
		"runFailed":       "Запуск завершился ошибкой без ответа.",
		"open":            "Открыть во Fleet",
		"status":          "Статус",
		"statusWorking":   "⏳ В работе: сообщение от %s",
		"statusAnswered":  "✓ Ответ дан",
		"statusFailed":    "✗ Запуск завершился ошибкой",
		"statusWithdrawn": "Сообщение отозвано",
	},
}

func say(lang, key, arg string) string {
	words, ok := telegramWords[lang]
	if !ok {
		words = telegramWords["en"]
	}
	if strings.Contains(words[key], "%s") {
		return fmt.Sprintf(words[key], arg)
	}
	return words[key]
}

// telegramNotice queues one of Fleet's own short messages into a room (a reply to replyTo when it is not 0).
func telegramNotice(q *Request, room db.TelegramRoom, replyTo int64, id, lang, key, arg string) error {
	p := db.TelegramOutboxAddParams{ID: "notice:" + id, ChatID: room.ChatID, ThreadID: room.ThreadID, Kind: "text", Text: say(lang, key, arg)}
	if replyTo != 0 {
		p.ReplyTo = &replyTo
	}
	return telegramOutbox(q, p)
}

// --- operations ---

func telegramStatus(q *Request, _ *contract.TelegramStatusRequest) (contract.TelegramStatusReply, error) {
	var out contract.TelegramStatusReply
	ok, err := q.db().ConnTakesCalls(q.ctx(), telegramConn)
	if err != nil {
		return out, err
	}
	out.Connected = ok
	telegramHealth.Lock()
	if telegramHealth.botID != 0 {
		out.BotId, out.BotUsername, out.GroupReads = ptr(telegramHealth.botID), ptr(telegramHealth.botUsername), ptr(telegramHealth.readsGroups)
	}
	out.Conductor = telegramHealth.conductor
	if telegramHealth.polledAt != 0 {
		out.PolledAt = ptr(telegramHealth.polledAt)
	}
	if telegramHealth.pollError != "" {
		out.PollError = ptr(telegramHealth.pollError)
	}
	telegramHealth.Unlock()
	if out.Pending.Intake, err = q.db().TelegramUpdatePending(q.ctx()); err != nil {
		return out, err
	}
	if out.Pending.Replies, err = q.db().TelegramTurnPending(q.ctx()); err != nil {
		return out, err
	}
	if out.Pending.Outbox, err = q.db().TelegramOutboxPending(q.ctx()); err != nil {
		return out, err
	}
	// Health per part (pilotq L18): intake and delivery over the last day; the Telegram API is the poll above.
	dh, err := q.db().TelegramDeliveryHealth(q.ctx())
	if err != nil {
		return out, err
	}
	out.Delivery = &contract.TelegramDeliveryHealth{Sent: dh.Sent, Failed: dh.Failed, Unknown: dh.Unknown}
	if dh.LastError != "" {
		out.Delivery.LastError = ptr(dh.LastError)
	}
	if dh.LastSentAt.Valid {
		out.Delivery.LastSentAt = ptr(dh.LastSentAt.Time.UnixMilli())
	}
	ih, err := q.db().TelegramIntakeHealth(q.ctx())
	if err != nil {
		return out, err
	}
	out.Intake = &contract.TelegramIntakeHealth{Updates: ih.Updates, Strangers: ih.Strangers, Failed: ih.Failed}
	if ih.LastAt.Valid {
		out.Intake.LastAt = ptr(ih.LastAt.Time.UnixMilli())
	}
	tp, err := q.db().TelegramPersonGet(q.ctx(), director(q))
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	home, err := telegramHome(q, tp)
	out.Me = contract.TelegramMe{Linked: true, TelegramUserId: &tp.TelegramUserID, Username: &tp.Username, Language: &tp.Language, HomeSessionId: home}
	return out, err
}

var linkAlphabet = base32.NewEncoding("ABCDEFGHJKLMNPQRSTUVWXYZ23456789").WithPadding(base32.NoPadding)

func telegramLinkCode(q *Request, _ *contract.TelegramLinkCodeRequest) (contract.TelegramLinkCodeReply, error) {
	if q.person == nil {
		return contract.TelegramLinkCodeReply{}, fail(409, "A person links Telegram")
	}
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return contract.TelegramLinkCodeReply{}, err
	}
	code := linkAlphabet.EncodeToString(b)
	if err := q.db().TelegramLinkAdd(q.ctx(), db.TelegramLinkAddParams{Code: code, Email: q.person.Email}); err != nil {
		return contract.TelegramLinkCodeReply{}, err
	}
	out := contract.TelegramLinkCodeReply{Code: code, Command: "/start " + code, ExpiresAt: time.Now().Add(24 * time.Hour).UnixMilli()}
	telegramHealth.Lock()
	if u := telegramHealth.botUsername; u != "" {
		out.Url = ptr("https://t.me/" + u + "?start=" + code)
	}
	telegramHealth.Unlock()
	return out, nil
}

func telegramPersonSet(q *Request, r *contract.TelegramPersonSetRequest) (contract.TelegramPersonSetReply, error) {
	var out contract.TelegramPersonSetReply
	email := director(q)
	if r.Email != nil && *r.Email != "" {
		email = *r.Email
	}
	owner := q.person != nil && fullAccess(q.person)
	if (email != director(q) || r.TelegramUserId != nil) && !owner {
		return out, fail(403, "Only the owner links another person or a Telegram user id")
	}
	target := q.app.peopleSnapshot().person(email)
	if target == nil {
		return out, errNotFound
	}
	// Full access manages other people's links, never the owner's.
	if target.Owner && email != director(q) && (q.person == nil || !q.person.Owner) {
		return out, fail(403, "Only the owner changes the owner's Telegram link")
	}
	afterCommit(q, func() { telegramMenuStale(true) }) // a link or language changes the person's own menu
	// Linking lives on the person record and is set through Fleet: the owner, a full-access person, or an agent acting
	// for one (owner's rule, 2026-11-25). The bot confirms a link in the user's private chat.
	confirmChat := int64(0)
	if r.TelegramUserId != nil {
		confirmChat = *r.TelegramUserId // Telegram refuses it until the user has started the bot
	}
	if r.Unlink != nil && *r.Unlink {
		n, err := q.db().TelegramPersonDelete(q.ctx(), email)
		if err == nil && n > 0 {
			err = audit(q, "telegram-person:"+email, "telegramUserId", "linked", nil, auditExtra{Holder: email})
		}
		out.Unlinked = ptr(n > 0)
		return out, err
	}
	lang := ""
	if r.Language != nil {
		if lang = languageOf(*r.Language); lang == "" || len(lang) > 8 {
			return out, fail(400, "language: a language tag such as en or ru")
		}
	}
	if r.TelegramUserId != nil {
		if *r.TelegramUserId <= 0 {
			return out, fail(400, "telegramUserId: a Telegram user id")
		}
		if err := q.db().TelegramPersonUnlinkUser(q.ctx(), db.TelegramPersonUnlinkUserParams{TelegramUserID: *r.TelegramUserId, Email: email}); err != nil {
			return out, err
		}
		if err := q.db().TelegramPersonLink(q.ctx(), db.TelegramPersonLinkParams{Email: email, TelegramUserID: *r.TelegramUserId, Username: deref(r.Username), Language: lang}); err != nil {
			return out, err
		}
		if err := audit(q, "telegram-person:"+email, "telegramUserId", nil, *r.TelegramUserId, auditExtra{Holder: email}); err != nil {
			return out, err
		}
		// The bot says in chat who the Telegram user now speaks as, so a wrong link is seen at once.
		tp, err := q.db().TelegramPersonGet(q.ctx(), email)
		if err != nil {
			return out, err
		}
		name := target.Name
		if name == "" {
			name = email
		}
		if err := telegramNotice(q, db.TelegramRoom{ChatID: confirmChat}, 0, "linked:"+email+":"+strconv.FormatInt(tp.LinkedAt.UnixMilli(), 10), tp.Language, "linked", name); err != nil {
			return out, err
		}
	} else if lang != "" {
		n, err := q.db().TelegramPersonSetLanguage(q.ctx(), db.TelegramPersonSetLanguageParams{Email: email, Language: lang})
		if err != nil {
			return out, err
		}
		if n == 0 {
			return out, fail(404, "Not linked to Telegram yet: telegram_link_code")
		}
	}
	tp, err := q.db().TelegramPersonGet(q.ctx(), email)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, fail(404, "Not linked to Telegram yet: telegram_link_code")
	}
	if err != nil {
		return out, err
	}
	person, err := telegramPersonOf(q, tp)
	out.Person = &person
	return out, err
}

func telegramPersonOf(q *Request, tp db.TelegramPerson) (contract.TelegramPerson, error) {
	home, err := telegramHome(q, tp)
	return contract.TelegramPerson{Email: tp.Email, TelegramUserId: tp.TelegramUserID, Username: tp.Username, Language: tp.Language,
		HomeSessionId: home, LinkedAt: tp.LinkedAt.UnixMilli()}, err
}

func telegramPeople(q *Request, _ *contract.TelegramPeopleRequest) (contract.TelegramPeopleReply, error) {
	out := contract.TelegramPeopleReply{People: []contract.TelegramPerson{}, Unknown: []contract.TelegramUnknownSender{}}
	ps, err := q.db().TelegramPersonList(q.ctx())
	if err != nil {
		return out, err
	}
	for _, p := range ps {
		person, err := telegramPersonOf(q, p)
		if err != nil {
			return out, err
		}
		out.People = append(out.People, person)
	}
	us, err := q.db().TelegramUnknownSenders(q.ctx())
	for _, u := range us {
		out.Unknown = append(out.Unknown, contract.TelegramUnknownSender{TelegramUserId: u.TelegramUserID, Username: u.Username, Name: u.Name,
			LastAt: u.LastAt.Time.UnixMilli(), Messages: u.Messages})
	}
	return out, err
}

func telegramRooms(q *Request, _ *contract.TelegramRoomsRequest) (contract.TelegramRoomsReply, error) {
	out := contract.TelegramRoomsReply{Rooms: []contract.TelegramRoom{}}
	rs, err := q.db().TelegramRoomList(q.ctx())
	if err != nil {
		return out, err
	}
	ws, err := q.db().TelegramWorkList(q.ctx())
	if err != nil {
		return out, err
	}
	for _, r := range rs {
		room := telegramRoomOf(r)
		for _, w := range ws {
			if w.RoomID == r.ID {
				room.Works = append(room.Works, contract.TelegramWork{Id: w.ID, Title: w.Title, SessionId: w.SessionID, CreatedBy: w.CreatedBy, LastAt: w.LastAt.UnixMilli()})
			}
		}
		out.Rooms = append(out.Rooms, room)
	}
	return out, nil
}

func telegramRoomOf(r db.TelegramRoom) contract.TelegramRoom {
	return contract.TelegramRoom{Id: r.ID, ChatId: r.ChatID, ThreadId: r.ThreadID, Kind: r.Kind, Title: r.Title, ProjectHint: r.ProjectHint,
		SeenAt: r.SeenAt.UnixMilli(), Works: []contract.TelegramWork{}}
}

func telegramRoomSet(q *Request, r *contract.TelegramRoomSetRequest) (contract.TelegramRoomSetReply, error) {
	if r.ProjectHint != "" && projectSettingsOf(q, r.ProjectHint) == nil {
		return contract.TelegramRoomSetReply{}, fail(400, "unknown project "+r.ProjectHint)
	}
	if r.RoomId == nil && r.ChatId == nil {
		return contract.TelegramRoomSetReply{}, fail(400, "Expected roomId or chatId")
	}
	if r.RoomId == nil {
		kind, thread := deref(r.Kind), int64(0)
		if r.ThreadId != nil {
			thread = *r.ThreadId
		}
		if kind == "" {
			kind = "private"
			if *r.ChatId < 0 {
				kind = "supergroup"
			}
		}
		room, err := telegramRoomUpsert(q, db.TelegramRoomUpsertParams{ID: telegramRoomID(*r.ChatId, thread), ChatID: *r.ChatId,
			ThreadID: thread, Kind: kind, Title: deref(r.Title)})
		if err != nil {
			return contract.TelegramRoomSetReply{}, err
		}
		r.RoomId = &room.ID
	}
	prev, err := q.db().TelegramRoomGet(q.ctx(), *r.RoomId)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.TelegramRoomSetReply{}, errNotFound
	}
	if err != nil {
		return contract.TelegramRoomSetReply{}, err
	}
	if _, err := q.db().TelegramRoomSetHint(q.ctx(), db.TelegramRoomSetHintParams{ID: *r.RoomId, ProjectHint: r.ProjectHint}); err != nil {
		return contract.TelegramRoomSetReply{}, err
	}
	if err := audit(q, "telegram-room:"+*r.RoomId, "projectHint", prev.ProjectHint, r.ProjectHint, auditExtra{}); err != nil {
		return contract.TelegramRoomSetReply{}, err
	}
	prev.ProjectHint = r.ProjectHint
	return contract.TelegramRoomSetReply{Room: telegramRoomOf(prev)}, nil
}

func telegramWorkClose(q *Request, r *contract.TelegramWorkCloseRequest) (contract.TelegramWorkCloseReply, error) {
	n, err := q.db().TelegramWorkClose(q.ctx(), r.WorkId)
	if err != nil {
		return contract.TelegramWorkCloseReply{}, err
	}
	if n == 0 {
		if _, err := q.db().TelegramWorkGet(q.ctx(), r.WorkId); errors.Is(err, pgx.ErrNoRows) {
			return contract.TelegramWorkCloseReply{}, errNotFound
		}
	}
	return contract.TelegramWorkCloseReply{Closed: n > 0}, nil
}
