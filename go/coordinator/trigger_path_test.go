package main

import (
	"strconv"
	"strings"
	"testing"
	"time"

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
