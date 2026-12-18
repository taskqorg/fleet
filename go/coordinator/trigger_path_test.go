package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestTriggerPathRetainsInstructionsAndConservativeEvidence(t *testing.T) {
	created := time.Unix(1700000000, 0)
	tr := db.Trigger{ID: "trigger", BotID: ptr("bot"), Name: "Watch", Revision: 3, CreatedAt: created, Text: "Read /home/worker/input"}
	m := db.DispTriggerMessageRow{TriggerID: tr.ID, TriggerName: tr.Name, TriggerRevision: "3", TriggerInstance: strconv.FormatInt(created.UnixMicro(), 10)}
	input := "Fleet: 1 changes in project p: /Users/mac/report\n\nTrigger Watch (revision 3)\nRead /home/worker/input\n\nExtra /home/worker/suffix"
	got := triggerPathText(input, "bot", m, tr)
	if strings.Contains(got, "/Users/mac/report") || !strings.Contains(got, tr.Text) || !strings.Contains(got, "/home/worker/suffix") {
		t.Fatalf("text %q", got)
	}
	paths := taskNamedPaths(got)
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/home/worker/input", "/home/worker/suffix"}); bad {
		t.Fatal("eligible linux host refused")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/home/worker/suffix"}); !bad {
		t.Fatal("missing instruction path accepted")
	}
	if _, bad := hostPathSkip(paths, nil, "darwin", nil); !bad {
		t.Fatal("wrong platform accepted")
	}
	for _, tc := range []struct {
		name string
		bot  string
		m    db.DispTriggerMessageRow
		tr   db.Trigger
	}{
		{"wrong bot", "other", m, tr},
		{"wrong revision", "bot", func() db.DispTriggerMessageRow { x := m; x.TriggerRevision = "2"; return x }(), tr},
		{"missing instance", "bot", func() db.DispTriggerMessageRow { x := m; x.TriggerInstance = ""; return x }(), tr},
		{"wrong trigger", "bot", func() db.DispTriggerMessageRow { x := m; x.TriggerID = "other"; return x }(), tr},
		{"changed text", "bot", m, func() db.Trigger { x := tr; x.Text = "different /root/x"; return x }()},
		{"session target", "bot", m, func() db.Trigger { x := tr; x.SessionID = ptr("s"); return x }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := triggerPathText(input, tc.bot, tc.m, tc.tr); got != input {
				t.Fatalf("lost text %q", got)
			}
		})
	}
	if got := taskPathText(nil, &dispatchExecution{}, input); got != input {
		t.Fatal("user input lost")
	}
}

func TestTriggerPathMessageProvenance(t *testing.T) {
	e := openTestCoordinator(t, false)
	botID, triggerID := newID(), newID()
	var bot contract.BotSettingsSaveReply
	e.opInto(t, "bot_settings_save", doc{"botId": botID, "projectId": "specq", "baseRevision": 0, "settings": doc{"name": "Path witness", "purpose": "Test placement", "profileId": "pm"}}, e.ownerHeaders(), &bot)
	var saved contract.TriggerSaveReply
	e.opInto(t, "trigger_save", doc{"id": triggerID, "botId": botID, "baseRevision": 0, "settings": doc{"name": "Watch", "text": "Read /home/worker/input", "when": "daily", "dailyTime": "09:30", "dailyZone": "UTC", "enabled": true}}, e.ownerHeaders(), &saved)
	input := triggerChangeText("specq", []string{"/Users/mac/report"})
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		b, err := readBotFull(q, botID)
		if err != nil {
			return err
		}
		tr, err := q.db().TriggerGet(q.ctx(), triggerID)
		if err != nil {
			return err
		}
		run, _, sent, err := admitBotWake(q, &b, botWakeReq{Cause: "needs_you", DedupKey: "trigger:" + triggerID + ":test", Text: input, SentBy: "Fleet", Source: "trigger", Trigger: &tr})
		if err != nil {
			return err
		}
		if !sent || run == nil || run.ExecutionId == nil {
			t.Fatal("wake not admitted")
		}
		ex, err := executionGetAs[dispatchExecution](q, *run.ExecutionId)
		if err != nil {
			return err
		}
		m, err := q.db().DispTriggerMessage(q.ctx(), run.ExecutionId)
		if err != nil {
			return err
		}
		original := deref(m.Text)
		got := taskPathText(q, &ex, original)
		if strings.Contains(got, "/Users/mac/report") || !strings.Contains(got, "/home/worker/input") {
			t.Fatalf("provenance ignored, got %q", got)
		}
		if ex.Dispatch == nil {
			t.Fatal("missing dispatch")
		}
		ex.Dispatch.Harness = "codex"
		now := nowMs()
		k := &dispatchContext{hostIDs: []string{"has", "missing"}, hosts: map[string]dispatchHost{
			"has":     {ID: "has", Holder: ptr(testOwnerEmail), Platform: "linux"},
			"missing": {ID: "missing", Holder: ptr(testOwnerEmail), Platform: "linux"},
		}, caps: map[string][]string{"has": {"codex"}, "missing": {"codex"}},
			persistedSeen: map[string]float64{"has": float64(now), "missing": float64(now)},
			loads:         map[string]*hostLoadObservation{"has": hostLoadFromContract(testPlacementLoad(), now), "missing": hostLoadFromContract(testPlacementLoad(), now)},
			hostPaths:     map[string][]string{"has": {"/home/worker/input"}, "missing": {"/home/worker/else"}}}
		cs, err := e.app.rankFixedCandidates(q, &ex, k)
		if err != nil || len(cs) != 2 {
			t.Fatalf("rank: %v, %v", cs, err)
		}
		for _, c := range cs {
			if c.Host == "has" && c.Skipped != "" {
				t.Fatalf("correct host skipped: %s", c.Skipped)
			}
			if c.Host == "missing" && !strings.Contains(c.Skipped, "/home/worker/input") {
				t.Fatalf("missing path not refused: %s", c.Skipped)
			}
		}
		paths := taskNamedPaths(got)
		if _, bad := hostPathSkip(paths, nil, "linux", []string{"/home/worker/input"}); bad {
			t.Fatal("correct host refused")
		}
		if _, bad := hostPathSkip(paths, nil, "linux", []string{"/home/worker/else"}); !bad {
			t.Fatal("wrong host allowed")
		}
		if _, err := q.tx.Exec(q.ctx(), `UPDATE message SET source='user', sent_by='Person' WHERE execution_id=$1`, *run.ExecutionId); err != nil {
			return err
		}
		if got := taskPathText(q, &ex, original); got != original {
			t.Fatalf("person text lost: %q", got)
		}
		if _, err := q.tx.Exec(q.ctx(), `UPDATE message SET source='trigger', sent_by='Fleet' WHERE execution_id=$1`, *run.ExecutionId); err != nil {
			return err
		}
		tr.Revision++
		if _, err := q.tx.Exec(q.ctx(), `UPDATE trigger SET revision=revision+1 WHERE id=$1`, triggerID); err != nil {
			return err
		}
		if got := taskPathText(q, &ex, original); got != original {
			t.Fatalf("revision mismatch lost original: %q", got)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
