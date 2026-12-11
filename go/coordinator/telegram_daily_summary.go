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
	loc := dailySummaryLocation(settings.TelegramNotify)
	slot, slotAt := dailySummarySlotAt(now, loc)
	if now.Before(slotAt) || telegramQuiet(settings.TelegramNotify.QuietHours, now) {
		return nil
	}
	id := dailySummaryPrefix + slot
	_, err = q.db().TelegramOutboxGet(q.ctx(), id)
	if err == nil {
		return nil // already queued, sent, unknown or failed for this daily slot
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	bounds, err := dailySummarySendBounds(q, owner.Email, now, loc)
	if err != nil {
		return err
	}
	summary, err := buildDailySummary(q, owner, settings, bounds)
	if err != nil {
		return err
	}
	rendered := formatDailySummaryTelegram(summary, slot, bounds)
	kind := "text"
	if rendered.payload.Document {
		kind = "document"
	}
	return telegramOutbox(q, db.TelegramOutboxAddParams{
		ID:      id,
		ChatID:  tp.TelegramUserID,
		Kind:    kind,
		Text:    rendered.htmlText,
		Payload: jsonBytes(rendered.payload),
	})
}

func telegramSendDailySummary(q *Request, now time.Time, c *kitClaim, o db.TelegramOutbox) error {
	if line, ok := c.Result.(contract.CallLine); ok {
		return telegramSent(q, now, o, line, false)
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
	settings, err := personSettings(q, owner.Email)
	if err != nil {
		return err
	}
	if telegramQuiet(settings.TelegramNotify.QuietHours, now) {
		return nil
	}
	loc := dailySummaryLocation(settings.TelegramNotify)
	bounds, err := dailySummarySendBounds(q, owner.Email, now, loc)
	if err != nil {
		return err
	}
	summary, err := buildDailySummary(q, owner, settings, bounds)
	if err != nil {
		return err
	}
	rendered := formatDailySummaryTelegram(summary, slot, bounds)
	payloadBytes := jsonBytes(rendered.payload)
	if err := q.db().TelegramDecisionMediaPrepare(q.ctx(), db.TelegramDecisionMediaPrepareParams{
		ID: o.ID, Text: rendered.htmlText, Payload: payloadBytes,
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
			Caption:   rendered.htmlText,
			ParseMode: "HTML",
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
		Text:        ptr(rendered.htmlText),
		ParseMode:   "HTML",
		LinkPreview: map[string]bool{"is_disabled": true},
	}
	c.Call = func(ctx context.Context) any {
		return telegramCall(ctx, a, "send_message", args)
	}
	return nil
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
	return len(s.OwnerActions) > 0 || len(s.Degraded) > 0 || s.Delivered.Count > 0 || len(s.LostOrStopped) > 0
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
