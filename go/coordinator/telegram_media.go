package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

type telegramDecisionFrame struct {
	ID, Label string
	Dark      bool
	Number    int `json:",omitempty"`
}

func telegramDecisionFrames(q *Request, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, lang string) (map[string][]telegramDecisionFrame, error) {
	frames := map[string][]telegramDecisionFrame{}
	seen := map[string]bool{}
	sealed := map[string]contract.DesignReviewFrame{}
	if data.DesignOffer != nil {
		for _, option := range data.DesignOffer.Request.Options {
			for _, offerCase := range option.Cases {
				for _, frame := range offerCase.Frames {
					sealed[frame.ArtifactId] = frame
				}
			}
		}
	}
	for index, option := range tgChoices(row.Options) {
		for _, id := range data.decisionPreviewIDs(option) {
			if seen[id] {
				continue
			}
			label := fmt.Sprintf("%s %d", say(lang, "decisionFrame", ""), len(frames[option])+1)
			var dark bool
			a, err := q.db().ArtByID(q.ctx(), id)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				// A removed or unavailable original still has an exact Fleet target.
			case err != nil:
				return nil, err
			case deref(a.ProjectID) != row.Project || row.Project == "" || !strings.HasPrefix(strings.ToLower(a.MediaType), "image/"):
				continue
			default:
				name := strings.TrimSuffix(a.Name, path.Ext(a.Name))
				dark = slices.Contains(strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
					return r == '-' || r == '_' || r == ' ' || r == '.'
				}), "dark")
				if row.TaskCode != nil {
					name = strings.TrimPrefix(name, *row.TaskCode+"-"+option+"-")
				}
				if name = telegramCardOptionText(name); name != "" {
					label = name
				}
			}
			if frame, ok := sealed[id]; ok {
				dark = frame.Theme == "dark"
				if errors.Is(err, pgx.ErrNoRows) {
					label = frame.Viewport + " " + frame.Theme
				}
			}
			seen[id] = true
			frames[option] = append(frames[option], telegramDecisionFrame{ID: id, Label: label, Dark: dark, Number: index + 1})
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
	label := strings.NewReplacer("[", "(", "]", ")", "`", "", "*", "", "\\", "").Replace(telegramFrameCaption(frame, lang))
	return "[" + label + "](" + link + ")"
}

func telegramFrameCaption(frame telegramDecisionFrame, lang string) string {
	if frame.Number > 0 {
		return strconv.Itoa(frame.Number) + " · " + telegramCardOptionText(telegramDecisionFrameName(frame.Label, lang))
	}
	// Stored media may already have been acknowledged with its original caption.
	if option, name, ok := strings.Cut(frame.Label, " · "); ok && lang != "" {
		return option + " · " + telegramDecisionFrameName(name, lang)
	}
	return frame.Label
}

func telegramFrameLinkURL(line string) string {
	link := mdLink.FindStringSubmatch(line)
	origin := telegramFleetLink("/results/", "")
	if len(link) == 3 && link[0] == line && origin != "" && strings.HasPrefix(link[2], origin) {
		return link[2]
	}
	return ""
}

func telegramAlbumDeliveredLinks(q *Request, questionID string, chatID int64) (map[string]bool, error) {
	delivered := map[string]bool{}
	o, err := q.db().TelegramOutboxGet(q.ctx(), "qalbum:"+questionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return delivered, nil
	}
	if err != nil || o.State != "sent" || o.ChatID != chatID || o.TelegramMessageID == nil {
		return delivered, err
	}
	var payload telegramDecisionMediaPayload
	if err := json.Unmarshal(o.Payload, &payload); err != nil {
		return nil, err
	}
	if payload.Accepted != nil {
		for _, frame := range payload.Accepted.Frames {
			delivered[telegramFleetLink("/results/", frame.ID)] = true
		}
	}
	delete(delivered, "")
	return delivered, nil
}

func telegramPrepareAlbumCard(q *Request, o *db.TelegramOutbox, questionID string) error {
	album, err := q.db().TelegramOutboxGet(q.ctx(), "qalbum:"+questionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var media telegramDecisionMediaPayload
	if json.Unmarshal(album.Payload, &media) != nil || media.CardID != "" {
		return nil
	}
	// Cards queued by older coordinators may contain raw draft links, with or without a sent album.
	row, data, _, err := telegramPrivateDecision(q, questionID, false)
	if err != nil {
		return err
	}
	exclude := map[string]bool{}
	for _, frame := range media.Frames {
		if !telegramOfferedFrame(row, data, frame.ID) {
			exclude[telegramFleetLink("/results/", frame.ID)] = true
		}
	}
	if album.State == "sent" && album.ChatID == o.ChatID && album.TelegramMessageID != nil && media.Accepted != nil {
		for _, frame := range media.Accepted.Frames {
			exclude[telegramFleetLink("/results/", frame.ID)] = true
		}
	}
	lines := strings.Split(o.Text, "\n")
	kept := slices.DeleteFunc(lines, func(line string) bool {
		if url := telegramFrameLinkURL(line); url != "" {
			drop := exclude[url]
			exclude[url] = true
			return drop
		}
		return false
	})
	if len(kept) == len(lines) {
		return nil
	}
	o.Text = strings.Join(kept, "\n")
	return q.db().TelegramDecisionMediaPrepare(q.ctx(), db.TelegramDecisionMediaPrepareParams{
		ID: o.ID, Text: o.Text, Payload: o.Payload,
	})
}

func telegramDecisionDeliveredLinks(q *Request, questionID string, chatID, messageID int64) (map[string]bool, bool, error) {
	photos, err := q.db().TelegramDecisionPhotoDeliveries(q.ctx(), db.TelegramDecisionPhotoDeliveriesParams{
		QuestionID: questionID, ChatID: chatID, ReplyTo: &messageID,
	})
	if err != nil {
		return nil, false, err
	}
	delivered, err := telegramAlbumDeliveredLinks(q, questionID, chatID)
	if err != nil {
		return nil, false, err
	}
	complete := true
	for _, photo := range photos {
		if photo.State == "pending" {
			complete = false
		}
		var acknowledged struct {
			ArtifactID string `json:"artifactId"`
			Caption    string `json:"caption"`
		}
		if photo.State == "sent" && photo.TelegramMessageID != nil && json.Unmarshal(photo.Payload, &acknowledged) == nil &&
			acknowledged.ArtifactID != "" && acknowledged.Caption != "" && acknowledged.Caption == clip(photo.Text, 300) {
			delivered[telegramFleetLink("/results/", acknowledged.ArtifactID)] = true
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
			return delivered[telegramFleetLink("/results/", frame.ID)]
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
		remaining := slices.DeleteFunc(lines, func(line string) bool { return delivered[telegramFrameLinkURL(line)] })
		edit.Text, edit.Payload = strings.Join(remaining, "\n"), card.Payload
		var keys tgMarkup
		buttonsRemoved := false
		if json.Unmarshal(card.Payload, &keys) == nil {
			before := len(keys.InlineKeyboard)
			keys.InlineKeyboard = slices.DeleteFunc(keys.InlineKeyboard, func(buttons []map[string]string) bool {
				return len(buttons) == 1 && delivered[buttons[0]["url"]]
			})
			buttonsRemoved = before != len(keys.InlineKeyboard)
			if buttonsRemoved {
				edit.Payload = jsonBytes(keys)
			}
		}
		if len(remaining) == len(lines) && !buttonsRemoved {
			return false, nil
		}
		if strings.TrimSpace(edit.Text) == "" {
			// Telegram cannot edit a text message to an empty body.
			person, err := q.db().TelegramPersonByUser(q.ctx(), edit.ChatID)
			if err != nil {
				return false, err
			}
			edit.Text = say(person.Language, "decisionPhotosInReplies", "")
		}
		return true, q.db().TelegramDecisionMediaPrepare(q.ctx(), db.TelegramDecisionMediaPrepareParams{
			ID: edit.ID, Text: edit.Text, Payload: edit.Payload,
		})
	}
	return false, nil
}

func telegramMediaCardFallback(text string, payload []byte) (string, []byte) {
	var keys tgMarkup
	if json.Unmarshal(payload, &keys) != nil {
		return text, payload
	}
	origin := telegramFleetLink("/results/", "")
	if origin == "" {
		return text, payload
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	var frameRows [][]map[string]string
	for _, line := range lines {
		link := mdLink.FindStringSubmatch(line)
		if len(link) == 3 && link[0] == line && strings.HasPrefix(link[2], origin) {
			frameRows = append(frameRows, []map[string]string{{"text": link[1], "url": link[2]}})
		} else {
			kept = append(kept, line)
		}
	}
	if len(frameRows) == 0 {
		return telegramFitMediaCard(kept), payload
	}
	last := len(keys.InlineKeyboard)
	if last > 0 && slices.ContainsFunc(keys.InlineKeyboard[last-1], func(button map[string]string) bool {
		return button["text"] == say("ru", "decisionOpen", "") || button["text"] == say("en", "decisionOpen", "")
	}) {
		last--
	}
	keys.InlineKeyboard = slices.Insert(keys.InlineKeyboard, last, frameRows...)
	return telegramFitMediaCard(kept), jsonBytes(keys)
}

func telegramFitMediaCard(lines []string) string {
	body := strings.Join(lines, "\n")
	size := len([]rune(tgPlain(body)))
	if size <= telegramChunk {
		return body
	}
	// Long wait lists have a full copy behind the question link. Keep as many complete codes as fit in the preview.
	for i, line := range lines {
		if strings.HasPrefix(line, say("en", "decisionWaiting", "")) || strings.HasPrefix(line, say("ru", "decisionWaiting", "")) {
			available := len([]rune(line)) - (size - telegramChunk)
			lines[i] = ""
			if available > 0 {
				lines[i] = telegramCardExcerpt(line, available)
			}
			break
		}
	}
	body = strings.Join(lines, "\n")
	if len([]rune(tgPlain(body))) > telegramChunk {
		// Older offers can contain unbounded context. Keep a word-safe preview with the original actions and links.
		return telegramCardExcerpt(tgPlain(body), telegramChunk)
	}
	return body
}

func telegramQueueDecisionMedia(q *Request, cardID string, row db.TelegramPrivateDecisionsRow, data telegramDecisionData, chat int64, lang string) error {
	if data.ProductChoice == nil && data.DesignOffer == nil {
		return nil
	}
	byOption, err := telegramDecisionFrames(q, row, data, lang)
	if err != nil {
		return err
	}
	var frames []telegramDecisionFrame
	for _, option := range tgChoices(row.Options) {
		frames = append(frames, byOption[option]...)
	}
	if len(frames) == 0 {
		return nil
	}
	slices.SortStableFunc(frames, func(a, b telegramDecisionFrame) int {
		switch {
		case a.Dark == b.Dark:
			return 0
		case a.Dark:
			return -1
		default:
			return 1
		}
	})
	return telegramOutbox(q, db.TelegramOutboxAddParams{
		ID: "qalbum:" + row.ID, ChatID: chat, Kind: "photo",
		Payload: jsonBytes(telegramDecisionMediaPayload{CardID: cardID, Frames: frames}),
	})
}

type telegramDecisionMediaPayload struct {
	CardID   string                  `json:"cardId,omitempty"`
	Frames   []telegramDecisionFrame `json:"frames"`
	Accepted *telegramAcceptedMedia  `json:"accepted,omitempty"`
}

type telegramMediaUploadFrame struct {
	artifact db.Artifact
	source   telegramDecisionFrame
	caption  string
}

type telegramMediaResult struct {
	replyTo int64
	line    contract.CallLine
	frames  []telegramMediaUploadFrame
}

func telegramSendDecisionMedia(q *Request, now time.Time, c *kitClaim, o db.TelegramOutbox) error {
	if result, ok := c.Result.(telegramMediaResult); ok {
		return telegramSettleDecisionMedia(q, now, o, result)
	}
	settle := func(state, reason string) error {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: o.ID, State: state, Error: &reason})
	}
	if strings.HasPrefix(deref(o.Error), telegramSendInFlight) {
		return settle("unknown", "decision media reply unavailable after interruption")
	}
	id := strings.TrimPrefix(o.ID, "qalbum:")
	allowed, err := telegramPrivateSendAllowed(q, o, id, now)
	if err != nil {
		return err
	}
	if !allowed {
		// A question can become due again after quiet hours. Drop an unattempted item so it can be queued with its card.
		return q.db().TelegramPrivateMediaPairDrop(q.ctx(), db.TelegramPrivateMediaPairDropParams{
			ChatID: o.ChatID, QuestionID: id,
		})
	}
	row, data, _, err := telegramPrivateDecision(q, id, true)
	if err != nil {
		return err
	}
	var payload telegramDecisionMediaPayload
	if json.Unmarshal(o.Payload, &payload) != nil {
		return settle("failed", "invalid decision media")
	}
	card, err := q.db().TelegramOutboxGet(q.ctx(), firstString(payload.CardID, row.CardID))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	replyTo := deref64(card.TelegramMessageID)
	if card.State != "sent" || card.ChatID != o.ChatID || replyTo <= 0 {
		return settle("failed", "no acknowledged decision card for media reply")
	}
	person, err := q.db().TelegramPersonByUser(q.ctx(), o.ChatID)
	if err != nil {
		return err
	}
	var frames []telegramMediaUploadFrame
	numbers := telegramDecisionFrameNumbers(row, data)
	seen := map[string]bool{}
	for _, frame := range payload.Frames {
		if seen[frame.ID] || numbers[frame.ID] == 0 {
			continue
		}
		a, err := q.db().ArtByID(q.ctx(), frame.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if telegramPhotoArtifact(row.Project, a) {
			if frame.Number == 0 {
				if _, name, ok := strings.Cut(frame.Label, " · "); ok {
					frame.Label = name
				}
				frame.Number = numbers[frame.ID]
			}
			seen[frame.ID] = true
			frames = append(frames, telegramMediaUploadFrame{a, frame, clip(telegramFrameCaption(frame, person.Language), 300)})
		}
	}
	if len(frames) == 0 {
		return settle("failed", "no available decision photos")
	}
	changed, err := q.db().TelegramOutboxFence(q.ctx(), o.ID)
	if err != nil || changed == 0 {
		return err
	}
	app := q.app
	c.Call = func(ctx context.Context) any {
		result := telegramUploadDecisionMedia(ctx, app, o.ChatID, replyTo, frames)
		result.replyTo = replyTo
		return result
	}
	return nil
}

func telegramDecisionFrameNumbers(row db.TelegramPrivateDecisionsRow, data telegramDecisionData) map[string]int {
	numbers := map[string]int{}
	for i, option := range tgChoices(row.Options) {
		for _, id := range data.decisionPreviewIDs(option) {
			if numbers[id] == 0 {
				numbers[id] = i + 1
			}
		}
	}
	return numbers
}

func telegramOfferedFrame(row db.TelegramPrivateDecisionsRow, data telegramDecisionData, id string) bool {
	for _, option := range tgChoices(row.Options) {
		if slices.Contains(data.decisionPreviewIDs(option), id) {
			return true
		}
	}
	return false
}

func telegramPhotoArtifact(project string, a db.Artifact) bool {
	return project != "" && deref(a.ProjectID) == project && a.State == "stored" && a.Size > 0 &&
		a.Size <= contract.TelegramPhotoBytes && (a.MediaType == "image/png" || a.MediaType == "image/jpeg")
}

var telegramReadDecisionPhoto = artifactBytes

var telegramUploadDecisionMedia = func(ctx context.Context, app *App, chat, replyTo int64, frames []telegramMediaUploadFrame) telegramMediaResult {
	var photos []contract.TelegramMediaPhoto
	var offered []telegramMediaUploadFrame
	var only db.Artifact
	for _, frame := range frames {
		data, err := telegramReadDecisionPhoto(ctx, app, frame.artifact.ID, contract.TelegramPhotoBytes)
		if err != nil || int64(len(data)) != frame.artifact.Size {
			continue
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != frame.artifact.ContentHash {
			continue
		}
		photos = append(photos, contract.TelegramMediaPhoto{
			Caption: frame.caption, MediaType: frame.artifact.MediaType, Data: data,
		})
		offered = append(offered, frame)
		only = frame.artifact
		if len(photos) == contract.TelegramMediaGroupPhotos {
			break // Telegram allows one album of at most ten photos. Other frames keep their named links.
		}
	}
	if len(photos) == 0 {
		return telegramMediaResult{line: contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("decision-frame-read")}}
	}
	token, release, err := readTokenFor(ctx, app, telegramConn, "")
	if err != nil {
		return telegramMediaResult{line: contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("no-token")}}
	}
	defer release()
	target := gatewayTarget(token, false)
	var line contract.CallLine
	if len(photos) == 1 {
		photo := photos[0]
		line = contract.GatewayTelegramPhoto(ctx, target, chat, replyTo, photo.Caption, contract.Upload{
			File: bytes.NewReader(photo.Data), Size: int64(len(photo.Data)), Name: contract.SafeName(only.Name),
			MediaType: photo.MediaType, Sha256: only.ContentHash,
		})
	} else {
		line = contract.GatewayTelegramMediaGroup(ctx, target, chat, replyTo, photos)
	}
	grantRefused(telegramConn, "send_photo", line)
	return telegramMediaResult{line: telegramUnwrapUpload(line), frames: offered}
}

func telegramSettleDecisionMedia(q *Request, now time.Time, o db.TelegramOutbox, result telegramMediaResult) error {
	r, err := tgParse(result.line)
	if err == nil {
		if accepted := telegramMediaAcknowledgment(r.Result, len(result.frames), o.ChatID); len(accepted.MessageIDs) != 0 {
			for i, frame := range result.frames {
				if frame.caption != "" && accepted.Captions[i] == frame.caption {
					accepted.Frames = append(accepted.Frames, frame.source)
				}
			}
			o.ReplyTo = &result.replyTo
			if err := q.db().TelegramMediaAccepted(q.ctx(), db.TelegramMediaAcceptedParams{
				ID: o.ID, MessageID: &accepted.MessageIDs[0], ReplyTo: o.ReplyTo, Accepted: jsonBytes(accepted),
			}); err != nil {
				return err
			}
			return telegramDecisionPhotoSettled(q, o, strings.TrimPrefix(o.ID, "qalbum:"))
		}
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: o.ID, State: "unknown",
			Error: ptr("incomplete decision media acknowledgment")})
	}
	if deref(result.line.ErrorCode) == "http-429" && r.Parameters.RetryAfter > 0 {
		if err := q.db().TelegramOutboxRestoreFormat(q.ctx(), db.TelegramOutboxRestoreFormatParams{ID: o.ID}); err != nil {
			return err
		}
		return kitSchedule(q, "telegram-send", o.ID, now.Add(time.Duration(r.Parameters.RetryAfter)*time.Second))
	}
	state := "failed"
	if result.line.Outcome == contract.CallOutcomeUnknown {
		state = "unknown"
	}
	return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: o.ID, State: state, Error: ptr(err.Error())})
}

type telegramAcceptedMedia struct {
	MessageIDs []int64                 `json:"messageIds"`
	Captions   []string                `json:"captions"`
	GroupID    string                  `json:"groupId,omitempty"`
	Frames     []telegramDecisionFrame `json:"frames,omitempty"`
}

func telegramMediaAcknowledgment(raw json.RawMessage, count int, chat int64) telegramAcceptedMedia {
	type message struct {
		MessageID int64             `json:"message_id"`
		Group     string            `json:"media_group_id"`
		Caption   string            `json:"caption"`
		Photo     []json.RawMessage `json:"photo"`
		Chat      tgChat            `json:"chat"`
	}
	var messages []message
	if count == 1 {
		var single message
		if json.Unmarshal(raw, &single) != nil {
			return telegramAcceptedMedia{}
		}
		messages = []message{single}
	} else if json.Unmarshal(raw, &messages) != nil || len(messages) != count || count < 2 || messages[0].Group == "" {
		return telegramAcceptedMedia{}
	}
	accepted := telegramAcceptedMedia{GroupID: messages[0].Group}
	for _, m := range messages {
		if m.MessageID <= 0 || m.Chat.ID != chat || m.Chat.Type != "private" || len(m.Photo) == 0 ||
			m.Group != accepted.GroupID || slices.Contains(accepted.MessageIDs, m.MessageID) {
			return telegramAcceptedMedia{}
		}
		accepted.MessageIDs = append(accepted.MessageIDs, m.MessageID)
		accepted.Captions = append(accepted.Captions, m.Caption)
	}
	return accepted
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
	if !telegramPhotoArtifact(row.Project, a) {
		return fallback("decision frame unavailable as a photo")
	}
	app := q.app
	c.Call = func(ctx context.Context) any { return telegramUploadPhoto(ctx, app, o, a) }
	return nil
}

var telegramUploadPhoto = func(ctx context.Context, app *App, o db.TelegramOutbox, a db.Artifact) contract.CallLine {
	data, err := artifactBytes(ctx, app, a.ID, contract.TelegramPhotoBytes)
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
	return telegramUnwrapUpload(line)
}

func telegramUnwrapUpload(line contract.CallLine) contract.CallLine {
	if line.Outcome == contract.CallOutcomeOk {
		var result struct {
			Reply json.RawMessage `json:"reply"`
		}
		_ = json.Unmarshal(line.Output, &result)
		line.Output = result.Reply
	}
	return line
}
