package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"fleet/contract"
)

func isTelegramMediaGroup(q *request) bool {
	return q.connection == "telegram" && q.c.Provider == "telegram" && q.tool == "send_media_group" && q.t.Path == "/sendMediaGroup"
}

type uploadPart struct {
	field, name, mediaType, value string
	offset, size                  int64
}

func providerUploadBody(meta uploadMetadata, file *os.File, size int64, secrets [][]byte) (body, *answer) {
	parts := []uploadPart{{field: "file", name: meta.name, mediaType: meta.mediaType, size: size}}
	switch {
	case meta.transcribe:
		parts = append([]uploadPart{{field: "model", value: "gpt-transcribe"}}, parts...)
	case meta.mediaChat != 0:
		var err error
		parts, err = telegramAlbumParts(meta.mediaChat, meta.mediaReply, file, size, secrets)
		if err != nil {
			return body{}, refusal(400, "error", "bad-telegram-media", "invalid private decision media bundle")
		}
	case meta.photo != nil:
		photo := meta.photo
		parts[0].field = "photo"
		if meta.document {
			parts[0].field = "document"
		}
		var fields []uploadPart
		if meta.photoEdit {
			input := map[string]string{
				"type": "photo", "media": "attach://photo", "caption": photo.Caption,
			}
			if photo.ParseMode != "" {
				input["parse_mode"] = photo.ParseMode
			}
			media, _ := json.Marshal(input)
			fields = []uploadPart{
				{field: "chat_id", value: strconv.FormatInt(photo.ChatID, 10)},
				{field: "message_id", value: strconv.FormatInt(photo.MessageID, 10)},
				{field: "media", value: string(media)},
			}
		} else {
			fields = append(telegramMediaFields(photo.ChatID), uploadPart{field: "caption", value: photo.Caption})
			if photo.MessageID != 0 {
				fields = append(fields, uploadPart{field: "reply_parameters", value: telegramMediaReply(photo.MessageID)})
			}
			if photo.ParseMode != "" {
				fields = append(fields, uploadPart{field: "parse_mode", value: photo.ParseMode})
			}
		}
		if len(photo.ReplyMarkup) != 0 {
			fields = append(fields, uploadPart{field: "reply_markup", value: string(photo.ReplyMarkup)})
		}
		parts = append(fields, parts...)
	}

	var headers bytes.Buffer
	writer := multipart.NewWriter(&headers)
	// Keep only the multipart headers in memory; the already scanned file stays on disk.
	type segment struct {
		header       string
		offset, size int64
	}
	segments := make([]segment, 0, len(parts)+1)
	var length int64
	for _, part := range parts {
		if part.name == "" {
			if err := writer.WriteField(part.field, part.value); err != nil {
				return body{}, refusal(500, "error", "multipart-failed", "could not write upload fields")
			}
			continue
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", multipart.FileContentDisposition(part.field, part.name))
		h.Set("Content-Type", part.mediaType)
		if _, err := writer.CreatePart(h); err != nil {
			return body{}, refusal(500, "error", "multipart-failed", "could not write upload headers")
		}
		segments = append(segments, segment{headers.String(), part.offset, part.size})
		length += int64(headers.Len()) + part.size
		headers.Reset()
	}
	if err := writer.Close(); err != nil {
		return body{}, refusal(500, "error", "multipart-failed", "could not finish upload headers")
	}
	segments = append(segments, segment{header: headers.String()})
	return body{open: func() io.Reader {
		readers := make([]io.Reader, 0, len(segments)*2)
		for _, part := range segments {
			readers = append(readers, strings.NewReader(part.header), io.NewSectionReader(file, part.offset, part.size))
		}
		return io.MultiReader(readers...)
	}, length: length + int64(headers.Len()), contentType: writer.FormDataContentType()}, nil
}

func telegramMediaFields(chat int64) []uploadPart {
	return []uploadPart{
		{field: "chat_id", value: strconv.FormatInt(chat, 10)},
		{field: "protect_content", value: "true"},
		{field: "disable_notification", value: "true"},
	}
}

func telegramMediaReply(messageID int64) string {
	return fmt.Sprintf(`{"message_id":%d}`, messageID)
}

func telegramAlbumParts(chat, replyTo int64, file *os.File, size int64, secrets [][]byte) ([]uploadPart, error) {
	// A single manifest line holds at most ten 1024-character captions plus their JSON metadata.
	const manifestBytes = 64 << 10
	r := bufio.NewReaderSize(io.NewSectionReader(file, 0, size), manifestBytes)
	line, err := r.ReadSlice('\n')
	var frames []contract.TelegramMediaFrame
	if err != nil || json.Unmarshal(line, &frames) != nil || len(frames) < 2 || len(frames) > contract.TelegramMediaGroupPhotos {
		return nil, fmt.Errorf("invalid Telegram media manifest")
	}
	type item struct {
		Type    string `json:"type"`
		Media   string `json:"media"`
		Caption string `json:"caption"`
	}
	media := make([]item, 0, len(frames))
	files := make([]uploadPart, 0, len(frames))
	offset := int64(len(line))
	for i, f := range frames {
		if f.Bytes <= 0 || f.Bytes > contract.TelegramPhotoBytes || f.Bytes > size-offset ||
			f.MediaType != "image/png" && f.MediaType != "image/jpeg" ||
			utf8.RuneCountInString(f.Caption) > 1024 || strings.ContainsFunc(f.Caption, unicode.IsControl) {
			return nil, fmt.Errorf("invalid Telegram photo")
		}
		if newScanner(secrets).write([]byte(f.Caption)) {
			return nil, fmt.Errorf("caption contains a protected value")
		}
		field := "photo" + strconv.Itoa(i)
		media = append(media, item{"photo", "attach://" + field, f.Caption})
		files = append(files, uploadPart{field: field, name: "frame." + strings.TrimPrefix(f.MediaType, "image/"),
			mediaType: f.MediaType, offset: offset, size: f.Bytes})
		offset += f.Bytes
	}
	if offset != size {
		return nil, fmt.Errorf("unexpected Telegram media bytes")
	}
	data, _ := json.Marshal(media)
	parts := append(telegramMediaFields(chat), uploadPart{field: "media", value: string(data)})
	if replyTo != 0 {
		parts = append(parts, uploadPart{field: "reply_parameters", value: telegramMediaReply(replyTo)})
	}
	return append(parts, files...), nil
}
