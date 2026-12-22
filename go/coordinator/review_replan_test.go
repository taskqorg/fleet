package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func seedReplanStore(t *testing.T, e *testCoordEnv) {
	t.Helper()
	var mu sync.Mutex
	objects := make(map[string][]byte)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			objects[r.URL.Path], _ = io.ReadAll(r.Body)
			return
		}
		raw, ok := objects[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(raw)
		}
	}))
	t.Cleanup(srv.Close)
	keys := t.TempDir()
	before := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = before })
	if err := os.WriteFile(filepath.Join(keys, "review-replan-store.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	location := defaultLocations[0]
	e.registerHost(t, location)
	lifecycleSQL(t, e, `INSERT INTO store (id, host_id, bucket, endpoint, state)
		VALUES ('review-replan-store', $1, 'fleet', $2, 'reachable')`, location, srv.URL)
}

func seedReviewText(t *testing.T, e *testCoordEnv, executionID, report string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO event(id, type, execution_id, payload, delta)
		VALUES ($1,'result',$2,$3,false)`, newID(), executionID, jsonBytes(doc{
		"data": doc{"result": report, "fleetNormalized": doc{"completed": true}},
	}))
}

func TestReviewReplanPreservesNewerTaskFields(t *testing.T) {
	task := db.Task{ID: "invented-task", ExpectedOutcome: ptr("Newer acceptance wording."), CompletionRequirements: jsonBytes(doc{"liveCheck": "Original check"})}
	plan := reviewReplan{OldText: "Original task wording.", OldLiveCheck: "Original check",
		ProposedText: ptr("Replanned acceptance."), ProposedLiveCheck: ptr("Read the new receipt.")}
	fields, changed := reviewReplanFields(task, &plan)
	if !changed || fields.ExpectedOutcome != nil || deref(fields.LiveCheck) != "Read the new receipt." {
		t.Fatalf("replan overwrote a newer task edit or dropped an unaffected amendment: %+v", fields)
	}
}

func TestReviewReplanInputsAndOutcomeBoundaries(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		if !isTrue(gatewayProviders[provider].Tools["review_replan_document"].TextReply) {
			t.Errorf("%s design documents need the gateway text reply envelope", provider)
		}
	}
	const markdown = "# Decisions\n\nKeep the receipt.\n"
	if got := replanDocumentText(jsonBytes(doc{"text": markdown})); got != markdown {
		t.Fatalf("replan document text = %q", got)
	}
	noPR := reviewReplanForgeEvidence(context.Background(), nil, reviewConvergenceRefusal{}, nil,
		"Read docs/contracts/task-lifecycle.md#delivery-and-proof-states.")
	if noPR.Complete || !strings.Contains(noPR.Designs, "docs/contracts/task-lifecycle.md") ||
		!strings.Contains(noPR.Designs, "Original unavailable") {
		t.Fatalf("design evidence without a bound repository = %+v", noPR)
	}
	revision := strings.Repeat("1", 40)
	explicit := replanDesignPaths("https://github.com/taskqorg/specq/blob/" + revision + "/docs/decisions.md")
	repos := []projectRepo{{Remote: "https://github.com/taskqorg/fleet"}, {Remote: "https://github.com/taskqorg/specq"}}
	if len(explicit) != 1 {
		t.Fatalf("explicit link did not parse: %+v", explicit)
	}
	repo, found := replanDesignRepo(explicit[0], contract.RepoRef{}, repos)
	if !found || repo.Slug != "taskqorg/specq" || explicit[0].Revision != revision {
		t.Fatalf("explicit design citation did not bind its configured repository: %+v", explicit)
	}
	if _, found := replanDesignRepo(explicit[0], contract.RepoRef{}, repos[:1]); found {
		t.Fatal("unconfigured design repository was accepted")
	}
	report := "F1 [brief-design] docs/brief.md#goal: Real finding.\n" +
		"````text\nF2 [brief-design] docs/brief.md#example: Quoted example.\n```\n" +
		"F3 [brief-design] docs/brief.md#nested: Still quoted.\n````\n" +
		"F4 [brief-design] -: Uncited.\nF5 [brief-design] arbitrary text: Uncited.\nF6 [brief-design] task text L12: Valid.\n" +
		"F7 [brief-design] ../README.md#verification: Outside the repository.\n"
	if want := []string{"docs/brief.md#goal", "task text L12"}; !slices.Equal(designThemeClauses(report), want) {
		t.Fatalf("themes = %v want %v", designThemeClauses(report), want)
	}
	indentedFence := "```text\n    ```\nF1 [brief-design] docs/brief.md#quoted: Still inside the example.\n```\n"
	if themes := designThemeClauses(indentedFence); len(themes) != 0 {
		t.Fatalf("an indented example fence introduced findings: %v", themes)
	}
	text := "https://github.com/taskqorg/fleet/blob/main/docs/designs/fleet-delivery-pipeline.md#review-rounds-are-bounded docs/contracts/task-lifecycle.md //github.com/other/spec/blob/revised/docs/contracts/task-lifecycle.md"
	want := []replanDesignReference{
		{Path: "docs/designs/fleet-delivery-pipeline.md", Host: "github.com", Repository: "taskqorg/fleet", Revision: "main", Linked: true},
		{Path: "docs/contracts/task-lifecycle.md"},
		{Path: "docs/contracts/task-lifecycle.md", Host: "github.com", Repository: "other/spec", Revision: "revised", Linked: true},
	}
	got := replanDesignPaths(text)
	if !slices.Equal(got, want) {
		t.Fatalf("design inputs = %+v want %+v", got, want)
	}
	binding := reviewConvergenceRefusal{PRHost: "github.com", PRRepo: "taskqorg/fleet"}
	primary := contract.RepoRef{Provider: binding.PRProvider, Host: binding.PRHost, Slug: binding.PRRepo}
	for i, design := range got {
		if _, found := replanDesignRepo(design, primary, nil); found != (i != 2) {
			t.Fatalf("unexpected project repository binding for %+v", design)
		}
	}
	const old = "Expected outcome:\nKeep the receipt.\n\nAcceptance checks:\nCheck the route."
	const dropped = "Expected outcome:\n\nOut list:\nKeep the receipt."
	const bold = "Expected outcome:\n\n**Out list:**\nKeep the receipt."
	const nested = "Expected outcome:\n\n# Out list\nDeferred paths\n--------------\nKeep the receipt."
	if !droppedReviewOutcome(old, dropped) || !droppedReviewOutcome(old, bold) || !droppedReviewOutcome(old, nested) || droppedReviewOutcome(old, strings.ReplaceAll(old, "Check the route.", "Check the receipt.")) {
		t.Fatal("replan must preserve outcome lines in the outcome scope and allow changing acceptance checks")
	}
	for _, original := range []string{"Checklist:\n- Design first: agree on the slice.", "## Checklist\n\n1. **Design-first** before work.", "Checklist:\n- **Design** first: agree on the slice."} {
		if got := designFirstReplanText(original); got != original {
			t.Fatalf("checklist already starts with design-first: %q became %q", original, got)
		}
	}
}

func TestReviewReplanOwnerQuestionStatesTheDecision(t *testing.T) {
	const decision = "Defer the indirect links that the answered scope included?"
	if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{OwnerDecision: ptr("answered-decision"), Decision: ptr(decision)}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "  ", "two\nlines", strings.Repeat("x", 501)} {
		if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{OwnerDecision: ptr("false-premise"), Decision: &bad}); err == nil {
			t.Fatalf("decision %q was accepted", bad)
		}
	}
	if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{Decision: ptr("")}); err == nil {
		t.Fatal("an empty decision without ownerDecision was accepted")
	}
	if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{OwnerDecision: ptr("other"), Decision: ptr(decision)}); err == nil {
		t.Fatal("an unknown ownerDecision kind was accepted")
	}
	prompt := reviewReplanPrompt("invented")
	for _, want := range []string{"reviewReplan.decision", "already made", "sets no ownerDecision", "adopts an existing pull request"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("replan prompt lacks %q", want)
		}
	}
}

// droppedReviewOutcomeLine: the first owner-written expected-outcome line a narrowing drops, or "" when it keeps every
// one. A narrowing that keeps every line names none (applied without a question); one that drops a line names exactly
// that line for the single owner question. Headings in any style carry no requirement; a statement turned into a
// heading is dropped; requirements that resemble section labels stay owner lines; an amendable section's items are not.
func TestReplanDroppedOutcomeLine(t *testing.T) {
	const keep, receipt = "Keep it.", "Keep the receipt."
	for _, c := range []struct{ old, next, want string }{
		{"Expected outcome:\nCheck the route.\nKeep the receipt.\n\nAcceptance:\n- Extra test\n", "Expected outcome:\nCheck the route.\nKeep the receipt.\n", ""},
		{"Expected outcome:\nCheck the route.\nKeep the receipt.\n\nAcceptance:\n- Extra test\n", "Expected outcome:\nCheck the route.\n", receipt},
		{"Expected outcome:\nKeep the receipt.\n\nAcceptance:\nCheck both routes.\n", "## Expected outcome\nKeep the receipt.", ""},
		{"- Keep the exact receipt prefix RECEIVED:\nKeep two.", "Keep two.", "- Keep the exact receipt prefix RECEIVED:"},
		{"#123 must stay linked.\nKeep two.", "Keep two.", "#123 must stay linked."},
		{"**Expected outcome**\nKeep it.", "## Expected outcome\nKeep it.", ""},
		{"Expected outcome\n================\nKeep it.", "## Expected outcome\nKeep it.", ""},
		{"## Receipt handling\nKeep the receipt.", "**Receipt handling**\nKeep the receipt.", ""},
		{receipt, "Keep the receipt.\n==============", receipt},
		{receipt, "# Keep the receipt.", receipt},
		{"##\tReceipt handling\nKeep the receipt.", receipt, ""},
		{"#Tests\nKeep it.", keep, "#Tests"},
		{"**Keep** the **receipt.**\nKeep it.", keep, "**Keep** the **receipt.**"},
		{"#Scope\nKeep it.", keep, "#Scope"},
		{"#Keep\nKeep it.", keep, "#Keep"},
		{"Tests: retain these receipts:\nKeep it.", keep, "Tests: retain these receipts:"},
		{"Keep it.\n## Acceptance\n- extra", "Keep it.\n__Acceptance__\n", ""},
		{"## Acceptance\n- extra\n**Expected outcome**\nKeep the receipt.", "## Acceptance\n", receipt},
		{"#Scope:\nKeep it.", keep, "#Scope:"},
		{"#Tests:\nKeep it.", keep, "#Tests:"},
		{"## Acceptance\n- Extra test\n## Receipt handling\nKeep the receipt.", "## Acceptance\n- Extra test", receipt},
		{"Tests:\n- Extra test\n## Receipt handling\nKeep the receipt.", "Tests:\n- Extra test", receipt},
		{"Tests:\n- Extra test\nReceipt handling\n---\nKeep the receipt.", "Tests:\n- Extra test", receipt},
		{"#Tests:\nKeep it.\nKeep the receipt.", "#Tests:\nKeep it.", receipt},
	} {
		if got := droppedReviewOutcomeLine(c.old, c.next); got != c.want {
			t.Errorf("%q -> %q: dropped line = %q, want %q", c.old, c.next, got, c.want)
		}
	}
}

func TestLiveCheckWriteChanges(t *testing.T) {
	for _, c := range []struct {
		stored, written string
		want            bool
	}{{`{"liveCheck":true}`, "", true}, {`{}`, "", false}, {`{"liveCheck":"a"}`, "a", false}, {`{"liveCheck":true}`, "a", true}, {`{}`, "a", true}} {
		if got := liveCheckWriteChanges(db.Task{CompletionRequirements: []byte(c.stored)}, c.written); got != c.want {
			t.Fatalf("%s write %q = %v, want %v", c.stored, c.written, got, c.want)
		}
	}
}

func TestReviewReplanOwnerLineNumbersAndPreservation(t *testing.T) {
	long := strings.Repeat("Привет, мир ✓ ", 40)
	old := "# Brief\n\nKeep the receipt.\n" + long + "\nKeep the receipt.\n\nAcceptance checks:\nCheck the route.\nKeep the receipt."
	var numbers []int
	for _, l := range reviewOutcomeLines(old) {
		if !l.heading {
			numbers = append(numbers, l.number)
		}
	}
	// Repeated text keeps its own 1-based line; the heading and the amendable section are excluded.
	if want := []int{3, 4, 5}; !slices.Equal(numbers, want) {
		t.Fatalf("owner lines = %v want %v", numbers, want)
	}
	if !strings.Contains(reviewReplanPrompt("T-1"), "Preserve every owner line") {
		t.Fatal("prompt must require exact owner lines")
	}
	if droppedReviewOutcome(old, strings.ReplaceAll(old, "Check the route.", "Check it.")) {
		t.Fatal("changing acceptance checks keeps owner lines")
	}
	if !droppedReviewOutcome(old, strings.ReplaceAll(old, "Keep the receipt.", "Retain the receipt.")) {
		t.Fatal("a paraphrase of an owner line must still go to the owner")
	}
	if !droppedReviewOutcome(old, strings.ReplaceAll(old, long, "")) {
		t.Fatal("actual removal of an owner line must still go to the owner")
	}
}

// Which proposals ask the owner (replanDroppedReason, review_replan.go): only a proposal that drops an owner-written
// expected-outcome line asks, naming that line; an ownerDecision label alone (answered-decision, false-premise) on a
// live-check-only proposal applies, and a text the owner edited during the replan drops nothing.
func TestReplanDroppedReason(t *testing.T) {
	const decision = "Owner decision 2026-01-02: details are read only by the owner."
	const old = "Adopt, review and land PR #7 (branch outside/invented): the list shows details only to the owner.\n\n" +
		decision + "\n\nExpected outcome:\nPR landed and installed.\n\n" +
		"Rules: this PR was written outside Fleet. Do not rewrite it from scratch."
	narrowed := strings.Replace(old, decision+"\n\n", "", 1)
	label := func(s string) *string { return &s }
	for _, c := range []struct {
		name          string
		stored        string
		proposed      *string
		liveCheck     *string
		ownerDecision *string
		want          string
	}{
		{name: "drops the owner decision line", stored: old, proposed: &narrowed,
			want: droppedLineReason + " " + decision},
		{name: "labelled drop names the label", stored: old, proposed: &narrowed, ownerDecision: label("expected-outcome"),
			want: "The proposal identifies an owner decision: expected-outcome. " + droppedLineReason + " " + decision},
		{name: "answered-decision on a dropped line asks", stored: old, proposed: &narrowed, ownerDecision: label("answered-decision"),
			want: "The proposal identifies an owner decision: answered-decision. " + droppedLineReason + " " + decision},
		{name: "answered-decision on a live check applies", stored: old, liveCheck: label("Verify public access"),
			ownerDecision: label("answered-decision")},
		{name: "false-premise on a live check applies", stored: old, liveCheck: label("Verify public access"),
			ownerDecision: label("false-premise")},
		{name: "keeps every line", stored: old, proposed: label(old + "\n\nAcceptance:\n- extra")},
		{name: "owner edited during the replan", stored: old + "\nOwner edit.", proposed: &narrowed},
	} {
		t.Run(c.name, func(t *testing.T) {
			task := db.Task{ID: "invented-task", ExpectedOutcome: &c.stored}
			plan := &reviewReplan{OldText: old, ProposedText: c.proposed, ProposedLiveCheck: c.liveCheck,
				Proposal: &contract.TaskReviewReplanProposal{Summary: "Narrow the task", OwnerDecision: c.ownerDecision}}
			if got := replanDroppedReason(task, plan); got != c.want {
				t.Fatalf("reason = %q, want %q", got, c.want)
			}
		})
	}
}
