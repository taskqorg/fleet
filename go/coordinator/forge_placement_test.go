package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestHostLacksEnvironment(t *testing.T) {
	cos := []projectEnvironment{{HostID: "owner-mac"}, {HostID: "pds18-native"}}
	for host, want := range map[string]bool{"windows": true, "owner-mac": false, "pds18-native": false} {
		if got := hostLacksEnvironment(cos, host); got != want {
			t.Errorf("%s: lacks = %v, want %v", host, got, want)
		}
	}
	if hostLacksEnvironment(nil, "windows") {
		t.Error("a project with no declared environments has no host list")
	}
}

func TestNeedsHostEnvironment(t *testing.T) {
	cos := []projectEnvironment{{HostID: "owner-mac"}}
	for name, tc := range map[string]struct {
		forge, publishing, devEnv bool
		cos                       []projectEnvironment
		host                      string
		want                      bool
	}{
		"forge publish, unlisted host":   {true, true, false, cos, "windows", true},
		"forge publish, listed host":     {true, true, false, cos, "owner-mac", false},
		"forge publish, no environments": {true, true, false, nil, "windows", false},
		"dev environment, unlisted host": {false, false, true, cos, "windows", true},
		"forge but not publishing":       {true, false, false, cos, "windows", false},
		"nothing needed":                 {false, false, false, cos, "windows", false},
	} {
		if got := needsHostEnvironment(tc.forge, tc.publishing, tc.devEnv, tc.cos, tc.host); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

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
	}{
		{"forge publisher", doc{"forge": true}, "write", true},
		{"development environment", doc{"environment": doc{"image": "example.invalid/dev:1"}, "tools": []string{"podman"}}, "read", true},
		{"nonpublishing forge", doc{"forge": true}, "read", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projectID := project + "-" + strings.ReplaceAll(tc.name, " ", "-")
			settings := doc{
				"id": projectID, "name": "Placement environment", "contextFiles": []string{},
				"execution": tc.execution, "environments": environments,
				"repos": []doc{{"id": "main", "remote": "https://github.com/" + repo, "forge": "github"}},
			}
			e.opInto(t, "project_create", doc{
				"id": projectID, "requestId": "create-" + projectID,
				"content": doc{"settings": settings, "contextFiles": []doc{}},
			}, e.ownerHeaders(), &projectWriteResult{})
			run := &dispatchExecution{
				DirectedBy:      ptr(testOwnerEmail),
				Dispatch:        &dispatchSpec{ProjectID: ptr(projectID), Harness: "codex", Access: ptr(tc.access)},
				ProjectSnapshot: jsonBytes(doc{"settings": settings}),
			}
			placementDefectPass(t, e, true, func(q *Request) {
				cs, err := e.app.rankFixedCandidates(q, run, k)
				if err != nil || len(cs) != 2 {
					t.Fatalf("rank: %d candidates, error %v", len(cs), err)
				}
				for _, c := range cs {
					want := c.Host == unlisted && tc.wantSkip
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
		name, failure, frozenHost string
		wantExempt                bool
	}{
		{"outside frozen environments", unready, "other-host", true},
		{"inside frozen environments", unready, host, false},
		{"another failure", "preparation failed: git", "other-host", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskID, sid, runID := newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, runID, "failed")
			snapshot := doc{"settings": doc{"environments": []doc{{"hostId": tc.frozenHost}}}}
			lifecycleSQL(t, e, `UPDATE execution SET host_id=$2, project_id='hello-world', data=$3 WHERE id=$1`,
				runID, host, jsonBytes(doc{"error": tc.failure, "projectSnapshot": snapshot}))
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
			})
		})
	}
}
