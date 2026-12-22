package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTelegramPhotoCardCaptionLimit(t *testing.T) {
	body := "Q-T1 · Fleet\n\n**Warning & evidence**\n\n" + strings.Repeat("界🙂&", 600) + "\n\n✓ Selected: Header"
	for _, plain := range []bool{false, true} {
		caption, mode := telegramFitPhotoCaption(body, true, plain)
		actual := contract.TelegramCaptionText(caption, mode)
		if size := contract.TelegramCaptionLength(caption, mode); size > 1024 || size < 1020 {
			t.Fatalf("caption used %d units", size)
		}
		if !strings.HasPrefix(actual, "Q-T1 · Fleet\n\nWarning & evidence") ||
			!strings.HasSuffix(actual, "…\n\n✓ Selected: Header") {
			t.Fatalf("caption lost its header, context or answer: %q", actual)
		}
	}
	exact := strings.Repeat("&", 1024)
	if caption, mode := telegramFitPhotoCaption(exact, false, false); mode != "HTML" || contract.TelegramCaptionText(caption, mode) != exact {
		t.Fatal("escaped entities counted against the visible limit")
	}
	const reminder = "Still waiting for your decision · T-1"
	summary := strings.Repeat("This keeps the warning visible. ", 12) + "Where should it go?"
	long := strings.Join([]string{"Q-T1 · Fleet", summary,
		"1. Sidebar " + strings.Repeat("inventory ", 200), "2. Header " + strings.Repeat("visibility ", 200),
		"Without a decision the release waits.", reminder}, "\n\n")
	caption, mode := telegramFitPhotoCaption(long, true, false)
	for _, mustKeep := range []string{summary, "1. Sidebar", "2. Header", "Without a decision the release waits.", reminder} {
		if !strings.Contains(caption, mustKeep) {
			t.Fatalf("caption compaction lost %q", mustKeep)
		}
	}
	if size := contract.TelegramCaptionLength(caption, mode); size > 1024 {
		t.Fatalf("compacted decision caption has %d units", size)
	}
	russianReminder := say("ru", "decisionReminder", "T-1, T-2, T-3")
	o := db.TelegramOutbox{ID: "qcopy:invented", Text: strings.TrimSuffix(long, reminder) + russianReminder}
	wire := telegramPhotoPresentation(o, tgMarkup{}, nil, "invented", "en", false)
	if !strings.HasSuffix(wire.Caption, russianReminder) {
		t.Fatalf("language change lost the queued reminder or its task codes: %q", wire.Caption)
	}
}

func TestTelegramDesignPhotoCard(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldOrigin, oldProvider, oldRead, oldUpload := browserOrigin, telegramCall, telegramReadDecisionPhoto, telegramUploadCardPhoto
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() {
		browserOrigin, telegramCall, telegramReadDecisionPhoto, telegramUploadCardPhoto = oldOrigin, oldProvider, oldRead, oldUpload
	})
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	sameKeyboard := func(first, second json.RawMessage) bool {
		var a, b tgMarkup
		return json.Unmarshal(first, &a) == nil && json.Unmarshal(second, &b) == nil && reflect.DeepEqual(a, b)
	}
	type photo struct {
		caption contract.TelegramPhotoCaption
		bytes   []byte
	}
	const chat int64 = 919009 // invented
	const message int64 = 205
	exec(`INSERT INTO telegram_person(email,telegram_user_id,language) VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	exec(`INSERT INTO telegram_room(id,chat_id,kind) VALUES ($1,$2,'private')`, telegramRoomID(chat, 0), chat)
	first, second, missing := newID(), newID(), newID()
	images := map[string][]byte{}
	for id, fill := range map[string]color.Color{first: color.RGBA{R: 200, A: 255}, second: color.RGBA{B: 200, A: 255}} {
		img := image.NewRGBA(image.Rect(0, 0, 24, 16))
		draw.Draw(img, img.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
		var b bytes.Buffer
		if err := png.Encode(&b, img); err != nil {
			t.Fatal(err)
		}
		images[id] = b.Bytes()
		exec(`INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,state)
			VALUES ($1,'hello-world','prod',$2,$3,'image/png',$4,'stored')`, id, fmt.Sprintf("%x", sha256.Sum256(b.Bytes())), b.Len(), "preview.png")
	}
	exec(`INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,state)
		VALUES ($1,'hello-world','prod',$2,9,'image/png','missing.png','stored')`, missing, strings.Repeat("a", 64))
	telegramReadDecisionPhoto = func(_ context.Context, _ *App, id string, _ int64) ([]byte, error) {
		return images[id], nil
	}
	var uploads []photo
	var rejected int
	refusePhoto := false
	var captions []contract.TelegramPhotoCaption
	telegramUploadCardPhoto = func(_ context.Context, _ *App, caption contract.TelegramPhotoCaption, upload contract.Upload) contract.CallLine {
		if refusePhoto {
			rejected++
			return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: ptr("http-400"),
				Output: json.RawMessage(`{"ok":false,"description":"Bad Request: wrong file identifier"}`)}
		}
		b, err := io.ReadAll(io.NewSectionReader(upload.File, 0, upload.Size))
		if err != nil {
			t.Fatal(err)
		}
		uploads = append(uploads, photo{caption, b})
		return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(doc{"ok": true, "result": doc{
			"message_id": message, "chat": doc{"id": chat, "type": "private"}, "photo": []doc{{}},
		}})}
	}
	textCalls := 0
	telegramCall = func(_ context.Context, _ *App, tool string, args any) contract.CallLine {
		switch tool {
		case "edit_message_caption":
			captions = append(captions, args.(contract.TelegramPhotoCaption))
		case "send_rich_message":
			textCalls++
			wire := args.(tgArgs)
			if !strings.Contains(wire.RichMessage.Markdown, "/results/"+missing) {
				t.Fatal("text fallback lost the named frame link")
			}
		default:
			t.Fatalf("unexpected Telegram tool %s", tool)
		}
		return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(doc{"ok": true, "result": doc{"message_id": message}})}
	}
	write := func(f func(*Request) error) {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, nil, f); err != nil {
			t.Fatal(err)
		}
	}
	tap := func(n int, target int64, data string) {
		t.Helper()
		raw := jsonBytes(tgUpdate{UpdateID: int64(n), CallbackQuery: &tgCallback{
			ID: fmt.Sprintf("invented-%d", n), From: tgUser{ID: chat},
			Message: &tgMessage{MessageID: target, Chat: tgChat{ID: chat, Type: "private"}}, Data: data,
		}})
		if err := telegramRecordUpdates(e.ctx, e.app, 0, time.Now(), []json.RawMessage{raw}, func(_ context.Context, _ tgArgs) contract.CallLine {
			return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: json.RawMessage(`{"ok":true,"result":true}`)}
		}); err != nil {
			t.Fatal(err)
		}
		e.telegramPass(t, "telegram-intake")
		e.telegramPass(t, "telegram-send")
	}
	for i, ids := range [][]string{{first}, {first, second, missing}, {missing}, {first, missing}} {
		// A choice acts through its task (T-FLT-1224), and a task holds one open decision: one task per card.
		taskID := fmt.Sprintf("photo-card-task-%d", i)
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id) VALUES ($1,'Warning placement','hello-world')`, taskID)
		uploads, captions = nil, nil
		refusePhoto = i == 3
		var question contract.QuestionAskReply
		e.opInto(t, "question_ask", doc{
			"projectId": "hello-world", "requestId": fmt.Sprintf("photo-card-%d", i), "text": "Choose the warning placement.", "taskId": taskID,
			"choice": doc{"decision": "Where should the warning appear?", "onSilence": "The design stays open.",
				"options": []string{"sidebar", "header"}, "optionDetails": doc{
					"sidebar": doc{"label": "Sidebar", "effect": "Show the warning below the inventory.", "imageArtifactIds": ids},
					"header":  doc{"label": "Header", "effect": "Show the warning above the inventory."},
				}},
		}, e.ownerHeaders(), &question)
		id := question.Id
		write(func(q *Request) error {
			row, data, _, err := telegramPrivateDecision(q, id, false)
			if err != nil {
				return err
			}
			return telegramPrivateDecisionCard(q, "qp:"+id, row, data, "choice", chat, "ru", nil)
		})
		e.telegramPass(t, "telegram-send")
		var albums int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox WHERE id='qalbum:'||$1`, id).Scan(&albums); err != nil || albums != 0 {
			t.Fatalf("new card queued an album: %d, %v", albums, err)
		}
		if i >= 2 {
			e.telegramPass(t, "telegram-send")
			if len(uploads) != 0 || textCalls != i-1 || rejected != i-2 {
				t.Fatal("unavailable or refused previews should send exactly one text card")
			}
			exec(`UPDATE telegram_outbox SET telegram_message_id=telegram_message_id+1000 WHERE telegram_message_id=$1`, message)
			continue
		}
		if len(uploads) != 1 || textCalls != 0 || uploads[0].caption.MessageID != 0 || uploads[0].caption.ParseMode != "HTML" {
			t.Fatalf("expected one initial photo with an HTML caption, got %d uploads and %d text calls", len(uploads), textCalls)
		}
		initial := uploads[0]
		markup := string(initial.caption.ReplyMarkup)
		if !strings.Contains(markup, "qp:"+id+":1") || !strings.Contains(markup, "/home?question="+id) {
			t.Fatal("initial photo lost the decision actions or Fleet navigation")
		}
		if i == 0 {
			if !bytes.Equal(initial.bytes, images[first]) || strings.Contains(markup, "qf:") {
				t.Fatal("single photo must use the untouched frame and decision buttons")
			}
		} else {
			collage, err := png.Decode(bytes.NewReader(initial.bytes))
			if err != nil || collage.Bounds().Dx() <= collage.Bounds().Dy() ||
				collage.At(250, 180) != (color.RGBA{R: 200, A: 255}) || collage.At(800, 180) != (color.RGBA{B: 200, A: 255}) {
				t.Fatal("overview PNG did not show both available frames side by side")
			}
			if !strings.Contains(markup, "Обзор") || !strings.Contains(markup, "/results/"+missing) ||
				strings.Index(markup, "qf:"+id+":2") > strings.Index(markup, "qp:"+id+":0") {
				t.Fatal("collage switcher or fallback links missing or misplaced")
			}
			tap(706, message+1, "qf:"+id+":2")
			if len(uploads) != 1 {
				t.Fatal("a callback from another message changed the photo")
			}
			exec(`UPDATE telegram_person SET language='en' WHERE telegram_user_id=$1`, chat)
			tap(707, message, "qf:"+id+":2")
			tap(708, message, "qf:"+id+":0")
			exec(`UPDATE telegram_person SET language='ru' WHERE telegram_user_id=$1`, chat)
			if len(uploads) != 3 || !bytes.Equal(uploads[1].bytes, images[second]) || !bytes.Equal(uploads[2].bytes, initial.bytes) {
				t.Fatal("callback did not switch to the original frame and back to the overview")
			}
			for _, edit := range uploads[1:] {
				if edit.caption.MessageID != message || edit.caption.Caption != initial.caption.Caption || !sameKeyboard(edit.caption.ReplyMarkup, initial.caption.ReplyMarkup) {
					t.Fatal("switch changed the message, its caption or its buttons")
				}
			}
			write(func(q *Request) error {
				original, err := q.db().TelegramOutboxGet(q.ctx(), "qp:"+id)
				if err != nil {
					return err
				}
				return telegramOutbox(q, db.TelegramOutboxAddParams{ID: "qrepair:" + id, ChatID: chat, Kind: "edit",
					EditMessageID: ptr(message), Text: original.Text + "\n\nUpdated summary.", Payload: original.Payload})
			})
			e.telegramPass(t, "telegram-send")
			if len(captions) != 1 || !strings.Contains(captions[0].Caption, "Updated summary.") ||
				!sameKeyboard(captions[0].ReplyMarkup, initial.caption.ReplyMarkup) {
				t.Fatal("repair lost the refreshed text or the photo card actions")
			}
			tap(709, message, "qf:"+id+":1")
			if len(uploads) != 4 || uploads[3].caption.Caption != captions[0].Caption {
				t.Fatal("switching a frame reverted the repaired caption")
			}
			captions = nil
		}
		answerUpdate := 705
		if i == 1 {
			answerUpdate = 710
		}
		tap(answerUpdate, message, "qp:"+id+":1")
		write(telegramCloseDecisions)
		e.telegramPass(t, "telegram-send")
		if len(captions) != 1 || captions[0].MessageID != message || !strings.Contains(captions[0].Caption, "Выбрано") ||
			strings.Contains(string(captions[0].ReplyMarkup), "callback_data") ||
			strings.Contains(string(captions[0].ReplyMarkup), "/results/"+first) {
			t.Fatalf("closing did not update the photo caption and clear actions: %+v", captions)
		}
		if i == 1 {
			tap(711, message, "qf:"+id+":1")
			if len(uploads) != 4 {
				t.Fatal("a stale frame callback changed the closed message")
			}
		}
		exec(`UPDATE telegram_outbox SET telegram_message_id=telegram_message_id+1000 WHERE telegram_message_id=$1`, message)
	}
}
