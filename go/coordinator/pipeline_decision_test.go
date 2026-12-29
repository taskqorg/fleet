package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"fleet/contract"
)

// L9 Pipeline step: a step whose answer is missing blocks what needs it, and an external call with an unknown outcome is
// never repeated. The failures are skipped work, and a purchase or a message that happens twice.
func TestPipelineStep(t *testing.T) {
	const selected, skipped, blocked = contract.PipelineDecisionOutcomeSelected, contract.PipelineDecisionOutcomeNotSelected, contract.PipelineDecisionOutcomeBlocked
	for when, answers := range map[string]map[string]contract.PipelineDecisionOutcome{
		`{"kind":"enum","source":{"step":"route","path":["action"]},"domain":["keep","review"],"equals":"review"}`: {
			`{"action":"review"}`: selected, `{"action":"keep"}`: skipped, `{"action":"maybe"}`: blocked, `{"action":false}`: blocked,
			`{"action":null}`: blocked, `{}`: blocked},
		`{"kind":"boolean","source":{"step":"route","path":["review"]},"equals":true}`: {
			`{"review":true}`: selected, `{"review":false}`: skipped, `{"review":"false"}`: blocked, `{}`: blocked},
	} {
		condition, err := parsePipelineWhen(json.RawMessage(when))
		if err != nil {
			t.Fatal(err)
		}
		for output, want := range answers {
			if got := pipelineConditionDecision(condition, json.RawMessage(output), 1).Outcome; got != want {
				t.Errorf("answer %s: the step is %s, want %s", output, got, want)
			}
		}
	}

	for observation, want := range map[string]int{"unconfirmed": 409, "confirmed": 0} {
		run := &runRecord{Definition: pipelineDef{Steps: []pipelineDefStep{{ID: "buy", Kind: "api"}}}, Steps: []runStep{{ID: "buy", Observation: observation}},
			Plan: &contract.PipelinePlan{Entries: []contract.PipelinePlanEntry{{Id: "buy", Activation: contract.PipelineActivationSelected}}}}
		var refused *HTTPError
		code := 0
		if errors.As(recoveryFence(nil, run), &refused) {
			code = refused.Code
		}
		if code != want {
			t.Errorf("rerun of a call that is %s: %d, want %d", observation, code, want)
		}
	}

	// The result of a run is its picture or clip, not the JSON or the logs beside it.
	stored := []fileRef{}
	for _, name := range []string{"gen/output.json", "gen/image.png", "check/output.json", "check/script.stdout", "check/image.json", "check/image.png", "check/notes.json"} {
		stored = append(stored, fileRef{ArtifactID: name, Path: name})
	}
	for _, c := range []struct {
		result contract.PipelineCanonicalResult
		want   string
	}{
		{contract.PipelineCanonicalResult{Mode: "static", StepId: "check"}, "check/image.png check/notes.json"},
		{contract.PipelineCanonicalResult{Mode: "static", StepId: "none"}, ""},
		{contract.PipelineCanonicalResult{Mode: "finalizer", StepId: "check", SelectedSources: []contract.PipelineInputBinding{{ArtifactId: "gen/image.png"}, {ArtifactId: "gen/output.json"}}}, "gen/image.png"},
	} {
		got := []string{}
		for _, f := range pipelineResultFiles(&c.result, stored) {
			got = append(got, f.Path)
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("the result files of %s %s: %v, want %s", c.result.Mode, c.result.StepId, got, c.want)
		}
	}

	// A reader gets the stored file of a large output, never its base64.
	picture := &contract.PipelineArtifactRef{ArtifactId: "a", Sha256: "b"}
	large := &pipelineResult{Outputs: map[string]json.RawMessage{"gen": jsonBytes(strings.Repeat("x", 70000)), "check": json.RawMessage(`{"ok":true}`)}, Sources: []pipelineSource{}}
	read := string(jsonBytes(large.readable([]contract.PipelinePlanEntry{{Id: "gen", Output: picture}, {Id: "check", Output: picture}})))
	if want := `{"outputs":{"check":{"ok":true},"gen":{"artifactId":"a","sha256":"b"}},"sources":[]}`; read != want {
		t.Errorf("a run with a large output reads %s, want %s", read, want)
	}
	// On the hub a run is its short form, and a result over the reply cap keeps only its error and the handles.
	for size, want := range map[int]bool{10: true, agentHubMaxReplyBytes: false} {
		short, err := hubPipelineAnswer(contract.PipelineGetReply{Id: "r", State: "succeeded", Context: json.RawMessage(`{"secret":1}`), Outcome: &contract.PipelineRunOutcome{Files: []contract.PipelineResultFile{{ArtifactId: "a"}}},
			CanonicalResult: &contract.PipelineCanonicalResult{StepId: "check"}, Result: jsonBytes(doc{"outputs": doc{"gen": "g", "check": strings.Repeat("x", size)}, "sources": []string{}, "error": "why"})})
		if err != nil || !strings.Contains(string(short.Result), "why") || strings.Contains(string(short.Result), "check") != want || (short.Truncated == nil) != want || short.Context != nil || len(short.Outcome.Files) != 1 || strings.Contains(string(short.Result), "gen") {
			t.Errorf("a run with a result of %d bytes on the hub: %v %.300s", size, err, jsonBytes(short))
		}
	}

	for _, c := range []struct {
		experiment, file string
		several          bool
		want             string
	}{
		{"", "gen/image.png", false, "Result of image-quick: a red boat"}, {"", "gen/image.png", true, "Result of image-quick, image.png: a red boat"},
		{"", "gen/notes.json", true, ""}, {"lab", "gen/image.png", false, ""},
	} {
		run := &runRecord{ExperimentID: c.experiment, SelectedMethod: "image-quick", Example: json.RawMessage(`{"query":"a red\nboat"}`)}
		if got := run.resultSummary(fileRef{Path: c.file}, c.several); got != c.want {
			t.Errorf("the summary of %s: %q, want %q", c.file, got, c.want)
		}
	}

	// After a lost answer Fleet takes over the provider's job only when it is the one it asked for.
	tool := &contract.GatewayTool{AdoptMatch: ptr("image"), AdoptFields: []string{"prompt"}}
	asked := pipelineRule{"image": json.RawMessage(`"a.png"`), "prompt": json.RawMessage(`"tree"`)}
	for job, want := range map[string]bool{
		`{"image":"a.png","prompt":"tree"}`:  true,
		`{"image":"a.png","prompt":"house"}`: false,
		`{"image":"b.png","prompt":"tree"}`:  false,
		`{"image":"a.png"}`:                  false,
	} {
		if got := jobMatchesRaw(pipelineRuleOf(json.RawMessage(job)), asked, tool); got != want {
			t.Errorf("job %s is ours: %t, want %t", job, got, want)
		}
	}
	const started = 1794400000000.0
	for at, want := range map[float64]bool{started: true, started / 1000: true, started - 6000: false, started + 7000: false} {
		if got := jobCreatedDuring(at, started, started+1000); got != want {
			t.Errorf("job of %.0f belongs to this call: %t, want %t", at, got, want)
		}
	}

	// An input that no later read can bring fails the run at once, in the gateway's words and without a hint it cannot use.
	for _, c := range []struct {
		code, output, want string
		status             int
	}{
		{"file-not-found", `{"error":"file-not-found","reason":"no such file"}`, "input:a: file-not-found: no such file", 400},
		{"reply-too-large", `{"error":"reply-too-large","reason":"the file has 9 bytes","hint":"read its end with tailBytes"}`, "input:a: reply-too-large: the file has 9 bytes", 400},
		{"access-unreachable", `{"text":"no route"}`, "input:a: access-unreachable: no route", 503},
	} {
		var refused *HTTPError
		if !errors.As(refInputUnread("a", contract.CallLine{ErrorCode: &c.code, Output: json.RawMessage(c.output)}), &refused) || refused.Code != c.status || refused.Msg != c.want {
			t.Errorf("%s: %+v, want %d %q", c.code, refused, c.status, c.want)
		}
	}

	// An interrupted script is repeated only when its host proved that this very launch left nothing running.
	for _, c := range []struct {
		name   string
		change func(*scriptProofExecution, *scriptRecoveryCommand, *scriptProofEvent)
		want   bool
	}{
		{"proved", func(*scriptProofExecution, *scriptRecoveryCommand, *scriptProofEvent) {}, true},
		{"proof of another run", func(_ *scriptProofExecution, _ *scriptRecoveryCommand, e *scriptProofEvent) { e.ExecutionID = "other" }, false},
		{"proof of another launch", func(_ *scriptProofExecution, _ *scriptRecoveryCommand, e *scriptProofEvent) {
			e.ID = "event:script:other-17"
		}, false},
		{"outcome of the launch known", func(_ *scriptProofExecution, c *scriptRecoveryCommand, _ *scriptProofEvent) { c.Status = "started" }, false},
		{"a process survived", func(_ *scriptProofExecution, _ *scriptRecoveryCommand, e *scriptProofEvent) {
			e.Data.Survived = ptr(true)
		}, false},
		{"the launch may still happen", func(_ *scriptProofExecution, _ *scriptRecoveryCommand, e *scriptProofEvent) {
			e.Data.LaunchWindowUnresolved = ptr(true)
		}, false},
		{"not settled", func(_ *scriptProofExecution, _ *scriptRecoveryCommand, e *scriptProofEvent) { e.Data.Resolved = nil }, false},
	} {
		execution := scriptProofExecution{ID: "script", HostID: "host", PipelineStepID: "step", Actor: "program-worker"}
		command := scriptRecoveryCommand{ID: "command", Kind: "script", Status: "unknown", ExecutionID: "script", HostID: "host"}
		event := scriptProofEvent{ID: "event:script:command-17", Seq: ptr(int64(17)), ExecutionID: "script", Type: "process.reconciled"}
		event.Data.OwnedProcesses, event.Data.Resolved, event.Data.Survived, event.Data.LaunchWindowUnresolved = ptr(int64(1)), ptr(true), ptr(false), ptr(false)
		c.change(&execution, &command, &event)
		if got := scriptRecoveryProven(&execution, &command, &event, "step"); got != c.want {
			t.Errorf("script, %s: repeated %t, want %t", c.name, got, c.want)
		}
	}
	if _, err := scriptRecoveryLaunch([]scriptRecoveryCommand{{ID: "a", Kind: "script"}, {ID: "b", Kind: "script"}}); err == nil {
		t.Error("a script with a second launch is repeated")
	}
}
