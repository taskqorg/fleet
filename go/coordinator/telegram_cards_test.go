package main

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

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
