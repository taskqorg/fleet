package main

import (
	"encoding/json"
	"testing"
)

func TestAssetJobIdentity(t *testing.T) {
	// Requirement: S7 adopts only exact original inputs; risk: a charged unrelated task is adopted after a lost POST.
	tool := mapOf(providerTools("meshy")["image_to_image"])
	args := doc{"reference_image_urls": []any{"data:image/png;base64,a", "data:image/png;base64,b"}, "prompt": "own character", "ai_model": "nano-banana-2", "generate_multi_view": true}
	clone := func() doc { var x doc; json.Unmarshal(jsonBytes(args), &x); return x }
	if !jobMatches(clone(), args, tool) {
		t.Fatal("exact identity refused")
	}
	for _, field := range []string{"reference_image_urls", "prompt", "ai_model", "generate_multi_view"} {
		x := clone()
		delete(x, field)
		if jobMatches(x, args, tool) {
			t.Fatalf("missing %s adopted", field)
		}
	}
	for field, value := range (doc{"reference_image_urls": []any{"data:image/png;base64,b", "data:image/png;base64,a"}, "prompt": "other", "ai_model": "other", "generate_multi_view": false}) {
		x := clone()
		x[field] = value
		if jobMatches(x, args, tool) {
			t.Fatalf("changed %s adopted", field)
		}
	}
	if jobMatches(doc{"image_urls": args["reference_image_urls"]}, args, tool) {
		t.Fatal("output views substituted for request inputs")
	}
	if jobMatches(clone(), args, doc{}) {
		t.Fatal("undeclared identity adopted")
	}
	started := float64(1794400000000)
	if !jobCreatedDuring(started/1000, started, started+1000) || !jobCreatedDuring(started, started, started+1000) {
		t.Fatal("timestamp units")
	}
	if jobCreatedDuring(0, started, started+1000) || jobCreatedDuring(started-6000, started, started+1000) || jobCreatedDuring(started+7000, started, started+1000) {
		t.Fatal("task outside attempt adopted")
	}
}

func TestSourceRigIdentity(t *testing.T) {
	// Requirement: source rig is bound to the exact generated task and height; risk: a different rig is adopted after lost POST.
	tool := mapOf(providerTools("meshy")["rigging"])
	args := doc{"input_task_id": "invented-task", "height_meters": 2.05}
	for _, candidate := range []doc{{"input_task_id": "invented-task"}, {"height_meters": 2.05}, {"input_task_id": "other", "height_meters": 2.05}, {"input_task_id": "invented-task", "height_meters": 1.8}} {
		if jobMatches(candidate, args, tool) {
			t.Fatal("incomplete/different rig identity adopted", candidate)
		}
	}
	if !jobMatches(args, args, tool) {
		t.Fatal("exact rig identity rejected")
	}
}

// providerTools: a provider's tools by name, each an open object (method, idempotent); none for an unknown one.
func providerTools(name string) rawObject {
	p, ok := gatewayProviders[name]
	if !ok {
		return nil
	}
	t, _ := openObject(jsonBytes(p.Tools))
	return t
}
