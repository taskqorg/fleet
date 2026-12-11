package contract

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"html"
	"regexp"
	"unicode/utf16"
)

// Telegram's Bot API accepts up to ten photos in a media group and 10 MB per photo.
const TelegramPhotoBytes = 10_000_000
const TelegramMediaGroupPhotos = 10

type TelegramMediaFrame struct {
	Caption   string `json:"caption"`
	MediaType string `json:"mediaType"`
	Bytes     int64  `json:"bytes"`
}

type TelegramMediaPhoto struct {
	Caption, MediaType string
	Data               []byte
}

// GatewayTelegramMediaGroup stages the manifest followed by the photo bytes through the file upload path.
// The gateway validates the manifest before building the native Telegram multipart request.
func GatewayTelegramMediaGroup(ctx context.Context, target GatewayTarget, chatID, messageID int64, photos []TelegramMediaPhoto) CallLine {
	frames := make([]TelegramMediaFrame, 0, len(photos))
	for _, photo := range photos {
		frames = append(frames, TelegramMediaFrame{Caption: photo.Caption, MediaType: photo.MediaType, Bytes: int64(len(photo.Data))})
	}
	manifest, _ := json.Marshal(frames)
	var bundle bytes.Buffer
	bundle.Write(manifest)
	bundle.WriteByte('\n')
	for _, photo := range photos {
		bundle.Write(photo.Data)
	}
	data := bundle.Bytes()
	sum := sha256.Sum256(data)
	return GatewayUpload(ctx, target, "telegram", "send_media_group", map[string]any{"chat_id": chatID, "message_id": messageID},
		Upload{File: bytes.NewReader(data), Size: int64(len(data)), Name: "decision-media",
			MediaType: "application/octet-stream", Sha256: hex.EncodeToString(sum[:])})
}

const TelegramCaptionLimit = 1024

var telegramHTMLTag = regexp.MustCompile(`<[^>]+>`)

func TelegramCaptionText(caption, parseMode string) string {
	if parseMode == "HTML" {
		return html.UnescapeString(telegramHTMLTag.ReplaceAllString(caption, ""))
	}
	return caption
}

// Count UTF-16 units conservatively, including two units for supplementary characters.
func TelegramCaptionLength(caption, parseMode string) int {
	return len(utf16.Encode([]rune(TelegramCaptionText(caption, parseMode))))
}

type TelegramPhotoCaption struct {
	ChatID      int64           `json:"chat_id"`
	MessageID   int64           `json:"message_id,omitempty"`
	Caption     string          `json:"caption"`
	ParseMode   string          `json:"parse_mode,omitempty"`
	ReplyMarkup json.RawMessage `json:"reply_markup,omitempty"`
}

func GatewayTelegramPhotoCard(ctx context.Context, target GatewayTarget, caption TelegramPhotoCaption, upload Upload) CallLine {
	return GatewayUpload(ctx, target, "telegram", "send_photo", caption.args(), upload)
}

func GatewayTelegramDocument(ctx context.Context, target GatewayTarget, caption TelegramPhotoCaption, upload Upload) CallLine {
	return GatewayUpload(ctx, target, "telegram", "send_document", caption.args(), upload)
}

func GatewayTelegramEditMedia(ctx context.Context, target GatewayTarget, caption TelegramPhotoCaption, upload Upload) CallLine {
	return GatewayUpload(ctx, target, "telegram", "edit_message_media", caption.args(), upload)
}

func (c TelegramPhotoCaption) args() map[string]any {
	args := map[string]any{"chat_id": c.ChatID, "caption": c.Caption}
	if c.MessageID != 0 {
		args["message_id"] = c.MessageID
	}
	if c.ParseMode != "" {
		args["parse_mode"] = c.ParseMode
	}
	if len(c.ReplyMarkup) > 0 {
		args["reply_markup"] = c.ReplyMarkup
	}
	return args
}
