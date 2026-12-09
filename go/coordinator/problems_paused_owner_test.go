package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

// Every path that gives an owner to a Problem without one skips a paused bot
// (newProblemOwner): work-stall records, Telegram delivery Problems and the
// work-stall stage changes. Each case fails if its path goes back to
// problemOwner or ignores the pause.
func TestUnownedProblemsSkipPausedBots(t *testing.T) {
	const project = "hello-world"
	type fixture struct {
		e             *testCoordEnv
		system, other string
	}
	setup := func(t *testing.T, pauseSystem bool) fixture {
		t.Helper()
		e := openTestCoordinator(t, false)
		f := fixture{e: e, system: "invented-system-duty", other: "invented-manager"}
		for _, bot := range []string{f.system, f.other} {
			lifecycleSQL(t, e, `INSERT INTO bot (id,project_id,director,revision) VALUES ($1,$2,$3,1)`, bot, project, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id,revision,name,purpose,profile_id,instructions,soul,duty)
				VALUES ($1,1,$1,'Duty','pm','','',CASE WHEN $1=$2 THEN '{"problems":{"system":true}}' ELSE '{}' END::jsonb)`, bot, f.system)
		}
		if pauseSystem {
			lifecycleSQL(t, e, `UPDATE bot SET paused=true WHERE id=$1`, f.system)
		}
		return f
	}
	write := func(t *testing.T, e *testCoordEnv, fn func(q *Request) error) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, fn); err != nil {
			t.Fatal(err)
		}
	}
	ownerOf := func(t *testing.T, e *testCoordEnv, cause string) string {
		t.Helper()
		var bot *string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT owner_bot_id FROM problem WHERE cause=$1 AND state='open'`, cause).Scan(&bot); err != nil {
			t.Fatal(err)
		}
		return deref(bot)
	}

	t.Run("work-stall-record", func(t *testing.T) {
		for _, paused := range []bool{false, true} {
			f := setup(t, paused)
			now := time.Now()
			write(t, f.e, func(q *Request) error {
				return recordWorkStall(q, now, now.Add(-time.Hour), "", "", workStallEvidence{Kind: "system", Reason: "Invented system stall"})
			})
			want := f.system
			if paused {
				want = ""
			}
			if got := ownerOf(t, f.e, systemWorkStallCause); got != want {
				t.Fatalf("system duty paused=%v: stall owner %q, want %q", paused, got, want)
			}
		}
	})

	t.Run("work-stall-paused-manager", func(t *testing.T) {
		f := setup(t, true)
		task := newID()
		lifecycleSQL(t, f.e, `INSERT INTO task (id,project_id,title,state) VALUES ($1,$2,'Invented stalled task','in_progress')`, task, project)
		lifecycleSQL(t, f.e, `INSERT INTO bot_task (bot_id,task_id,project_id,link_kind) VALUES ($1,$2,$3,'managed')`, f.other, task, project)
		lifecycleSQL(t, f.e, `UPDATE bot SET paused=true WHERE id=$1`, f.other)
		now := time.Now()
		write(t, f.e, func(q *Request) error {
			return recordWorkStall(q, now, now.Add(-time.Hour), project, "", workStallEvidence{TaskID: task, Kind: "idle", Reason: "Invented idle task"})
		})
		if got := ownerOf(t, f.e, taskRecoveryCause(task, "stalled")); got != "" {
			t.Fatalf("stall of a task whose manager and system duty are paused is owned by %q", got)
		}
	})

	t.Run("duty-save-while-paused", func(t *testing.T) {
		f := setup(t, true)
		cause := "problem:invented-unowned:" + newID()
		lifecycleSQL(t, f.e, `INSERT INTO problem (id,cause,source,text) VALUES ($1,$2,'direct','Invented unowned Problem')`, newID(), cause)
		write(t, f.e, func(q *Request) error {
			b, err := readBotFull(q, f.system)
			if err != nil {
				return err
			}
			return problemsAdopt(q, f.system, b.Settings.Duty)
		})
		if got := ownerOf(t, f.e, cause); got != "" {
			t.Fatalf("a paused bot saving its duty adopted the unowned Problem: %q", got)
		}
	})

	t.Run("telegram-delivery", func(t *testing.T) {
		f := setup(t, true)
		code := "Q-" + newID()[:8]
		write(t, f.e, func(q *Request) error {
			return telegramStallDeliveryProblem(q, db.TelegramPrivateDecisionsRow{ID: newID(), Code: &code}, "invented refusal")
		})
		if got := ownerOf(t, f.e, "telegram-card:"+code); got != "" {
			t.Fatalf("Telegram delivery Problem is owned by the paused duty bot %q", got)
		}
	})

	for _, tc := range []struct {
		name                       string
		stage                      string
		pauseSystem, owned, paused bool
		want                       string // "system", "other" or ""
	}{
		{"manager-to-system-unpaused-duty", "manager", false, true, false, "system"},
		{"manager-to-system-keeps-unpaused-manager", "manager", true, true, false, "other"},
		{"manager-to-system-paused-manager", "manager", true, true, true, ""},
		{"system-to-diagnosis-unowned", "system", true, false, false, ""},
	} {
		t.Run("stage-"+tc.name, func(t *testing.T) {
			f := setup(t, tc.pauseSystem)
			id, cause := newID(), "problem:invented-stall:"+newID()
			var owner *string
			if tc.owned {
				owner = &f.other
			}
			if tc.paused {
				lifecycleSQL(t, f.e, `UPDATE bot SET paused=true WHERE id=$1`, f.other)
			}
			lifecycleSQL(t, f.e, `INSERT INTO problem (id,cause,source,project_id,text,data,owner_bot_id,stall_since,stall_stage,stall_deadline)
				VALUES ($1,$2,'work-stall',$3,'Invented stall','{"stallKind":"system"}',$4,now()-interval '2 hours',$5,now()-interval '1 minute')`,
				id, cause, project, owner, tc.stage)
			write(t, f.e, func(q *Request) error {
				return advanceWorkStall(q, time.Now(), db.OpenWorkStallsRow{ID: id, StallStage: &tc.stage, StallKind: "system"}, false, true)
			})
			want := map[string]string{"system": f.system, "other": f.other, "": ""}[tc.want]
			if got := ownerOf(t, f.e, cause); got != want {
				t.Fatalf("owner after the stage change = %q, want %q", got, want)
			}
		})
	}
}
