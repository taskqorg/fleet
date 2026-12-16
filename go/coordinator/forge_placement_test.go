package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestDispatcherRefusesMissingProjectEnvironment(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "placement-env"
	const listed, unlisted = "listed-host", "unlisted-host"
	const repo = "example/placement-env"
	environments := []doc{{"hostId": listed, "checkoutPath": "/work/placement-env"}}
	caps := []string{contract.ForgeCapability(repo), contract.ToolCapability("podman"), string(contract.CapabilityStartAccessV1)}
	now := nowMs()
	k := &dispatchContext{
		hostIDs: []string{listed, unlisted},
		hosts: map[string]dispatchHost{
			listed: {ID: listed, Holder: ptr(testOwnerEmail)}, unlisted: {ID: unlisted, Holder: ptr(testOwnerEmail)},
		},
		caps:          map[string][]string{listed: caps, unlisted: caps},
		roots:         map[string][]string{unlisted: {"/work"}},
		persistedSeen: map[string]float64{listed: float64(now), unlisted: float64(now)},
		loads: map[string]*hostLoadObservation{
			listed: hostLoadFromContract(testPlacementLoad(), now), unlisted: hostLoadFromContract(testPlacementLoad(), now),
		},
	}
	for _, tc := range []struct {
		name      string
		execution doc
		access    string
		wantSkip  bool
		empty     bool
		checkout  bool
	}{
		{"forge publisher", doc{"forge": true}, "write", true, false, false},
		{"forge publisher without environments", doc{"forge": true}, "write", true, true, false},
		{"development environment", doc{"environment": doc{"image": "example.invalid/dev:1"}, "tools": []string{"podman"}}, "read", true, false, false},
		{"development environment without bindings", doc{"environment": doc{"image": "example.invalid/dev:1"}}, "read", true, true, false},
		{"nonpublishing forge", doc{"forge": true}, "read", false, false, false},
		{"checkout-only worker with working directory", doc{}, "read", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectID := project + "-" + strings.ReplaceAll(tc.name, " ", "-")
			settings := doc{
				"id": projectID, "name": "Placement environment", "contextFiles": []string{},
				"execution": tc.execution, "environments": environments,
				"repos": []doc{{"id": "main", "remote": "https://github.com/" + repo, "forge": "github"}},
			}
			snapshot := doc{"settings": settings}
			liveSettings := doc{}
			for key, value := range settings {
				liveSettings[key] = value
			}
			liveSettings["execution"] = doc{"environment": doc{"image": "example.invalid/live:1"}, "tools": []string{"podman"}}
			if tc.wantSkip {
				liveSettings["execution"] = doc{}
			}
			if tc.empty {
				settings["environments"] = []doc{}
			}
			e.opInto(t, "project_create", doc{
				"id": projectID, "requestId": "create-" + projectID,
				"content": doc{"settings": liveSettings, "contextFiles": []doc{}},
			}, e.ownerHeaders(), &projectWriteResult{})
			run := &dispatchExecution{
				DirectedBy:      ptr(testOwnerEmail),
				Dispatch:        &dispatchSpec{ProjectID: ptr(projectID), Harness: "codex", Access: ptr(tc.access)},
				ProjectSnapshot: jsonBytes(snapshot),
			}
			if tc.checkout {
				run.AgentConfig = jsonBytes(doc{"id": "coding-worker"})
				run.Dispatch.WorkingDirectory = ptr("/work/placement-env")
			}
			placementDefectPass(t, e, true, func(q *Request) {
				cs, err := e.app.rankFixedCandidates(q, run, k)
				if err != nil || len(cs) != 2 {
					t.Fatalf("rank: %d candidates, error %v", len(cs), err)
				}
				for _, c := range cs {
					want := (c.Host == unlisted || tc.empty) && tc.wantSkip
					if got := c.Cause == "host:"+c.Host+":no-environment"; got != want {
						t.Errorf("%s: cause = %q, missing environment refusal = %v, want %v", c.Host, c.Cause, got, want)
					}
					if !want && c.Skipped != "" {
						t.Errorf("%s should be eligible: %s", c.Host, c.Skipped)
					}
					if want && (!strings.Contains(c.Skipped, c.Host) || !strings.Contains(c.Skipped, "no environment for project "+projectID)) {
						t.Errorf("skip reason = %q, want host and missing project environment", c.Skipped)
					}
				}
				if tc.wantSkip && !tc.empty && !tc.checkout {
					run.Dispatch.Last = ptr(unlisted)
					ranked, err := e.app.rankFixedCandidates(q, run, k)
					if err != nil {
						t.Fatal(err)
					}
					best, _, held := dispatchChoice(ranked)
					if best == nil || held != nil || best.Host != listed || best.move == nil || best.move.Cause != missingProjectEnvironmentCause(unlisted) {
						t.Fatalf("taskless continuation did not move off %s: best=%+v held=%+v", unlisted, best, held)
					}
				}
			})
		})
	}
}

func TestPlacementMisfireDoesNotCountAsRetry(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "retry-host"
	const unready = "preparation failed: project-forge-unready"
	e.registerHost(t, host)
	for _, tc := range []struct {
		name, failure, frozenHost, liveHost string
		wantExempt                          bool
	}{
		{"outside frozen environments", unready, "other-host", host, true},
		{"inside frozen environments", unready, host, "other-host", false},
		{"another failure", "preparation failed: git", "other-host", host, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectID := "retry-" + strings.ReplaceAll(tc.name, " ", "-")
			e.opInto(t, "project_create", doc{
				"id": projectID, "requestId": "create-" + projectID,
				"content": doc{"settings": doc{"id": projectID, "name": projectID, "contextFiles": []string{},
					"environments": []doc{{"hostId": tc.liveHost, "checkoutPath": "/work/retry"}}}, "contextFiles": []doc{}},
			}, e.ownerHeaders(), &projectWriteResult{})
			taskID, sid, runID := newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, runID, "failed")
			snapshot := doc{"settings": doc{"environments": []doc{{"hostId": tc.frozenHost}}}}
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, project_id=$4, data=$3 WHERE id=$1`,
				runID, host, jsonBytes(doc{"error": tc.failure, "projectSnapshot": snapshot}), projectID)
			placementDefectPass(t, e, true, func(q *Request) {
				task, err := taskLoad(q, taskID)
				if err != nil {
					t.Fatal(err)
				}
				key := workStallKey{TaskID: taskID, ExecutionID: runID, Kind: "blocked", Blocker: "connection"}
				sig, err := stallRetrySignature(q, task, key, db.TaskAcceptanceExecutionRow{}, "retry")
				if err != nil || (sig == "") != tc.wantExempt {
					t.Fatalf("signature = %q, error = %v, want exemption = %v", sig, err, tc.wantExempt)
				}
				now := time.Now()
				r, progress, err := taskRecoveryBudget(q, now, task, db.TaskRecovery{
					TaskID: taskID, ExecutionID: &runID, Turns: recoveryLimit, Deadline: now.Add(recoveryWindow),
				})
				if err != nil || (recoveryStopReason(now, r, progress) == "") != tc.wantExempt {
					t.Fatalf("budget after failure: turns=%d, refusal=%q, error=%v", r.Turns, recoveryStopReason(now, r, progress), err)
				}
			})
		})
	}
}
