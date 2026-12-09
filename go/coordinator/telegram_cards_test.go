package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Golden snapshots cover rendered body, keyboard and preview together, with
// the answer built from the same stored values as the open card.
func TestTelegramCardGoldens(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = oldOrigin })
	const frame = "fixture-telegram-preview"
	lifecycleSQL(t, e, `INSERT INTO artifact(id, project_id, scope, content_hash, size, media_type, name, state)
		VALUES ($1, 'hello-world', 'prod', $2, 9, 'image/png', 'mobile-dark.png', 'stored')`, frame, strings.Repeat("a", 64))
	const uuid = "2efb8896-5261-456e-8f82-be62b252b425"    // invented
	const sha = "a09b6deb4c8fca63afc32fd162429655c9ea1ae7" // invented
	const technical = "https://assets.example.test/artifacts/export.tar"
	const raw = `{"file":"invented-payload","rows":[1,2]}`
	at := time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)

	tests := []struct {
		name, code, task, questionKind, text, answer string
		values                                       []string
		data                                         telegramDecisionData
	}{
		{
			name: "acceptance", code: "Q-FLT-1092", task: "T-FLT-407", questionKind: "acceptance",
			values: []string{"accepted", "rejected"}, answer: "accepted",
			data: telegramDecisionData{
				ArtifactIDs: []string{"fixture-acceptance-result"},
				InboxPresentation: &contract.TelegramDecisionPresentation{
					Language: "ru", Summary: "Сверены квитанции доставки на трёх хостах.", Reason: ptr("Сверка подтверждена."),
				},
				InboxRecommendation: &contract.QuestionRecommendation{Option: "accepted", Reason: "The receipts match."},
			},
		},
		{
			name: "design", code: "Q-FLT-1093", task: "T-FLT-408", questionKind: "agent_question",
			values: []string{"sidebar", "header", designRework}, answer: "header",
			data: telegramDecisionData{
				ProductChoice: &contract.ProductChoice{
					Decision: ptr("Где показать предупреждение?"), OnSilence: ptr("Мобильный выпуск ждёт выбора."),
					Options: []string{"sidebar", "header"},
					OptionDetails: map[string]contract.ProductChoiceOption{
						"sidebar": {Label: ptr("Боковая панель"), Effect: ptr("Предупреждение появится под списком.")},
						"header": {Label: ptr("Верх страницы " + uuid), Effect: ptr("Предупреждение появится над списком. " + sha + " " + technical),
							ImageArtifactIds: []string{frame}},
					},
					Recommendation: &contract.QuestionRecommendation{Option: "header", Reason: "Видно на телефоне. " + raw},
				},
				InboxPresentation: &contract.TelegramDecisionPresentation{Language: "ru", Summary: "Где показать предупреждение?",
					Reason: ptr("Видно на телефоне. " + raw)},
			},
		},
		{
			name: "operator", code: "Q-FLT-1094", questionKind: "operator_decision",
			text:   "Суть\nПоследний запуск исполнителя завершился ошибкой.\nВарианты\nПоследствия\n**Рекомендация:**",
			values: []string{say("ru", "stall_retry", ""), say("ru", "stall_diagnose", ""), say("ru", "stall_cancel", "")},
			answer: say("ru", "stall_diagnose", ""),
			data: telegramDecisionData{StallEscalation: true, StallTaskCode: "T-FLT-409",
				StallActions: []string{"retry", "diagnose", "cancel"}},
		},
		{
			name: "approval", code: "Q-FLT-1095", questionKind: "agent_question",
			values: []string{approvalYes, approvalNo}, answer: approvalNo,
			data: telegramDecisionData{Approval: &approvalScope{
				Action: "live-deploy", What: "Обновить витрину", Where: "основной сайт", Rollback: "Переключить на предыдущий выпуск",
			}},
		},
		{
			name: "outside-project-action", code: "Q-FLT-1096", questionKind: "secret",
			values: nil, answer: "decline",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			row := db.TelegramPrivateDecisionsRow{
				ID: "fixture-" + tt.name, Code: &tt.code, Kind: tt.questionKind, Text: tt.text,
				Options: jsonBytes(tt.values), OutsideProject: tt.task == "",
			}
			if tt.task != "" {
				row.TaskCode, row.Project = &tt.task, "hello-world"
			}
			if tt.questionKind == "secret" {
				row.Options = jsonBytes(doc{"connection": "fixture-connection"})
			}

			var snapshot strings.Builder
			err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				for _, state := range []string{"open", "answered"} {
					open := state == "open"
					spec, err := telegramDecisionSpec(q, row, tt.data, telegramDecisionKind(row, tt.data), "ru", nil, "qp:", open)
					if err != nil {
						return err
					}
					if !open {
						spec.Answer = telegramAnswerHistory(q, row.Kind, tt.answer, "operator", &at, "ru", "Asia/Bangkok")
					}
					body, keys := renderTelegramCard(spec)
					assertTelegramCardNumbers(t, spec, body, keys)
					for _, forbidden := range []string{"Суть", "Варианты", "Последствия", "Рекомендация:", uuid, sha, technical, "invented-payload"} {
						if strings.Contains(body, forbidden) || strings.Contains(string(jsonBytes(keys)), forbidden) {
							t.Errorf("%s contains %q: %s", state, forbidden, body)
						}
					}
					markup, err := json.MarshalIndent(keys.InlineKeyboard, "", "  ")
					if err != nil {
						return err
					}
					fmt.Fprintf(&snapshot, "## %s\n%s\n\n%s\n", state, body, markup)
					for i, option := range spec.Options {
						for _, frame := range option.Frames {
							caption := telegramFrameCaption(frame, spec.Language)
							if !strings.HasPrefix(caption, fmt.Sprintf("%d · ", i+1)) || !strings.Contains(body, "["+caption+"](") {
								t.Errorf("preview caption %q disagrees with card option %d", caption, i+1)
							}
							fmt.Fprintln(&snapshot, "Photo:", caption)
						}
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			path := "testdata/telegram-card-" + tt.name + ".golden"
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := snapshot.String(); got != string(want) {
				t.Errorf("golden mismatch for %s\ngot:\n%s\nwant:\n%s", path, got, want)
			}
		})
	}
}

var telegramGoldenOption = regexp.MustCompile(`(?m)^([0-9]+)\. (.+)$`)

func assertTelegramCardNumbers(t *testing.T, spec telegramCardSpec, body string, keys tgMarkup) {
	t.Helper()
	lines := telegramGoldenOption.FindAllStringSubmatch(body, -1)
	if len(lines) != len(spec.Options) {
		t.Fatalf("got %d option lines, want %d", len(lines), len(spec.Options))
	}
	for i, line := range lines {
		if line[1] != strconv.Itoa(i+1) || strings.TrimPrefix(line[2], "★ ") == spec.Options[i].Label {
			t.Errorf("option line must carry the matching number and a consequence: %q", line[0])
		}
	}
	buttons := 0
	for _, row := range keys.InlineKeyboard {
		for _, button := range row {
			callback := button["callback_data"]
			if callback == "" {
				continue
			}
			if !spec.Open || buttons >= len(lines) || !strings.HasPrefix(button["text"], lines[buttons][1]+" · ") ||
				callback != spec.CallbackPrefix+strconv.Itoa(buttons) {
				t.Fatalf("button %v does not match option %d", button, buttons+1)
			}
			buttons++
		}
	}
	if spec.Open && buttons != len(lines) {
		t.Fatalf("got %d choice buttons for %d text options", buttons, len(lines))
	}
}

func TestTelegramOnlyYouCards(t *testing.T) {
	oldOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = oldOrigin })

	row := db.TelegramPrivateDecisionsRow{
		ID: "fixture-only-you", Kind: "operator_decision", Text: "How should this case proceed?",
	}
	data := telegramDecisionData{
		Escalation: "only-you",
		InboxRecommendation: &contract.QuestionRecommendation{
			Option: "Keep case pending", Reason: "Evidence is still being collected.",
		},
	}
	for _, route := range []string{"qp:", "q:"} {
		t.Run(route, func(t *testing.T) {
			row := row
			row.Options = jsonBytes([]string{"Provide redacted evidence", "Keep case pending"})
			spec, err := telegramDecisionSpec(nil, row, data, telegramDecisionKind(row, data), "en", nil, route, true)
			if err != nil {
				t.Fatal(err)
			}
			body, keys := renderTelegramCard(spec)
			assertTelegramCardNumbers(t, spec, body, keys)
			markup := string(jsonBytes(keys))
			if !strings.Contains(body, "\n1. ") || !strings.Contains(body, "\n2. ★ ") ||
				!strings.Contains(markup, "1 · Provide redacted evidence") ||
				!strings.Contains(markup, "2 · Keep case pending") ||
				!strings.Contains(body, "Evidence is still being collected.") {
				t.Errorf("missing numbered options or recommendation: %s, %s", body, markup)
			}

			if route == "qp:" {
				restricted := data
				restricted.answerEligibility = "eligible"
				restricted.blockedAnswers = []string{"Provide redacted evidence"}
				card, err := telegramDecisionSpec(nil, row, restricted, telegramDecisionKind(row, restricted), "en", nil, route, true)
				if err != nil {
					t.Fatal(err)
				}
				_, keys := renderTelegramCard(card)
				markup := string(jsonBytes(keys))
				if strings.Contains(markup, "qp:"+row.ID+":0") || !strings.Contains(markup, "qp:"+row.ID+":1") {
					t.Fatalf("blocked option changed stored callback positions: %s", markup)
				}
				acknowledged := db.TelegramCardDeliveriesRow{ID: "qp:" + row.ID, Text: body, Payload: jsonBytes(keys)}
				if !telegramActionableCard(acknowledged, row.ID, "choice", "en", 2, 0) ||
					telegramActionableCard(acknowledged, row.ID, "choice", "en", 2) {
					t.Fatal("delivery health failed to distinguish a masked option from a missing available option")
				}
				acknowledged.Text = "Earlier prompt\n" + say("en", "replyToAnswer", "")
				acknowledged.Payload = jsonBytes(tgMarkup{InlineKeyboard: [][]map[string]string{{{"url": "https://fleet.example.test/live", "text": "Fleet"}}}})
				for _, lang := range []string{"en", "ru"} {
					if telegramActionableCard(acknowledged, row.ID, "act", lang, 0) {
						t.Fatalf("stale free-text instruction passed the link-only check for %s", lang)
					}
				}

			}

			row.Options = jsonBytes([]string{})
			spec, err = telegramDecisionSpec(nil, row, data, telegramDecisionKind(row, data), "en", nil, route, true)
			if err != nil {
				t.Fatal(err)
			}
			body, keys = renderTelegramCard(spec)
			assertTelegramCardNumbers(t, spec, body, keys)
			if !strings.Contains(body, say("en", "decisionWaitAct", "")) ||
				len(keys.InlineKeyboard) != 1 || len(keys.InlineKeyboard[0]) != 1 ||
				keys.InlineKeyboard[0][0]["url"] == "" || keys.InlineKeyboard[0][0]["callback_data"] != "" {
				t.Errorf("expected a Fleet-only action: %s, %v", body, keys)
			}
		})
	}
}

func TestTelegramRoomCardEditsNeedsCopy(t *testing.T) {
	e := openTestCoordinator(t, false)
	oldOrigin := browserOrigin
	browserOrigin = "https://fleet.example.test"
	t.Cleanup(func() { browserOrigin = oldOrigin })
	const chat int64 = 918100 // invented
	const id, taskID = "fixture-room-card", "fixture-room-task"
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title)
		VALUES ($1,'hello-world','Choose a rollout')`, taskID)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,options)
		VALUES ($1,'agent_question','hello-world',$2,'Как продолжить?','["Сейчас","Позже"]')`, id, taskID)
	lifecycleSQL(t, e, `INSERT INTO telegram_person(email,telegram_user_id,language)
		VALUES ($1,$2,'ru')`, testOwnerEmail, chat)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		question, err := q.db().TelegramQuestionGet(q.ctx(), id)
		if err != nil {
			return err
		}
		if question.Code == nil || question.TaskCode == nil {
			t.Fatal("fixture needs public references")
		}
		header := *question.Code + " · " + *question.TaskCode
		cardID := "qn:" + id + ":fixture"
		if err := telegramQuestionMessage(q, cardID, id, "ru", chat, 0, "", "", nil); err != nil {
			return err
		}
		card, err := q.db().TelegramOutboxGet(q.ctx(), cardID)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(card.Text, header+"\n\nИсходный текст: Как продолжить?") ||
			!strings.Contains(string(card.Payload), "2 · Позже") ||
			!strings.Contains(string(card.Payload), "q:"+id+":1") {
			t.Fatalf("unexpected /needs card: %s, %s", card.Text, card.Payload)
		}
		if _, err := q.tx.Exec(q.ctx(), `UPDATE telegram_outbox SET state='sent',telegram_message_id=123 WHERE id=$1`, cardID); err != nil {
			return err
		}
		if _, err := q.tx.Exec(q.ctx(), `UPDATE question SET state='answered',answer='Позже',answered_at=now(),answered_by=$2 WHERE id=$1`, id, testOwnerEmail); err != nil {
			return err
		}
		if err := telegramCloseDecisions(q); err != nil {
			return err
		}
		edit, err := q.db().TelegramOutboxGet(q.ctx(), "qend:"+cardID)
		if err != nil {
			return err
		}
		if deref64(edit.EditMessageID) != 123 || !strings.HasPrefix(edit.Text, header+"\n\nИсходный текст: Как продолжить?") ||
			!strings.Contains(edit.Text, "\n\n✓ Выбрано: 2 · Позже · Owner, ") ||
			strings.Contains(string(edit.Payload), "callback_data") || !strings.Contains(string(edit.Payload), "Открыть в Fleet ↗") {
			t.Fatalf("unexpected /needs history edit: %s, %s", edit.Text, edit.Payload)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
