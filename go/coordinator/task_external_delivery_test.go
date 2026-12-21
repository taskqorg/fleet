package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestExternalDeliveryGaps(t *testing.T) {
	sha := func(c string) string { return strings.Repeat(c, 40) }
	pr := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 2328, Branch: "b", HeadSHA: sha("2"), MergeSHA: sha("3"), MergedAt: "x",
		Release: "v1", ReleaseTarget: sha("3"), Delivered: true}
	pub := db.TaskLatestPublishedPRRow{Repo: "taskqorg/fleet", Number: 2328, Branch: "b", HeadSha: sha("1"), SourceExecutionID: "e"}
	settled := []contract.TaskRequirementEvidence{{Ref: "live check attestation a1", CheckedAt: "t"}}
	goodRows := func() []contract.TaskRequirement {
		return []contract.TaskRequirement{{Id: "R1", Disposition: reqSatisfied, Evidence: settled}, {Id: "R2", Disposition: reqWaived}}
	}
	good := func() externalDeliveryConfirmation {
		return externalDeliveryConfirmation{Repo: "taskqorg/fleet", Number: 2328, ReceiptHead: sha("1"), DeliveredHead: sha("2"),
			MergeSHA: sha("3"), Release: "v1"}
	}
	goodFacts := func() externalDeliveryFacts {
		return externalDeliveryFacts{PatchBase: sha("4"), ReceiptPatch: "p", DeliveredPatch: "p",
			CIHead: sha("2"), CIDone: "t", CIMerge: sha("3"), CIRelease: "v1", QueueRun: 7}
	}
	if g := externalDeliveryGaps(pr, pub, true, goodRows(), good(), goodFacts()); len(g) != 0 {
		t.Fatalf("complete chain refused: %v", g)
	}
	type input struct {
		c      *externalDeliveryConfirmation
		f      *externalDeliveryFacts
		rows   *[]contract.TaskRequirement
		review *bool
	}
	cases := map[string]func(in input){
		"task link":       func(in input) { in.c.Number = 1 },
		"receipt":         func(in input) { in.c.ReceiptHead = sha("9") },
		"delivered":       func(in input) { in.c.DeliveredHead = sha("9") },
		"short sha":       func(in input) { in.c.MergeSHA = "abc" },
		"merge":           func(in input) { in.c.MergeSHA = sha("9") },
		"same heads":      func(in input) { in.c.ReceiptHead, in.c.DeliveredHead = sha("2"), sha("2") },
		"no review":       func(in input) { *in.review = false },
		"release":         func(in input) { in.c.Release = "v2" },
		"history release": func(in input) { in.f.CIRelease = "v0" },
		// F1: patch equivalence is Fleet's own reading of both heads, never equal operator strings.
		"patch differs":    func(in input) { in.f.DeliveredPatch = "other" },
		"patch unread":     func(in input) { in.f.ReceiptPatch, in.f.PatchError = "", "compare unreadable" },
		"patch incomplete": func(in input) { in.f.PatchError = "patch of x is incomplete" },
		// F2: CI and merge queue are retained delivery records of this pull request.
		"no CI record":   func(in input) { in.f.CIDone = "" },
		"CI other head":  func(in input) { in.f.CIHead = sha("1") },
		"CI other merge": func(in input) { in.f.CIMerge = sha("8") },
		"no queue run":   func(in input) { in.f.QueueRun = 0 },
		// F3: a requirement is proven only by a settled Fleet row with recorded evidence.
		"open requirement":   func(in input) { (*in.rows)[0].Disposition = reqOpen },
		"no evidence":        func(in input) { (*in.rows)[0].Evidence = nil },
		"no requirement row": func(in input) { *in.rows = nil },
	}
	for name, mutate := range cases {
		c, f, rows, review := good(), goodFacts(), goodRows(), true
		mutate(input{&c, &f, &rows, &review})
		if len(externalDeliveryGaps(pr, pub, review, rows, c, f)) == 0 {
			t.Errorf("%s: gap accepted", name)
		}
	}
	notInstalled := pr
	notInstalled.Delivered = false
	if len(externalDeliveryGaps(notInstalled, pub, true, goodRows(), good(), goodFacts())) == 0 {
		t.Error("uninstalled delivery accepted")
	}
}

// Operator-supplied facts never count: the request's verified block is dropped and unknown keys are ignored.
func TestExternalDeliveryOfDropsClaimedFacts(t *testing.T) {
	c := externalDeliveryOf(map[string]json.RawMessage{"externalDelivery": json.RawMessage(`{"repo":"taskqorg/fleet","number":1,
		"verified":{"receiptPatch":"p","deliveredPatch":"p","ciDone":"t","queueRun":9},"reviewedPatchId":"p","deliveredPatchId":"p"}`)})
	if c == nil || c.Verified != nil || c.Repo != "taskqorg/fleet" {
		t.Fatalf("claimed facts kept: %+v", c)
	}
}

func TestGitHubPatchID(t *testing.T) {
	cmp := func(patch string, extra string) []byte {
		return []byte(`{"files":[{"filename":"a.go","status":"modified","patch":` + patch + `}` + extra + `]}`)
	}
	if _, ok := githubPatchID(cmp(`"@@ -1 +1 @@\n-a\n+b"`, `,{"filename":"c.go","previous_filename":"b.go","status":"renamed","changes":0}`)); !ok {
		t.Error("pure rename refused")
	}
	base, ok := githubPatchID(cmp(`"@@ -1,3 +1,3 @@\n ctx\n-old\n+new"`, ""))
	if !ok {
		t.Fatal("complete compare unread")
	}
	// A rebase moves hunks: the same change on another base is the same patch.
	if moved, ok := githubPatchID(cmp(`"@@ -40,3 +40,3 @@\n ctx\n-old\n+new"`, "")); !ok || moved != base {
		t.Fatalf("moved hunk changed the patch: %s %s", moved, base)
	}
	for name, raw := range map[string][]byte{
		"changed line": cmp(`"@@ -1,3 +1,3 @@\n ctx\n-old\n+newer"`, ""),
		"added file":   cmp(`"@@ -1,3 +1,3 @@\n ctx\n-old\n+new"`, `,{"filename":"b.go","status":"added","patch":"@@ -0,0 +1 @@\n+x"}`),
	} {
		if id, ok := githubPatchID(raw); !ok || id == base {
			t.Errorf("%s: same patch id", name)
		}
	}
	for name, raw := range map[string][]byte{
		"binary":                   cmp(`"@@ -1 +1 @@\n-a\n+b"`, `,{"filename":"img.png","status":"modified"}`),
		"no files":                 []byte(`{"files":[]}`),
		"changed rename":           cmp(`"@@ -1 +1 @@\n-a\n+b"`, `,{"filename":"c.bin","previous_filename":"b.bin","status":"renamed","changes":4}`),
		"edited rename with patch": cmp(`"@@ -1 +1 @@\n-a\n+b"`, `,{"filename":"c.go","previous_filename":"b.go","status":"renamed","changes":2,"patch":"@@ -1 +1 @@\n-x\n+y"}`),
		"unsized rename":           cmp(`"@@ -1 +1 @@\n-a\n+b"`, `,{"filename":"c.bin","previous_filename":"b.bin","status":"renamed"}`),
		"garbage":                  []byte(`not json`),
	} {
		if _, ok := githubPatchID(raw); ok {
			t.Errorf("%s: incomplete compare counted", name)
		}
	}
}

// A keyed-lock waiter gives up with its context while the key is held.
func TestKeyedLockCtxGivesUp(t *testing.T) {
	var kl keyedLock
	unlock := kl.lock("k")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := kl.lockCtx(ctx, "k"); err == nil {
		t.Fatal("waiter was not released by its context")
	}
	unlock()
	u, err := kl.lockCtx(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	u()
	if len(kl.entries) != 0 {
		t.Fatalf("entries leaked: %d", len(kl.entries))
	}
}
