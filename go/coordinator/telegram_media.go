package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const telegramPhotoLimit = 10_000_000 // Bot API sendPhoto limit

type telegramDecisionFrame struct {
	ID, Label string
}

func telegramDecisionFrames(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, lang string) (map[string][]telegramDecisionFrame, error) {
	frames := map[string][]telegramDecisionFrame{}
	for _, option := range tgChoices(row.Options) {
		labelOption := decisionCardCopy(option)
		ids := data.decisionDrafts(option)
		if data.ProductChoice != nil {
			ids = append(slices.Clone(data.ProductChoice.OptionDetails[option].ImageArtifactIds), ids...)
		}
		for i, id := range unique(ids) {
			label := fmt.Sprintf("%s · %s %d", labelOption, say(lang, "decisionFrame", ""), i+1)
			a, err := q.db().ArtByID(q.ctx(), id)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				// A removed or unavailable original still has an exact Fleet target.
			case err != nil:
				return nil, err
			case deref(a.ProjectID) != row.Project || row.Project == "":
				continue
			default:
				name := strings.TrimSuffix(a.Name, path.Ext(a.Name))
				if row.TaskCode != nil {
					name = strings.TrimPrefix(name, *row.TaskCode+"-"+option+"-")
				}
				if name = telegramCardText(strings.Join(strings.Fields(name), " "), lang); name != "" {
					label = labelOption + " · " + name
				}
			}
			frames[option] = append(frames[option], telegramDecisionFrame{ID: id, Label: label})
		}
	}
	return frames, nil
}

func telegramDecisionFrameName(name, lang string) string {
	at := strings.LastIndexByte(name, '-')
	if at < 0 {
		return name
	}
	stem, theme := name[:at], name[at+1:]
	if theme != "dark" && theme != "light" {
		return name
	}
	at = strings.LastIndexByte(stem, '-')
	device := stem[at+1:]
	if device != "desktop" && device != "mobile" {
		return name
	}
	if lang == "ru" {
		device = map[string]string{"desktop": "Компьютер", "mobile": "Телефон"}[device]
		theme = map[string]string{"dark": "тёмная тема", "light": "светлая тема"}[theme]
	}
	if at < 0 {
		return device + ", " + theme
	}
	return device + ", " + theme + " · " + strings.NewReplacer("-", " ", "_", " ").Replace(stem[:at])
}

func appendDecisionArtifactLinks(lines []string, frames []telegramDecisionFrame, lang string) []string {
	for _, frame := range frames {
		if line := telegramDecisionFrameLink(frame, lang); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func telegramDecisionFrameLink(frame telegramDecisionFrame, lang string) string {
	link := telegramFleetLink("/results/", frame.ID)
	if link == "" {
		return ""
	}
	label := frame.Label
	if option, name, ok := strings.Cut(label, " · "); ok && lang != "" {
		label = option + " · " + telegramDecisionFrameName(name, lang)
	}
	label = strings.NewReplacer("[", "(", "]", ")", "`", "", "*", "", "\\", "").Replace(label)
	return "[" + label + "](" + link + ")"
}

func telegramDecisionDeliveredLinks(q *Request, questionID string, chatID, messageID int64) (map[string]bool, bool, error) {
	photos, err := q.db().TelegramDecisionPhotoDeliveries(q.ctx(), db.TelegramDecisionPhotoDeliveriesParams{
		QuestionID: questionID, ChatID: chatID, ReplyTo: &messageID,
	})
	if err != nil {
		return nil, false, err
	}
	delivered, complete := map[string]bool{}, true
	for _, photo := range photos {
		if photo.State == "pending" {
			complete = false
		}
		var id string
		if photo.State == "sent" && photo.TelegramMessageID != nil && json.Unmarshal(photo.Payload, &id) == nil {
			frame := telegramDecisionFrame{ID: id, Label: photo.Text}
			// Match the caption's frame in both localized links and cards queued before this change.
			for _, lang := range []string{"", "en", "ru"} {
				delivered[telegramDecisionFrameLink(frame, lang)] = true
			}
		}
	}
	delete(delivered, "")
	return delivered, complete, nil
}

func telegramDecisionFallbackFrames(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, lang string) (map[string][]telegramDecisionFrame, error) {
	frames, err := telegramDecisionFrames(q, row, data, lang)
	if err != nil || len(frames) == 0 || row.Pushed != "sent" {
		return frames, err
	}
	card, err := q.db().TelegramOutboxGet(q.ctx(), row.CardID)
	if err != nil || card.TelegramMessageID == nil {
		return frames, err
	}
	delivered, _, err := telegramDecisionDeliveredLinks(q, row.ID, card.ChatID, *card.TelegramMessageID)
	if err != nil {
		return nil, err
	}
	for option, list := range frames {
		frames[option] = slices.DeleteFunc(list, func(frame telegramDecisionFrame) bool {
			return delivered[telegramDecisionFrameLink(frame, lang)]
		})
	}
	return frames, nil
}

func telegramDecisionPhotoSettled(q *Request, o db.TelegramOutbox, questionID string) error {
	if o.ReplyTo == nil {
		return nil
	}
	delivered, complete, err := telegramDecisionDeliveredLinks(q, questionID, o.ChatID, *o.ReplyTo)
	if err != nil || !complete || len(delivered) == 0 {
		return err
	}
	cards, err := q.db().TelegramCardDeliveries(q.ctx(), db.TelegramCardDeliveriesParams{ChatID: o.ChatID, QuestionID: questionID})
	if err != nil {
		return err
	}
	primary := ""
	for _, card := range cards {
		if card.TelegramMessageID != nil && *card.TelegramMessageID == *o.ReplyTo {
			primary = card.ID
			break
		}
	}
	if primary == "" {
		return nil
	}
	for _, card := range cards {
		if card.State != "sent" || card.TelegramMessageID == nil {
			continue
		}
		// HTML fallback may have split the original card across several messages.
		part, _ := strings.CutPrefix(card.ID, primary+":")
		if _, err := strconv.Atoi(part); card.ID != primary && err != nil {
			continue
		}
		// Prepare against the latest accepted text when the edit reaches the front of the chat queue.
		if err := telegramOutbox(q, db.TelegramOutboxAddParams{
			ID: fmt.Sprintf("qmedia:%s:%d", questionID, *card.TelegramMessageID), ChatID: o.ChatID, Kind: "edit",
			ReplyTo: o.ReplyTo, EditMessageID: card.TelegramMessageID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func telegramDecisionMediaEdit(q *Request, edit *db.TelegramOutbox, questionID string) (bool, error) {
	if edit.EditMessageID == nil || edit.ReplyTo == nil {
		return false, nil
	}
	cards, err := q.db().TelegramCardDeliveries(q.ctx(), db.TelegramCardDeliveriesParams{ChatID: edit.ChatID, QuestionID: questionID})
	if err != nil {
		return false, err
	}
	for _, card := range cards {
		if card.State != "sent" || card.TelegramMessageID == nil || *card.TelegramMessageID != *edit.EditMessageID {
			continue
		}
		delivered, _, err := telegramDecisionDeliveredLinks(q, questionID, edit.ChatID, *edit.ReplyTo)
		if err != nil {
			return false, err
		}
		lines := strings.Split(card.Text, "\n")
		remaining := slices.DeleteFunc(lines, func(line string) bool { return delivered[line] })
		if len(remaining) == len(lines) {
			return false, nil
		}
		edit.Text, edit.Payload = strings.Join(remaining, "\n"), card.Payload
		if strings.TrimSpace(edit.Text) == "" {
			// Telegram cannot edit a text message to an empty body.
			person, err := q.db().TelegramPersonByUser(q.ctx(), edit.ChatID)
			if err != nil {
				return false, err
			}
			edit.Text = say(person.Language, "decisionPhotosInReplies", "")
		}
		return true, q.db().TelegramDecisionMediaEditPrepare(q.ctx(), db.TelegramDecisionMediaEditPrepareParams{
			ID: edit.ID, Text: edit.Text, Payload: edit.Payload,
		})
	}
	return false, nil
}

func telegramQueueDecisionPhotos(q *Request, card db.TelegramOutbox, questionID string, messageID int64) error {
	row, data, _, err := telegramPrivateDecision(q, questionID, true)
	if err != nil || data.ProductChoice == nil && data.DesignOffer == nil {
		return err
	}
	tp, err := q.db().TelegramPersonByUser(q.ctx(), card.ChatID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	frames, err := telegramDecisionFrames(q, row, data, tp.Language)
	if err != nil {
		return err
	}
	for i, option := range tgChoices(row.Options) {
		for j, frame := range frames[option] {
			if err := telegramOutbox(q, db.TelegramOutboxAddParams{
				ID: fmt.Sprintf("qphoto:%s:%d:%d", questionID, i, j), ChatID: card.ChatID,
				Kind: "photo", ReplyTo: &messageID, Text: frame.Label, Payload: jsonBytes(frame.ID),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func telegramDecisionPhoto(q *Request, now time.Time, c *kitClaim, o db.TelegramOutbox) error {
	_, ref, _ := strings.Cut(o.ID, ":")
	id, _, _ := strings.Cut(ref, ":")
	fallback := func(reason string) error {
		if err := q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: o.ID, State: "failed", Error: &reason}); err != nil {
			return err
		}
		return telegramDecisionPhotoSettled(q, o, id)
	}
	allowed, err := telegramPrivateSendAllowed(q, o, id, now)
	if err != nil {
		return err
	}
	if !allowed {
		return fallback("decision media no longer deliverable")
	}
	var artifactID string
	if json.Unmarshal(o.Payload, &artifactID) != nil || o.ReplyTo == nil {
		return fallback("invalid decision media")
	}
	row, _, _, err := telegramPrivateDecision(q, id, true)
	if err != nil {
		return err
	}
	a, err := q.db().ArtByID(q.ctx(), artifactID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fallback("decision frame unavailable")
	}
	if err != nil {
		return err
	}
	if row.Project == "" || deref(a.ProjectID) != row.Project || a.State != "stored" || a.Size <= 0 || a.Size > telegramPhotoLimit ||
		a.MediaType != "image/png" && a.MediaType != "image/jpeg" {
		return fallback("decision frame unavailable as a photo")
	}
	app := q.app
	c.Call = func(ctx context.Context) any { return telegramUploadPhoto(ctx, app, o, a) }
	return nil
}

var telegramUploadPhoto = func(ctx context.Context, app *App, o db.TelegramOutbox, a db.Artifact) contract.CallLine {
	data, err := artifactBytes(ctx, app, a.ID, telegramPhotoLimit)
	if err != nil {
		return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("decision-frame-read")}
	}
	token, release, err := readTokenFor(ctx, app, telegramConn, "")
	if err != nil {
		return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("no-token")}
	}
	defer release()
	line := contract.GatewayTelegramPhoto(ctx, gatewayTarget(token, false), o.ChatID, *o.ReplyTo, clip(o.Text, 300),
		contract.Upload{File: bytes.NewReader(data), Size: int64(len(data)), Name: contract.SafeName(a.Name),
			MediaType: a.MediaType, Sha256: a.ContentHash})
	grantRefused(telegramConn, "send_photo", line)
	if line.Outcome == contract.CallOutcomeOk {
		var result struct {
			Reply json.RawMessage `json:"reply"`
		}
		_ = json.Unmarshal(line.Output, &result)
		line.Output = result.Reply
	}
	return line
}
