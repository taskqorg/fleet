package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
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
		ids := data.decisionDrafts(option)
		if data.ProductChoice != nil {
			ids = append(slices.Clone(data.ProductChoice.OptionDetails[option].ImageArtifactIds), ids...)
		}
		for i, id := range unique(ids) {
			label := fmt.Sprintf("%s · %s %d", option, say(lang, "decisionFrame", ""), i+1)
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
					label = option + " · " + name
				}
			}
			frames[option] = append(frames[option], telegramDecisionFrame{ID: id, Label: label})
		}
	}
	return frames, nil
}

func appendDecisionArtifactLinks(lines []string, frames []telegramDecisionFrame) []string {
	for _, frame := range frames {
		if link := telegramFleetLink("/results/", frame.ID); link != "" {
			label := strings.NewReplacer("[", "(", "]", ")", "`", "", "*", "", "\\", "").Replace(frame.Label)
			lines = append(lines, "["+label+"]("+link+")")
		}
	}
	return lines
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
	fallback := func(reason string) error {
		return q.db().TelegramOutboxSettle(q.ctx(), db.TelegramOutboxSettleParams{ID: o.ID, State: "failed", Error: &reason})
	}
	_, ref, _ := strings.Cut(o.ID, ":")
	id, _, _ := strings.Cut(ref, ":")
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
