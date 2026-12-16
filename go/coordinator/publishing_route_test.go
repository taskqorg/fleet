package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/projectpublisher"
)

// T-FLT-1066: the Hosts route row names why a host has no repository App route, from the same predicates as placement.
func TestPublishingRouteMissing(t *testing.T) {
	ref := contract.RepoRef{Provider: "github", Host: projectpublisher.Host, Slug: projectpublisher.Repo}
	pubCaps := []string{projectpublisher.Capability, projectpublisher.SourceCapability, string(contract.CapabilityArtifactStore)}
	remote := []string{projectpublisher.SourceCapability, string(contract.CapabilityArtifactStore)}
	okLogin := &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: true}}
	badLogin := &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: false}}
	pub := func(caps []string, l *[]contract.ForgeLogin) publishingHostView {
		return publishingHostView{id: projectpublisher.Executor, caps: caps, forgeLogins: l}
	}
	updating := pub(pubCaps, okLogin)
	updating.updating = "9.9.9"
	for _, tt := range []struct {
		name   string
		online []publishingHostView
		host   string
		caps   []string
		want   string
	}{
		{"publisher itself ready", []publishingHostView{pub(pubCaps, okLogin)}, projectpublisher.Executor, pubCaps, ""},
		{"remote host ready", []publishingHostView{pub(pubCaps, okLogin)}, "owner-mac", remote, ""},
		{"publisher offline", nil, "owner-mac", remote, "offline"},
		{"App login failed on publisher", []publishingHostView{pub(pubCaps, badLogin)}, projectpublisher.Executor, pubCaps, "login failed"},
		{"App login failed seen from a remote host", []publishingHostView{pub(pubCaps, badLogin)}, "windows", remote, "login failed"},
		{"publisher lacks capabilities", []publishingHostView{pub(nil, okLogin)}, "windows", remote, "does not advertise"},
		{"publisher updating", []publishingHostView{updating}, "owner-mac", remote, "updating"},
		{"publisher with login failed and no App caps", []publishingHostView{pub(nil, badLogin)}, projectpublisher.Executor, nil, "login failed"},
		{"remote host lacks source capability", []publishingHostView{pub(pubCaps, okLogin)}, "windows", nil, "lacks the capabilities"},
	} {
		if got := publishingRouteMissing(nil, tt.online, tt.host, tt.caps, ref); (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
			t.Errorf("%s: %q, want containing %q", tt.name, got, tt.want)
		}
	}
}

// A remote host that lost git (so its source capability) still shows a failed row with the cause.
func TestPublishingRouteReadinessRowStaysWithoutCapabilities(t *testing.T) {
	okLogin := &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: true}}
	pubCaps := []string{projectpublisher.Capability, projectpublisher.SourceCapability, string(contract.CapabilityArtifactStore)}
	online := []publishingHostView{
		{id: projectpublisher.Executor, caps: pubCaps, forgeLogins: okLogin},
		{id: "owner-mac", caps: []string{string(contract.CapabilityArtifactStore)}},
	}
	e, ok := publishingRouteReadiness(nil, online, "owner-mac", online[1].caps)
	if !ok || e.State != contract.ReadinessProbeStateFailed || e.Cause == nil || e.Detail == nil {
		t.Fatalf("row = %+v, %v; want a failed row with cause", e, ok)
	}
	if _, ok := publishingRouteReadiness(nil, online, "unlisted", nil); ok {
		t.Fatal("a host that is not polling got a row")
	}
}

// An update or drain of PDS18 never refuses the publishing calls of tasks already running: the App route stays ready.
func TestPublishingAppHostReadyWhilePublisherUpdating(t *testing.T) {
	caps := []string{projectpublisher.Capability, projectpublisher.SourceCapability}
	ok := &[]contract.ForgeLogin{{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: true}}
	h := publishingHostView{id: projectpublisher.Executor, caps: caps, forgeLogins: ok, updating: "9.9.9"}
	if !publishingAppHostReady(nil, []publishingHostView{h}) {
		t.Fatal("publishing call refused while the publisher is updating")
	}
}

// New placement on PDS18 is still refused while it is updating, even though its App route serves publishing calls.
func TestPublishingPlacementOnUpdatingPublisherRefused(t *testing.T) {
	v, target := "1.261214.0", "1.261215.0"
	if got := hostUpdatingTarget(&v, &contract.DrainReport{Fenced: true, Target: target}, mergedUpdate{}); got != target {
		t.Fatalf("drain target = %q, want %q", got, target)
	}
	e := openTestCoordinator(t, false)
	publisher := projectpublisher.Executor
	run := &dispatchExecution{
		DirectedBy: ptr(testOwnerEmail),
		Dispatch:   &dispatchSpec{ProjectID: ptr("fleet"), Harness: "codex", Host: ptr(publisher)},
		ProjectSnapshot: jsonBytes(doc{"settings": doc{
			"execution":    doc{"forge": true},
			"repos":        []doc{{"id": "main", "remote": "https://github.com/" + projectpublisher.Repo}},
			"environments": []doc{{"hostId": publisher, "checkoutPath": "/work/invented-publisher"}},
		}}),
	}
	k := &dispatchContext{
		hosts: map[string]dispatchHost{publisher: {ID: publisher, Holder: ptr(testOwnerEmail)}},
		caps: map[string][]string{publisher: {projectpublisher.Capability, projectpublisher.SourceCapability,
			string(contract.CapabilityArtifactStore)}},
		forgeLogins:   map[string]*[]contract.ForgeLogin{publisher: {{Provider: projectpublisher.Mode, Host: projectpublisher.Host, Ok: true}}},
		persistedSeen: map[string]float64{publisher: float64(nowMs())},
		updating:      map[string]string{publisher: target},
		loads:         map[string]*hostLoadObservation{publisher: hostLoadFromContract(testPlacementLoad(), nowMs())},
	}
	placementDefectPass(t, e, true, func(q *Request) {
		cs, err := e.app.rankFixedCandidates(q, run, k)
		if err != nil || len(cs) != 1 {
			t.Fatalf("rank: %d candidates, error %v", len(cs), err)
		}
		if code, _ := ClassifyCauseString(cs[0].Cause); code != RefusalHostUpdating {
			t.Fatalf("placement on updating PDS18 = %q (%s), want %q", cs[0].Cause, cs[0].Skipped, RefusalHostUpdating)
		}
	})
}
