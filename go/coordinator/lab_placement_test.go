package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A candidate list where every skip needs a changed setting refuses; a passing cause (offline, an update, a limit)
// keeps the work waiting.
func TestSettingsRefuse(t *testing.T) {
	roots := &candidate{Host: "owner-mac", Skipped: "checkout outside FLEET_PROJECT_ROOTS", Cause: "host:owner-mac:roots:dam"}
	forge := &candidate{Host: "windows", Skipped: "project forge connection unavailable", Cause: "host:windows:forge"}
	offline := &candidate{Host: "pds18", Skipped: "pds18 is offline", Cause: "host:pds18:offline"}
	if !settingsRefuse([]*candidate{roots, forge}) || !settingsRefuse(nil) {
		t.Fatal("settings-only skips must refuse")
	}
	if settingsRefuse([]*candidate{roots, offline}) || settingsRefuse([]*candidate{roots, {Host: "x"}}) {
		t.Fatal("a passing cause or a usable candidate must not refuse")
	}
}

// Requirement: a run pinned to a host with no subscription of its harness bound there fails with that reason.
// Risk: placement skips it on every pass and it waits in preparing for days (two reviewer runs pinned to pds18-native,
// 2026-11-27); a subscription that exists and is at its limit, or a run without a pin, must keep waiting.
func TestPinnedHostLacks(t *testing.T) {
	run := func(host string) *dispatchExecution {
		return &dispatchExecution{Dispatch: &dispatchSpec{Harness: "claude", Host: strPtr(host)}}
	}
	none := &candidate{Host: "pds18-native", Skipped: "no claude subscription of site-agents is bound to pds18-native (claude-owner on windows)", Cause: "host:pds18-native:subscription:claude"}
	limit := &candidate{Host: "pds18-native", Skipped: "claude-owner is over its weekly limit", Cause: "subscription:s1:limit"}
	if !pinnedHostLacks(run("pds18-native"), []*candidate{none}) {
		t.Fatal("a pinned host without the subscription must fail the run")
	}
	if pinnedHostLacks(run("pds18-native"), []*candidate{limit}) || pinnedHostLacks(run("pds18-native"), []*candidate{none, limit}) ||
		pinnedHostLacks(run(""), []*candidate{none}) || pinnedHostLacks(run("pds18-native"), nil) || pinnedHostLacks(&dispatchExecution{}, []*candidate{none}) {
		t.Fatal("a limit on a bound subscription, a run without a pin or without candidates must keep waiting")
	}
}

// A Lab trial, a pipeline agent step or a read-only start does not publish: its project settings go out with execution.forge off.
func TestPublishesAndWithoutForge(t *testing.T) {
	exp, read := "e1", "read"
	step := "run:step:0"
	if publishes(&dispatchExecution{ExperimentID: &exp}) || publishes(&dispatchExecution{Dispatch: &dispatchSpec{Access: &read}}) || publishes(&dispatchExecution{PipelineStepID: &step}) {
		t.Fatal("a Lab trial, a non-publishing pipeline agent step and a read-only start must not publish")
	}
	if !publishes(&dispatchExecution{PipelineStepID: &step, StepPublishes: true}) || publishes(&dispatchExecution{PipelineStepID: &step, StepPublishes: true, ExperimentID: &exp}) {
		t.Fatal("a publishing pipeline step publishes, except in Lab")
	}
	if !publishes(&dispatchExecution{}) {
		t.Fatal("a write start outside Lab publishes")
	}
	project := map[string]json.RawMessage{"execution": json.RawMessage(`{"forge":true,"tools":["node"]}`)}
	withoutForge(project)
	var ex struct {
		Forge bool     `json:"forge"`
		Tools []string `json:"tools"`
	}
	if err := json.Unmarshal(project["execution"], &ex); err != nil || ex.Forge || len(ex.Tools) != 1 {
		t.Fatalf("execution = %s", project["execution"])
	}
}

// What a step does decides publishing: coding-task and coding-task-reviewed run coding-worker steps that publish (its
// profile says publishing), doc-recognize-agent's read step does not (DAM Lab; #1085 had turned every step off).
func TestShippedPipelineStepsPublish(t *testing.T) {
	root := filepath.Join("..", "..", "config")
	profile := func(id string) rawObject {
		b, err := os.ReadFile(filepath.Join(root, "agents", id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var p rawObject
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	want := map[string]map[string]bool{
		"coding-task":          {"implement": true},
		"coding-task-reviewed": {"implement": true, "review": false, "fix": true},
		"doc-recognize-agent":  {},
	}
	for id, steps := range want {
		b, err := os.ReadFile(filepath.Join(root, "pipelines", id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var def struct {
			Steps []pipelineDefStep `json:"steps"`
		}
		if err := json.Unmarshal(b, &def); err != nil {
			t.Fatal(err)
		}
		agents := 0
		for i := range def.Steps {
			s := &def.Steps[i]
			if s.Kind != "agent" {
				continue
			}
			agents++
			got := stepPublishes(s, profile(s.Profile))
			if w := steps[s.ID]; got != w {
				t.Errorf("%s step %s (profile %s) publishes = %v, want %v", id, s.ID, s.Profile, got, w)
			}
		}
		if agents == 0 {
			t.Errorf("%s has no agent step", id)
		}
	}
}
