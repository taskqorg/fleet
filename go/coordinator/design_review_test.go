package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

func TestDesignOriginalDimensionsAndRecipe(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 390, 844))); err != nil {
		t.Fatal(err)
	}
	if checkDesignPNG(buf.Bytes(), designMatrix[1]) != nil || checkDesignPNG(buf.Bytes(), designMatrix[0]) == nil || checkDesignPNG(buf.Bytes()[:48], designMatrix[1]) == nil {
		t.Fatal("wrong or truncated matrix PNG")
	}
	var req contract.DesignOfferRequest
	_ = json.Unmarshal([]byte(`{"repository":"repo","requestId":"r","options":[]}`), &req)
	if designEvidence(&req, nil) == nil {
		t.Fatal("empty options")
	}
}

// The dispatcher gives the Fleet design stage a writable draft and no forge publication path.
func TestDesignStageDoesNotPublish(t *testing.T) {
	run := dispatchExecution{AgentConfig: jsonBytes(doc{"id": designProfileID}), Dispatch: &dispatchSpec{ProjectID: ptr("fleet")}}
	if publishes(&run) {
		t.Fatal("Fleet designer received publishing access")
	}
	run.AgentConfig = jsonBytes(doc{"id": "coding-worker"})
	if !publishes(&run) {
		t.Fatal("build profile lost its existing access")
	}
	ps, _, err := presetsOf(nil, "fleet")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == "design" && (p.Role != "designer" || p.Profile != "" || p.Branch) {
			t.Fatalf("unexpected preview preset: %+v", p)
		}
	}
	project := rawObject{
		"repos": jsonBytes([]doc{
			{"id": "main", "remote": "https://github.com/taskqorg/fleet.git", "connection": "invented-secret"},
			{"id": "docs", "remote": "https://github.com/taskqorg/specq.git", "connection": "invented-context-connection"},
			{"id": "other", "remote": "https://github.com/taskqorg/other.git"},
		}),
		"environments": jsonBytes([]doc{
			{"hostId": "preview-host", "repo": "docs", "checkoutPath": "/invented/docs"},
			{"hostId": "preview-host", "repo": "main", "checkoutPath": "/invented/fleet"},
			{"hostId": "preview-host", "repo": "other", "checkoutPath": "/invented/other"},
		}),
		"contextSources": jsonBytes([]contract.ContextSource{{
			Repo: "docs", Revision: strings.Repeat("a", 40),
			Core: []contract.ContextSourceFile{{Path: "rules.md", Sha256: strings.Repeat("b", 64)}},
		}}),
		"execution": jsonBytes(doc{"forge": true, "tools": []string{"browser"}}),
		"worktree":  jsonBytes(doc{"linkPaths": []string{"shared-path"}}),
	}
	start := &contract.StartPayload{Harness: ptr("codex"), Project: project, WorkingDirectory: ptr("/invented/override")}
	profile := rawObject{"settings": jsonBytes(doc{"sandbox": false})}
	if err := restrictFleetDesignStart(start, profile, "preview-host"); err != nil {
		t.Fatal(err)
	}
	var parsed contract.ProjectContext
	if err := json.Unmarshal(jsonBytes(start.Project), &parsed); err != nil {
		t.Fatal(err)
	}
	if start.WorkingDirectory != nil || start.Branch == nil || *start.Branch || isTrue(start.GitNetwork) ||
		parsed.Execution == nil || isTrue(parsed.Execution.Forge) || !slices.Equal(parsed.Execution.Tools, []string{"node", "pnpm", "browser"}) ||
		len(parsed.Environments) != 2 || deref(parsed.Environments[0].CheckoutPath) != "/invented/fleet" ||
		len(parsed.Repos) != 2 || parsed.Repos[0].Connection != nil || len(parsed.Worktree.LinkPaths) != 0 ||
		!bytes.Equal(profile["settings"], []byte(`{"sandbox":true}`)) {
		t.Fatalf("preview start has incorrect bindings: %d repositories, %d checkouts", len(parsed.Repos), len(parsed.Environments))
	}
	if deref(parsed.Repos[1].Id) != "docs" || parsed.Repos[1].Connection != nil ||
		deref(parsed.Environments[1].Repo) != "docs" || deref(parsed.Environments[1].CheckoutPath) != "/invented/docs" ||
		len(parsed.ContextSources) != 1 {
		t.Fatal("the executor needs the pinned context repository and local host binding without a Git connection")
	}
}

func TestDesignOfferQuestionAndWebCard(t *testing.T) {
	req := contract.DesignOfferRequest{
		Repository: "github.com/taskqorg/fleet",
		Options: []contract.DesignReviewOption{
			{
				Key:   "A",
				Label: "the warning above the evidence",
				Cases: []contract.DesignReviewCase{{
					ScopeKey: "main",
					Frames: []contract.DesignReviewFrame{
						{Viewport: "desktop", Theme: "dark", ArtifactId: "art-1"},
						{Viewport: "mobile", Theme: "light", ArtifactId: "art-2"},
					},
				}},
			},
		},
	}

	// Single option: plain wording and Russian web card.
	cardOne := designOfferCard(telegramDecisionData{DesignOffer: &designSeal{Request: req}}, "ru")
	if cardOne.Decision != say("ru", "designOfferOneDraft", "") {
		t.Fatalf("unexpected single-option Russian decision: %q", cardOne.Decision)
	}
	if len(cardOne.Options) != 2 || cardOne.Options[0].Label != "A: the warning above the evidence" || len(cardOne.Options[0].ImageArtifactIds) != 2 {
		t.Fatalf("unexpected single-option card options: %+v", cardOne.Options)
	}
	if cardOne.Options[1].Value != designRework || cardOne.OnSilence != say("ru", "designOfferWaiting", "") {
		t.Fatalf("unexpected rework/silence on Russian card: %+v", cardOne)
	}

	// Several options: plural wording and both options plus rework.
	req.Options = append(req.Options, contract.DesignReviewOption{
		Key:   "B",
		Label: "the warning beside the status",
	})
	cardMany := designOfferCard(telegramDecisionData{DesignOffer: &designSeal{Request: req}}, "ru")
	if cardMany.Decision != say("ru", "designOfferSeveralDrafts", "") {
		t.Fatalf("unexpected multi-option Russian decision: %q", cardMany.Decision)
	}
	if len(cardMany.Options) != 3 || cardMany.Options[1].Label != "B: the warning beside the status" {
		t.Fatalf("unexpected multi-option card options: %+v", cardMany.Options)
	}
}
