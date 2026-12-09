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

	// A legacy stall row (no stage yet) keeps its owner only while that bot is live and holds a Problem duty.
	for _, tc := range []struct {
		name, owner string
		tombstone   bool
		keep        bool
	}{
		{"legacy-owner-holds-duty", "system", false, true},
		{"legacy-owner-without-duty", "other", false, false},
		{"legacy-owner-deleted", "system", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, true)
			owner := map[string]string{"system": f.system, "other": f.other}[tc.owner]
			lifecycleSQL(t, f.e, `INSERT INTO problem (id,cause,source,text,data,owner_bot_id) VALUES ($1,$2,'work-stall','Invented legacy stall','{}',$3)`,
				newID(), systemWorkStallCause, owner)
			if tc.tombstone {
				tx, err := f.e.ownerStore.pool.Begin(f.e.ctx)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(f.e.ctx, `SELECT set_config('fleet.deleted','on',true)`); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(f.e.ctx, `UPDATE bot SET tombstoned_at=now() WHERE id=$1`, owner); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(f.e.ctx); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			write(t, f.e, func(q *Request) error {
				return recordWorkStall(q, now, now.Add(-time.Hour), "", "", workStallEvidence{Kind: "system", Reason: "Invented system stall"})
			})
			want := ""
			if tc.keep {
				want = owner
			}
			if got := ownerOf(t, f.e, systemWorkStallCause); got != want {
				t.Fatalf("legacy stall owner = %q, want %q", got, want)
			}
		})
	}

	// When the duty moves to another unpaused bot, the refresh moves the owned recovery Problem to it.
	t.Run("recovery-refresh-follows-duty", func(t *testing.T) {
		f := setup(t, false)
		cause := "task-recovery:" + newID() + ":result"
		lifecycleSQL(t, f.e, `INSERT INTO problem (id,cause,source,text,data,owner_bot_id) VALUES ($1,$2,'task-recovery','Run failed','{}',$3)`,
			newID(), cause, f.other)
		write(t, f.e, func(q *Request) error {
			open, err := q.db().ProblemOpenGet(q.ctx(), cause)
			if err != nil {
				return err
			}
			return refreshTaskRecoveryProblem(q, open, Problem{Cause: cause, Text: "Run failed again", Data: map[string]string{"executionId": newID()}})
		})
		if got := ownerOf(t, f.e, cause); got != f.system {
			t.Fatalf("recovery Problem owner after the duty moved = %q, want %q", got, f.system)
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
