package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"image"
	_ "image/jpeg" // Register both retained preview formats for image.Decode.
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type telegramPhotoCardPayload struct {
	tgMarkup
	Frames       []telegramDecisionFrame        `json:"frames,omitempty"`
	Presentation *contract.TelegramPhotoCaption `json:"presentation,omitempty"`
}

type telegramPhotoCardResult struct {
	line         contract.CallLine
	frames       []telegramDecisionFrame
	fallback     bool
	presentation *contract.TelegramPhotoCaption
}

type telegramPhotoEditResult struct {
	line         contract.CallLine
	presentation *contract.TelegramPhotoCaption
	revision     string
}

func telegramPhotoCardOriginal(q *Request, chat int64, message *int64) (db.TelegramOutbox, error) {
	if message == nil {
		return db.TelegramOutbox{}, nil
	}
	ref, err := q.db().TelegramQuestionMessage(q.ctx(), db.TelegramQuestionMessageParams{ChatID: chat, TelegramMessageID: message})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !telegramPrivateCardID(ref.ID) {
		return db.TelegramOutbox{}, nil
	}
	if err != nil {
		return db.TelegramOutbox{}, err
	}
	return q.db().TelegramOutboxGet(q.ctx(), ref.ID)
}

func telegramFrameTap(q *Request, now time.Time, updateID string, cb *tgCallback, questionID, value string) error {
	index, err := strconv.Atoi(value)
	if err != nil || index < 0 || cb.Message == nil || cb.Message.Chat.Type != "private" || cb.Message.Chat.ID != cb.From.ID {
		return telegramDone(q, updateID, "tap-ignored", "")
	}
	original, err := telegramPhotoCardOriginal(q, cb.From.ID, &cb.Message.MessageID)
	if err != nil {
		return err
	}
	edit := db.TelegramOutbox{ID: "qframe:" + questionID + ":" + updateID, ChatID: cb.From.ID, Kind: "edit"}
	var payload telegramPhotoCardPayload
	id, _, _ := strings.Cut(strings.TrimPrefix(original.ID, "qp:"), ":")
	if original.Kind != "photo" || id != questionID || json.Unmarshal(original.Payload, &payload) != nil ||
		len(payload.Frames) < 2 || index > len(payload.Frames) {
		return telegramDone(q, updateID, "tap-stale", "")
	}
	allowed, err := telegramPrivateSendAllowed(q, edit, questionID, now)
	if err != nil {
		return err
	}
	if !allowed {
		return telegramDone(q, updateID, "tap-stale", "")
	}
	if err := telegramOutbox(q, db.TelegramOutboxAddParams{ID: edit.ID, ChatID: edit.ChatID, Kind: edit.Kind,
		EditMessageID: &cb.Message.MessageID, Payload: jsonBytes(index)}); err != nil {
		return err
	}
	return telegramDone(q, updateID, "tap-frame", "")
}

func telegramSendPhotoCard(q *Request, now time.Time, c *kitClaim, o db.TelegramOutbox, questionID string) error {
	var payload telegramPhotoCardPayload
	if err := json.Unmarshal(o.Payload, &payload); err != nil {
		return err
	}
	if result, ok := c.Result.(telegramPhotoCardResult); ok {
		r, sendErr := tgParse(result.line)
		code := deref(result.line.ErrorCode)
		plain := strings.TrimPrefix(deref(o.Error), telegramSendInFlight) == "html-refused"
		retryPlain := !plain && strings.Contains(r.Description, "can't parse entities")
		rejectedPhoto := result.line.Outcome == contract.CallOutcomeError &&
			(code == "http-400" && !retryPlain || code == "http-413" || code == "file-too-large")
		if result.fallback || rejectedPhoto {
			if err := q.db().TelegramPhotoCardFallback(q.ctx(), db.TelegramPhotoCardFallbackParams{ID: o.ID, Payload: jsonBytes(payload.tgMarkup)}); err != nil {
				return err
			}
			return kitSchedule(q, "telegram-send", o.ID, now)
		}
		if sendErr == nil {
			if len(telegramMediaAcknowledgment(r.Result, 1, o.ChatID).MessageIDs) == 0 {
				return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{
					ID: o.ID, State: "unknown", Error: ptr("incomplete photo card acknowledgment"),
				})
			}
			payload.Frames, payload.Presentation = result.frames, result.presentation
			if err := telegramRememberPhotoPresentation(q, o, payload); err != nil {
				return err
			}
		}
		return telegramSent(q, now, o, result.line, false)
	}
	framed, err := telegramAvailableCardFrames(q, questionID, payload.Frames)
	if err != nil {
		return err
	}
	person, err := q.db().TelegramPersonByUser(q.ctx(), o.ChatID)
	if err != nil {
		return err
	}
	changed, err := q.db().TelegramOutboxFence(q.ctx(), o.ID)
	if err != nil || changed == 0 {
		return err
	}
	app := q.app
	c.Call = func(ctx context.Context) any {
		upload, frames := telegramCardPhoto(ctx, app, framed)
		if len(frames) == 0 {
			return telegramPhotoCardResult{fallback: true}
		}
		caption := telegramPhotoPresentation(o, payload.tgMarkup, frames, questionID, person.Language, false)
		return telegramPhotoCardResult{line: telegramUploadCardPhoto(ctx, app, caption, upload), frames: frames, presentation: &caption}
	}
	return nil
}

func telegramAvailableCardFrames(q *Request, id string, frames []telegramDecisionFrame) ([]telegramMediaUploadFrame, error) {
	row, data, _, err := telegramPrivateDecision(q, id, false)
	if err != nil {
		return nil, err
	}
	offered := telegramDecisionFrameNumbers(row, data)
	var available []telegramMediaUploadFrame
	for _, frame := range frames {
		if offered[frame.ID] == 0 {
			continue
		}
		a, err := q.db().ArtByID(q.ctx(), frame.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if telegramPhotoArtifact(row.Project, a) {
			available = append(available, telegramMediaUploadFrame{artifact: a, source: frame})
		}
	}
	return available, nil
}

func telegramSendFrameEdit(q *Request, c *kitClaim, o db.TelegramOutbox, id string) error {
	original, err := telegramPhotoCardOriginal(q, o.ChatID, o.EditMessageID)
	if err != nil {
		return err
	}
	var payload telegramPhotoCardPayload
	var index int
	if original.Kind != "photo" || json.Unmarshal(original.Payload, &payload) != nil || json.Unmarshal(o.Payload, &index) != nil ||
		len(payload.Frames) < 2 || index < 0 || index > len(payload.Frames) {
		return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
	}
	cards, err := q.db().TelegramCardDeliveries(q.ctx(), db.TelegramCardDeliveriesParams{ChatID: o.ChatID, QuestionID: id})
	if err != nil {
		return err
	}
	for _, card := range cards {
		if card.ID != original.ID {
			continue
		}
		var visible telegramPhotoCardPayload
		if err := json.Unmarshal(card.Payload, &visible); err != nil {
			return err
		}
		if visible.Presentation == nil {
			return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
		}
		view := payload.Frames
		if index > 0 {
			view = view[index-1 : index]
		}
		available, err := telegramAvailableCardFrames(q, id, view)
		if err != nil {
			return err
		}
		caption := *visible.Presentation
		caption.ReplyMarkup, err = telegramCurrentPrivateMarkup(q, id, o.ChatID, caption.ReplyMarkup)
		if err != nil {
			return err
		}
		caption.MessageID = deref64(o.EditMessageID)
		if err := q.db().TelegramDecisionMediaPrepare(q.ctx(), db.TelegramDecisionMediaPrepareParams{
			ID: o.ID, Text: card.Text, Payload: o.Payload,
		}); err != nil {
			return err
		}
		app := q.app
		c.Call = func(ctx context.Context) any {
			upload, frames := telegramCardPhoto(ctx, app, available)
			if len(frames) != len(view) {
				return telegramPhotoEditResult{line: contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("decision-frame-unavailable")}}
			}
			return telegramPhotoEditResult{line: telegramUploadCardPhoto(ctx, app, caption, upload), presentation: &caption, revision: visible.QuestionVersion}
		}
		return nil
	}
	return q.db().TelegramPrivateCardDrop(q.ctx(), o.ID)
}

func telegramEditPhotoCaption(q *Request, c *kitClaim, o, original db.TelegramOutbox) error {
	var originalPayload telegramPhotoCardPayload
	if err := json.Unmarshal(original.Payload, &originalPayload); err != nil {
		return err
	}
	var keys tgMarkup
	if len(o.Payload) > 0 {
		if err := json.Unmarshal(o.Payload, &keys); err != nil {
			return err
		}
	}
	closed := !strings.HasPrefix(o.ID, "qrem:") && !strings.HasPrefix(o.ID, "qcopy:") && !strings.HasPrefix(o.ID, "qrepair:")
	person, err := q.db().TelegramPersonByUser(q.ctx(), o.ChatID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(original.ID, "qp:"), ":")
	caption := telegramPhotoPresentation(o, keys, originalPayload.Frames, id, person.Language, closed)
	app := q.app
	c.Call = func(ctx context.Context) any {
		return telegramPhotoEditResult{line: telegramCall(ctx, app, "edit_message_caption", caption), presentation: &caption}
	}
	return nil
}

func telegramSettlePhotoEdit(q *Request, now time.Time, o db.TelegramOutbox, result telegramPhotoEditResult) error {
	if result.presentation != nil {
		reply, err := tgParse(result.line)
		if err == nil || strings.Contains(reply.Description, "message is not modified") {
			var payload telegramPhotoCardPayload
			if strings.HasPrefix(o.ID, "qframe:") {
				if err := json.Unmarshal(result.presentation.ReplyMarkup, &payload.tgMarkup); err != nil {
					return err
				}
				payload.QuestionVersion = result.revision
			} else if len(o.Payload) > 0 {
				if err := json.Unmarshal(o.Payload, &payload); err != nil {
					return err
				}
			}
			payload.Presentation = result.presentation
			if err := telegramRememberPhotoPresentation(q, o, payload); err != nil {
				return err
			}
		}
	}
	return telegramSent(q, now, o, result.line, true)
}

func telegramRememberPhotoPresentation(q *Request, o db.TelegramOutbox, payload telegramPhotoCardPayload) error {
	return q.db().TelegramDecisionMediaPrepare(q.ctx(), db.TelegramDecisionMediaPrepareParams{
		ID: o.ID, Text: o.Text, Payload: jsonBytes(payload),
	})
}

func telegramPhotoPresentation(o db.TelegramOutbox, keys tgMarkup, frames []telegramDecisionFrame, id, lang string, closed bool) contract.TelegramPhotoCaption {
	lines := strings.Split(o.Text, "\n")
	shown := map[string]int{}
	for i, frame := range frames {
		shown[telegramFleetLink("/results/", frame.ID)] = i + 1
	}
	var fallbackRows [][]map[string]string
	var body []string
	for _, line := range lines {
		if link := telegramFrameLinkURL(line); link != "" {
			label := mdLink.FindStringSubmatch(line)[1]
			switch n := shown[link]; {
			case n == 0:
				fallbackRows = append(fallbackRows, []map[string]string{{"text": label, "url": link}})
			case !closed:
				body = append(body, say(lang, "decisionFrame", "")+" "+strconv.Itoa(n)+" · "+label)
			}
		} else {
			body = append(body, line)
		}
	}
	if keys.InlineKeyboard == nil {
		keys.InlineKeyboard = [][]map[string]string{}
	}
	if len(fallbackRows) > 0 {
		// Keep Fleet navigation at the bottom.
		last := len(keys.InlineKeyboard)
		if last > 0 && keys.InlineKeyboard[last-1][0]["url"] != "" {
			last--
		}
		keys.InlineKeyboard = slices.Insert(keys.InlineKeyboard, last, fallbackRows...)
	}
	if len(frames) > 1 && !closed {
		label := "Overview"
		if lang == "ru" {
			label = "Обзор"
		}
		var switcher [][]map[string]string
		for i := 0; i <= len(frames); i++ {
			if i%6 == 0 {
				switcher = append(switcher, nil)
			}
			name := strconv.Itoa(i)
			if i == 0 {
				name = label
			}
			at := len(switcher) - 1
			switcher[at] = append(switcher[at], map[string]string{"text": name, "callback_data": "qf:" + id + ":" + strconv.Itoa(i)})
		}
		keys.InlineKeyboard = append(switcher, keys.InlineKeyboard...)
	}
	text := strings.Join(body, "\n")
	// The person’s language can change while an edit is queued.
	reminder := strings.HasPrefix(o.ID, "qrem:")
	if last := strings.LastIndex(text, "\n\n"); !reminder && last >= 0 {
		ending := text[last+2:]
		reminder = strings.HasPrefix(ending, strings.TrimSpace(say("en", "decisionReminder", ""))) ||
			strings.HasPrefix(ending, strings.TrimSpace(say("ru", "decisionReminder", "")))
	}
	caption, mode := telegramFitPhotoCaption(text, closed || reminder, deref(o.Error) == "html-refused")
	return contract.TelegramPhotoCaption{ChatID: o.ChatID, MessageID: deref64(o.EditMessageID),
		Caption: caption, ParseMode: mode, ReplyMarkup: telegramReplyMarkup(jsonBytes(keys))}
}

func telegramFitPhotoCaption(body string, keepEnding, plain bool) (string, string) {
	body = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return ' '
		}
		return r
	}, strings.TrimSpace(body))
	render := tgHTML
	mode := "HTML"
	if plain {
		mode = ""
		render = func(s string) string { return contract.TelegramCaptionText(tgHTML(s), "HTML") }
	}
	if caption := render(body); contract.TelegramCaptionLength(caption, mode) <= contract.TelegramCaptionLimit {
		return caption, mode
	}
	title, rest, _ := strings.Cut(body, "\n")
	header := render(title)
	if contract.TelegramCaptionLength(header, mode) > 200 {
		header = telegramCaptionExcerpt(title, 200, mode)
	}
	rest = strings.TrimSpace(rest)
	var ending string
	if keepEnding {
		if last := strings.LastIndex(rest, "\n\n"); last >= 0 {
			ending = "\n\n" + telegramCaptionExcerpt(rest[last+2:], 250, mode)
			rest = rest[:last]
		}
	}
	budget := contract.TelegramCaptionLimit - contract.TelegramCaptionLength(header+ending, mode)
	paragraphs := slices.DeleteFunc(strings.Split(rest, "\n\n"), func(p string) bool { return strings.TrimSpace(p) == "" })
	var caption strings.Builder
	caption.WriteString(header)
	if len(paragraphs) != 0 {
		summary := render(paragraphs[0])
		size := contract.TelegramCaptionLength(summary, mode)
		if size > budget-2 {
			summary = telegramCaptionExcerpt(paragraphs[0], budget-2, mode)
			size = contract.TelegramCaptionLength(summary, mode)
		}
		caption.WriteString("\n\n")
		caption.WriteString(summary)
		budget -= 2 + size
		paragraphs = paragraphs[1:]
	}
	// Short option and waiting paragraphs release their unused share so one
	// long effect cannot push later options out of the card.
	paragraphs = paragraphs[:min(len(paragraphs), budget/3)]
	budget -= 2 * len(paragraphs)
	rendered := make([]string, len(paragraphs))
	sizes := make([]int, len(paragraphs))
	for i, paragraph := range paragraphs {
		rendered[i] = render(paragraph)
		sizes[i] = contract.TelegramCaptionLength(rendered[i], mode)
	}
	share := sort.Search(budget+1, func(n int) bool {
		used := 0
		for _, size := range sizes {
			used += min(size, n)
		}
		return used > budget
	}) - 1
	for i, paragraph := range paragraphs {
		caption.WriteString("\n\n")
		if sizes[i] > share {
			caption.WriteString(telegramCaptionExcerpt(paragraph, share, mode))
		} else {
			caption.WriteString(rendered[i])
		}
	}
	caption.WriteString(ending)
	return caption.String(), mode
}

func telegramCaptionExcerpt(body string, budget int, mode string) string {
	visible := contract.TelegramCaptionText(tgHTML(body), "HTML")
	size := 0
	for at, r := range visible {
		size++
		if r > 0xffff {
			size++
		}
		if size >= budget && (size > budget || at+len(string(r)) < len(visible)) {
			prefix := visible[:at]
			if space := strings.LastIndexFunc(prefix, unicode.IsSpace); space > at/2 {
				prefix = prefix[:space]
			}
			visible = strings.TrimSpace(prefix) + "…"
			break
		}
	}
	if mode == "HTML" {
		return html.EscapeString(visible)
	}
	return visible
}

func telegramCardPhoto(ctx context.Context, app *App, available []telegramMediaUploadFrame) (contract.Upload, []telegramDecisionFrame) {
	var frames []telegramDecisionFrame
	var thumbnails []image.Image
	var data []byte
	var name, mediaType string
	for _, frame := range available {
		a := frame.artifact
		raw, err := telegramReadDecisionPhoto(ctx, app, a.ID, contract.TelegramPhotoBytes)
		sum := sha256.Sum256(raw)
		if err != nil || int64(len(raw)) != a.Size || hex.EncodeToString(sum[:]) != a.ContentHash {
			continue
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 10000 || cfg.Height > 10000 ||
			cfg.Width+cfg.Height > 10000 || max(cfg.Width, cfg.Height) > 20*min(cfg.Width, cfg.Height) {
			continue
		}
		img, _, err := image.Decode(bytes.NewReader(raw))
		if err != nil {
			continue
		}
		if len(available) > 1 {
			ratio := min(1, 560/float64(cfg.Width), 380/float64(cfg.Height))
			width, height := max(1, int(math.Round(ratio*float64(cfg.Width)))), max(1, int(math.Round(ratio*float64(cfg.Height))))
			thumb := image.NewRGBA(image.Rect(0, 0, width, height))
			telegramScaleFrame(thumb, thumb.Bounds(), img)
			thumbnails = append(thumbnails, thumb)
		}
		if len(frames) == 0 {
			data, name, mediaType = raw, contract.SafeName(a.Name), a.MediaType
		}
		frames = append(frames, frame.source)
	}
	if len(frames) > 1 {
		var err error
		data, err = telegramCollage(thumbnails)
		if err != nil {
			return contract.Upload{}, nil
		}
		name, mediaType = "overview.png", "image/png"
	}
	sum := sha256.Sum256(data)
	return contract.Upload{File: bytes.NewReader(data), Size: int64(len(data)), Name: name, MediaType: mediaType,
		Sha256: hex.EncodeToString(sum[:])}, frames
}

var telegramUploadCardPhoto = func(ctx context.Context, a *App, caption contract.TelegramPhotoCaption, upload contract.Upload) contract.CallLine {
	token, release, err := readTokenFor(ctx, a, telegramConn, "")
	if err != nil {
		return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("no-token")}
	}
	defer release()
	target := gatewayTarget(token, caption.MessageID != 0)
	send := contract.GatewayTelegramPhotoCard
	if caption.MessageID != 0 {
		send = contract.GatewayTelegramEditMedia
	}
	line := send(ctx, target, caption, upload)
	grantRefused(telegramConn, "send_photo", line)
	return telegramUnwrapUpload(line)
}
