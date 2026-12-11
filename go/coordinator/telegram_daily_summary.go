package main

// Daily owner summary Telegram delivery (T-FLT-758, docs/contracts/telegram-cards.md#daily-summary):
// sends one private daily digest to the Fleet owner at 09:00 in their configured time zone, using the
// same read-only coordinator operation (`buildDailySummary`) as Home. Deduplicates by daily slot,
// respects quiet hours, re-reads immediately before sending, fences uncertain sends, and overflows
// dense digests into a single private document message.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strings"
	"time"
	"unicode/utf16"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

var telegramDocumentCall = func(ctx context.Context, a *App, caption contract.TelegramPhotoCaption, upload contract.Upload) contract.CallLine {
	token, release, err := readTokenFor(ctx, a, telegramConn, "")
	if err != nil {
		return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("no-token")}
	}
	defer release()
	target := gatewayTarget(token, false)
	line := contract.GatewayTelegramDocument(ctx, target, caption, upload)
	grantRefused(telegramConn, "send_document", line)
	return telegramUnwrapUpload(line)
}

// telegramQuietNextCheck returns the earliest minute boundary in (now, now+5m] where telegramQuiet
// becomes false (using real elapsed minutes so DST transitions cannot overshoot a narrow delivery
// window), or now+5m if quiet hours remain active throughout.
func telegramQuietNextCheck(h *contract.TelegramQuietHours, now time.Time) time.Time {
	fallback := now.Add(5 * time.Minute)
	if h == nil {
		return fallback
	}
	base := now.Truncate(time.Minute)
	for i := 1; i <= 5; i++ {
		t := base.Add(time.Duration(i) * time.Minute)
		if !telegramQuiet(h, t) {
			return t
		}
	}
	return fallback
}

func telegramDailySummary(q *Request, now time.Time) error {
	email := ownerEmail(q)
	if email == "" {
		return nil
	}
	owner := q.peopleSnapshot().person(email)
	if owner == nil || !owner.Owner {
		return nil
	}
	tp, err := q.db().TelegramPersonGet(q.ctx(), owner.Email)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	room, err := q.db().TelegramRoomGet(q.ctx(), telegramRoomID(tp.TelegramUserID, 0))
	if errors.Is(err, pgx.ErrNoRows) || err == nil && room.Kind != "private" {
		return nil
	}
	if err != nil {
		return err
	}
	settings, err := personSettings(q, owner.Email)
	if err != nil {
		return err
	}
	if telegramQuiet(settings.TelegramNotify.QuietHours, now) {
		return nil
	}
	loc := dailySummaryLocation(settings)
	slot, slotAt := dailySummarySlotAt(now, loc)
	if now.Before(slotAt) {
		// Before today's 09:00: recover yesterday's daily slot only when there is evidence it was
		// missed/deferred (either an earlier slot was sent and yesterday's was not, or quiet hours
		// covered yesterday's 09:00 after the owner's Telegram account was already linked).
		prevAt := slotAt.AddDate(0, 0, -1)
		prevSlot := prevAt.In(loc).Format("2006-01-02")
		last, _, err := dailySummaryLastSent(q, owner.Email)
		if err != nil {
			return err
		}
		if last != nil {
			if last.Slot >= prevSlot {
				return nil
			}
		} else if !telegramQuiet(settings.TelegramNotify.QuietHours, prevAt) || tp.LinkedAt.After(prevAt) {
			return nil
		}
		slot = prevSlot
	}
	id := dailySummaryPrefix + slot
	_, err = q.db().TelegramOutboxGet(q.ctx(), id)
	if err == nil {
		return nil // already queued, sent, unknown or failed for this daily slot
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	bounds, err := dailySummarySendBounds(q, owner.Email, slot, now, loc)
	if err != nil {
		return err
	}
	summary, err := buildDailySummary(q, owner, settings, bounds, false)
	if err != nil {
		return err
	}
	rendered := formatDailySummaryTelegram(summary, slot, bounds)
	// Always store kind="text" (satisfying telegram_outbox_kind_check); telegramSendDailySummary
	// dispatches send_document when payload.Document is true.
	return telegramOutbox(q, db.TelegramOutboxAddParams{
		ID:      id,
		ChatID:  tp.TelegramUserID,
		Kind:    "text",
		Text:    rendered.htmlText,
		Payload: jsonBytes(rendered.payload),
	})
}

func telegramSendDailySummary(q *Request, now time.Time, c *kitClaim, o db.TelegramOutbox) error {
	if line, ok := c.Result.(contract.CallLine); ok {
		return telegramSettleDailySummary(q, now, o, line)
	}
	if strings.HasPrefix(deref(o.Error), telegramSendInFlight) {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "unknown", Error: ptr("daily summary reply unavailable after interruption"),
		})
	}

	slot := strings.TrimPrefix(o.ID, dailySummaryPrefix)
	email := ownerEmail(q)
	owner := q.peopleSnapshot().person(email)
	if owner == nil || !owner.Owner {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "failed", Error: ptr("owner unavailable"),
		})
	}
	// Revalidate that o.ChatID is still the current owner's linked private chat before rendering or sending.
	tp, err := q.db().TelegramPersonGet(q.ctx(), owner.Email)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID != o.ChatID {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "failed", Error: ptr("recipient chat is no longer the owner's linked Telegram account"),
		})
	}
	if err != nil {
		return err
	}
	room, err := q.db().TelegramRoomGet(q.ctx(), telegramRoomID(o.ChatID, 0))
	if errors.Is(err, pgx.ErrNoRows) || err == nil && room.Kind != "private" {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "failed", Error: ptr("recipient chat is no longer a verified private chat"),
		})
	}
	if err != nil {
		return err
	}
	settings, err := personSettings(q, owner.Email)
	if err != nil {
		return err
	}
	if telegramQuiet(settings.TelegramNotify.QuietHours, now) {
		// Defer in place via work_kit rather than dropping: TelegramOutboxDue skips deferred daily-summary rows
		// so later private messages are not head-of-line blocked, while clamping next_attempt_at to quiet-hours
		// end so narrow delivery windows (e.g. 09:01-09:00) are never overshot.
		return kitSchedule(q, "telegram-send", o.ID, telegramQuietNextCheck(settings.TelegramNotify.QuietHours, now))
	}
	loc := dailySummaryLocation(settings)
	bounds, err := dailySummarySendBounds(q, owner.Email, slot, now, loc)
	if err != nil {
		return err
	}
	summary, err := buildDailySummary(q, owner, settings, bounds, false)
	if err != nil {
		return err
	}
	plainFallback := deref(o.Error) == "html-refused"
	rendered := formatDailySummaryTelegram(summary, slot, bounds)
	sendText := rendered.htmlText
	parseMode := "HTML"
	if plainFallback {
		parseMode = ""
		if rendered.payload.Document {
			sendText = contract.TelegramCaptionText(rendered.htmlText, "HTML")
		} else {
			sendText = dailySummaryPlain(summary)
		}
	}
	payloadBytes := jsonBytes(rendered.payload)
	if err := q.db().TelegramDecisionMediaPrepare(q.ctx(), db.TelegramDecisionMediaPrepareParams{
		ID: o.ID, Text: sendText, Payload: payloadBytes,
	}); err != nil {
		return err
	}
	changed, err := q.db().TelegramOutboxFence(q.ctx(), o.ID)
	if err != nil || changed == 0 {
		return err
	}
	a := q.app
	if rendered.payload.Document {
		fileBytes := []byte(rendered.payload.FullBody)
		sum := sha256.Sum256(fileBytes)
		caption := contract.TelegramPhotoCaption{
			ChatID:    o.ChatID,
			Caption:   sendText,
			ParseMode: parseMode,
		}
		fileName := firstString(rendered.payload.FileName, "daily-summary-"+slot+".txt")
		c.Call = func(ctx context.Context) any {
			return telegramDocumentCall(ctx, a, caption, contract.Upload{
				File:      bytes.NewReader(fileBytes),
				Size:      int64(len(fileBytes)),
				Name:      fileName,
				MediaType: "text/plain",
				Sha256:    hex.EncodeToString(sum[:]),
			})
		}
		return nil
	}
	args := tgArgs{
		ChatID:      o.ChatID,
		Text:        ptr(sendText),
		ParseMode:   parseMode,
		LinkPreview: map[string]bool{"is_disabled": true},
	}
	c.Call = func(ctx context.Context) any {
		return telegramCall(ctx, a, "send_message", args)
	}
	return nil
}

// telegramSettleDailySummary settles a daily summary send without rich-message retries or infinite html-refused loops.
// Provider HTTP 400/403 refusals arrive with Outcome=CallOutcomeError and a Telegram JSON body in line.Output;
// parse the Telegram response first so HTML-parse fallback runs before generic transport retries.
func telegramSettleDailySummary(q *Request, now time.Time, o db.TelegramOutbox, line contract.CallLine) error {
	if line.Outcome == contract.CallOutcomeUnknown {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "unknown", Error: ptr("daily summary send outcome unknown"),
		})
	}
	var resp struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      *struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
		Parameters *struct {
			RetryAfter int64 `json:"retry_after"`
		} `json:"parameters"`
	}
	if len(line.Output) > 0 {
		_ = json.Unmarshal(line.Output, &resp)
	}
	if line.Outcome == contract.CallOutcomeOk && resp.OK && resp.Result != nil && resp.Result.MessageID > 0 {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "sent", TelegramMessageID: &resp.Result.MessageID,
		})
	}
	// Rate limit (429): delegate to normal retry backoff.
	if resp.Parameters != nil && resp.Parameters.RetryAfter > 0 {
		return telegramSent(q, now, o, line, false)
	}
	// Single HTML parse fallback when Telegram rejects HTML entities/tags on the first attempt.
	// Strip the in-flight fence prefix so a second parse refusal after plain-text fallback settles as failed.
	lower := strings.ToLower(resp.Description)
	prevErr := strings.TrimPrefix(deref(o.Error), telegramSendInFlight)
	if prevErr != "html-refused" && (strings.Contains(lower, "can't parse entities") || strings.Contains(lower, "unsupported start tag")) {
		return q.db().TelegramOutboxMarkPlain(q.ctx(), o.ID)
	}
	// Permanent Telegram provider refusal (e.g. HTTP 400/403 with Telegram description): settle as failed immediately
	// so later messages in the same chat are never blocked.
	if resp.Description != "" || line.Outcome == contract.CallOutcomeOk {
		reason := firstString(resp.Description, "Telegram refused daily summary")
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "failed", Error: ptr(reason),
		})
	}
	// Transport / gateway error without a Telegram provider refusal: bounded retry.
	if o.Attempts+1 >= telegramSendAttempts {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
			ID: o.ID, State: "failed", Error: ptr(firstString(deref(line.ErrorCode), "send failed")),
		})
	}
	return telegramSent(q, now, o, line, false)
}

type dailySummaryTelegramRendered struct {
	htmlText string
	payload  dailySummaryOutboxPayload
}

func formatDailySummaryTelegram(summary contract.DailySummaryViewReply, slot string, bounds dailySummaryBounds) dailySummaryTelegramRendered {
	payload := dailySummaryOutboxPayload{
		Slot:        slot,
		WindowStart: bounds.WindowStart.UnixMilli(),
		AsOf:        bounds.WindowEnd.UnixMilli(),
	}
	htmlBody := dailySummaryHTML(summary)
	if len(utf16.Encode([]rune(contract.TelegramCaptionText(htmlBody, "HTML")))) <= telegramChunk && len(htmlBody) <= telegramChunk {
		return dailySummaryTelegramRendered{htmlText: htmlBody, payload: payload}
	}
	payload.Document = true
	payload.FileName = "daily-summary-" + slot + ".txt"
	payload.FullBody = dailySummaryPlain(summary)
	return dailySummaryTelegramRendered{
		htmlText: dailySummaryDocumentCaption(summary),
		payload:  payload,
	}
}

func dailySummaryHasDetails(s contract.DailySummaryViewReply) bool {
	return s.InformationCount != nil && *s.InformationCount > 0 || len(s.OwnerActions) > 0 || len(s.Degraded) > 0 || s.Delivered.Count > 0 || len(s.LostOrStopped) > 0 || len(s.ReviewReplans) > 0
}

func dailySummaryAbsoluteHref(href string) string {
	if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
		return href
	}
	if link := telegramFleetLink(href, ""); link != "" {
		return link
	}
	return ""
}

func dailySummaryHTMLLink(label, href string) string {
	escaped := html.EscapeString(label)
	if full := dailySummaryAbsoluteHref(href); full != "" {
		return fmt.Sprintf(`<a href="%s">%s</a>`, html.EscapeString(full), escaped)
	}
	return escaped
}

func dailySummaryHTML(s contract.DailySummaryViewReply) string {
	if !dailySummaryHasDetails(s) {
		return "Nothing needs you."
	}
	var blocks []string
	blocks = append(blocks, "<b>Daily summary</b>")
	if len(s.OwnerActions) == 0 {
		blocks = append(blocks, "Nothing needs you.")
	} else {
		lines := []string{"<b>Only you</b>"}
		for _, a := range s.OwnerActions {
			lines = append(lines, dailySummaryHTMLLink(a.Text, a.Href))
		}
		if s.MoreActions != nil && s.MoreActions.Count > 0 {
			label := fmt.Sprintf("%d more owner action", s.MoreActions.Count)
			if s.MoreActions.Count != 1 {
				label += "s"
			}
			lines = append(lines, dailySummaryHTMLLink(label, s.MoreActions.Href))
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(s.Degraded) > 0 {
		lines := []string{"<b>Degraded</b>"}
		for _, d := range s.Degraded {
			if d.Since == "Start time unknown" {
				lines = append(lines, html.EscapeString(d.Work+" · "+d.Since))
			} else {
				lines = append(lines, html.EscapeString(d.Work+" since "+d.Since))
			}
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if s.Delivered.Count > 0 {
		lines := []string{fmt.Sprintf("<b>Delivered since the last summary · %d</b>", s.Delivered.Count)}
		for _, r := range s.Delivered.Rows {
			line := html.EscapeString(r.Title)
			if r.Unproven != nil && *r.Unproven {
				line += " · Live check unproven"
			}
			lines = append(lines, line)
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(s.LostOrStopped) > 0 {
		lines := []string{"<b>Lost or stopped</b>"}
		for _, item := range s.LostOrStopped {
			lines = append(lines, html.EscapeString(item.Title+" · "+item.Reason))
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(s.ReviewReplans) > 0 {
		lines := []string{"<b>Review replans</b>"}
		for _, line := range s.ReviewReplans {
			lines = append(lines, html.EscapeString(line))
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if count := s.InformationCount; count != nil && *count > 0 {
		blocks = append(blocks, fmt.Sprintf("<b>Task updates · %d</b>", *count))
	}
	return strings.Join(blocks, "\n\n")
}

func dailySummaryPlain(s contract.DailySummaryViewReply) string {
	if !dailySummaryHasDetails(s) {
		return "Nothing needs you."
	}
	var blocks []string
	blocks = append(blocks, "Daily summary")
	if len(s.OwnerActions) == 0 {
		blocks = append(blocks, "Nothing needs you.")
	} else {
		lines := []string{"Only you"}
		for _, a := range s.OwnerActions {
			if full := dailySummaryAbsoluteHref(a.Href); full != "" {
				lines = append(lines, a.Text+" — "+full)
			} else {
				lines = append(lines, a.Text)
			}
		}
		if s.MoreActions != nil && s.MoreActions.Count > 0 {
			label := fmt.Sprintf("%d more owner action", s.MoreActions.Count)
			if s.MoreActions.Count != 1 {
				label += "s"
			}
			if full := dailySummaryAbsoluteHref(s.MoreActions.Href); full != "" {
				lines = append(lines, label+" — "+full)
			} else {
				lines = append(lines, label)
			}
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(s.Degraded) > 0 {
		lines := []string{"Degraded"}
		for _, d := range s.Degraded {
			if d.Since == "Start time unknown" {
				lines = append(lines, d.Work+" · "+d.Since)
			} else {
				lines = append(lines, d.Work+" since "+d.Since)
			}
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if s.Delivered.Count > 0 {
		lines := []string{fmt.Sprintf("Delivered since the last summary · %d", s.Delivered.Count)}
		for _, r := range s.Delivered.Rows {
			line := r.Title
			if r.Unproven != nil && *r.Unproven {
				line += " · Live check unproven"
			}
			lines = append(lines, line)
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(s.LostOrStopped) > 0 {
		lines := []string{"Lost or stopped"}
		for _, item := range s.LostOrStopped {
			lines = append(lines, item.Title+" · "+item.Reason)
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	if len(s.ReviewReplans) > 0 {
		blocks = append(blocks, "Review replans\n"+strings.Join(s.ReviewReplans, "\n"))
	}
	if count := s.InformationCount; count != nil && *count > 0 {
		blocks = append(blocks, fmt.Sprintf("Task updates · %d", *count))
	}
	return strings.Join(blocks, "\n\n")
}

// dailySummaryDocumentCaption fits within Telegram's 1024 UTF-16 caption limit while preserving owner actions and the Fleet link.
func dailySummaryDocumentCaption(s contract.DailySummaryViewReply) string {
	var lines []string
	lines = append(lines, "<b>Daily summary</b> (full digest attached)")
	if len(s.OwnerActions) == 0 {
		lines = append(lines, "Nothing needs you.")
	} else {
		lines = append(lines, "")
		lines = append(lines, "<b>Only you</b>")
		for _, a := range s.OwnerActions {
			candidate := strings.Join(append(lines, dailySummaryHTMLLink(a.Text, a.Href)), "\n")
			if contract.TelegramCaptionLength(candidate, "HTML") > contract.TelegramCaptionLimit-120 {
				break
			}
			lines = append(lines, dailySummaryHTMLLink(a.Text, a.Href))
		}
		if s.MoreActions != nil && s.MoreActions.Count > 0 {
			label := fmt.Sprintf("%d more owner action", s.MoreActions.Count)
			if s.MoreActions.Count != 1 {
				label += "s"
			}
			candidate := strings.Join(append(lines, dailySummaryHTMLLink(label, s.MoreActions.Href)), "\n")
			if contract.TelegramCaptionLength(candidate, "HTML") <= contract.TelegramCaptionLimit-80 {
				lines = append(lines, dailySummaryHTMLLink(label, s.MoreActions.Href))
			}
		}
	}
	if home := dailySummaryAbsoluteHref("/home"); home != "" {
		lines = append(lines, "")
		lines = append(lines, dailySummaryHTMLLink("Open in Fleet", home))
	}
	out := strings.Join(lines, "\n")
	for contract.TelegramCaptionLength(out, "HTML") > contract.TelegramCaptionLimit && len(lines) > 1 {
		lines = lines[:len(lines)-1]
		out = strings.Join(lines, "\n")
	}
	return out
}
