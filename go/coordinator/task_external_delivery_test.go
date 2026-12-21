package main

import (
	"context"
	"encoding/json"
	"fmt"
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

// Operator-supplied facts never count: only the exact name fields are decoded, so a claimed `verified` block, in
// any spelling or shape, neither counts nor empties an otherwise valid confirmation (review F3).
func TestExternalDeliveryOfDropsClaimedFacts(t *testing.T) {
	names := `"repo":"taskqorg/fleet","number":1,"receiptHead":"r","deliveredHead":"d","mergeSha":"m","release":"v1"`
	for name, extra := range map[string]string{
		"claimed facts":          `,"verified":{"receiptPatch":"p","deliveredPatch":"p","ciDone":"t","queueRun":9},"reviewedPatchId":"p"`,
		"malformed facts":        `,"verified":{"queueRun":"9"}`,
		"case-folded facts":      `,"Verified":{"queueRun":"9"}`,
		"upper-case facts":       `,"VERIFIED":{"queueRun":9}`,
		"case-folded name field": `,"RECEIPTHEAD":"x","Number":"7"`,
	} {
		c := externalDeliveryOf(map[string]json.RawMessage{"externalDelivery": json.RawMessage(`{` + names + extra + `}`)})
		want := externalDeliveryConfirmation{Repo: "taskqorg/fleet", Number: 1, ReceiptHead: "r", DeliveredHead: "d", MergeSHA: "m", Release: "v1"}
		if c == nil || c.Verified != nil || *c != want {
			t.Errorf("%s: confirmation = %+v, want %+v", name, c, want)
		}
	}
}

// ghFile is one file of a GitHub three-dot range, rendered both as the JSON compare entry and as its raw diff section.
type ghFile struct {
	from, to string
	header   []string // git extended header lines after "diff --git"
	hunks    string   // hunk text, "" for none
}

func ghRange(files ...ghFile) (cmpJSON, diffReply []byte) {
	type entry struct {
		Filename         string `json:"filename"`
		PreviousFilename string `json:"previous_filename,omitempty"`
		Additions        int    `json:"additions"`
		Deletions        int    `json:"deletions"`
	}
	var entries []entry
	var diff strings.Builder
	for _, f := range files {
		e := entry{Filename: f.to}
		if f.from != f.to {
			e.PreviousFilename = f.from
		}
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n", f.from, f.to)
		for _, h := range f.header {
			diff.WriteString(h + "\n")
		}
		if f.hunks != "" {
			for _, line := range strings.Split(f.hunks, "\n") {
				switch {
				case strings.HasPrefix(line, "+"):
					e.Additions++
				case strings.HasPrefix(line, "-"):
					e.Deletions++
				}
			}
			fmt.Fprintf(&diff, "--- a/%s\n+++ b/%s\n%s\n", f.from, f.to, f.hunks)
		}
		entries = append(entries, e)
	}
	return jsonBytes(map[string]any{"files": entries}), jsonBytes(map[string]string{"text": diff.String()})
}

func TestGitHubPatchID(t *testing.T) {
	edit := func(hunks string) ghFile {
		return ghFile{from: "a.go", to: "a.go", header: []string{"index 1111111..2222222 100644"}, hunks: hunks}
	}
	id := func(files ...ghFile) (string, bool) { return githubPatchID(ghRange(files...)) }
	pureRename := ghFile{from: "b.go", to: "c.go", header: []string{"similarity index 100%", "rename from b.go", "rename to c.go"}}
	// A headers-only section changes no content: a pure rename is a whole diff (review F6).
	if _, ok := id(edit("@@ -1 +1 @@\n-a\n+b"), pureRename); !ok {
		t.Error("pure rename refused")
	}
	// The same edit under another file mode is another change (review F2).
	exec := edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+new")
	exec.header = []string{"index 1111111..2222222 100755"}
	plain, _ := id(edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+new"))
	if got, ok := id(exec); !ok || got == plain {
		t.Error("file mode ignored")
	}
	// A path git quotes, and a literal U+FFFD, are whole diffs (review F4).
	for _, name := range []string{"\u00e9.go", "a\"b.go"} {
		cmp, diff := ghRange(ghFile{from: name, to: name, header: []string{"index 1111111..2222222 100644"}, hunks: "@@ -1 +1 @@\n-a\n+\ufffd"})
		text := strings.Replace(replanDocumentText(diff), "a/"+name+" b/"+name, gitQuotePath("a/"+name)+" "+gitQuotePath("b/"+name), 1)
		if _, ok := githubPatchID(cmp, jsonBytes(map[string]string{"text": text})); !ok {
			t.Errorf("%q: quoted path or literal U+FFFD refused", name)
		}
	}
	base, ok := id(edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+new"))
	if !ok {
		t.Fatal("complete diff unread")
	}
	// A rebase moves hunks and changes blob ids: the same change on another base is the same patch (review F7).
	moved := edit("@@ -40,2 +40,2 @@ func f() {\n ctx\n-old\n+new")
	moved.header = []string{"index 3333333..4444444 100644"}
	if got, ok := id(moved); !ok || got != base {
		t.Fatalf("moved hunk changed the patch: %s %s", got, base)
	}
	// A mode change next to the same text edit is a different change (review F2).
	modeChanged := edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+new")
	modeChanged.header = []string{"old mode 100644", "new mode 100755", "index 1111111..2222222"}
	for name, files := range map[string][]ghFile{
		"changed line": {edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+newer")},
		"added file":   {edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+new"), {from: "b.go", to: "b.go", header: []string{"new file mode 100644", "index 0000000..5555555"}, hunks: "@@ -0,0 +1 @@\n+x"}},
		"mode change":  {modeChanged},
	} {
		if got, ok := id(files...); !ok || got == base {
			t.Errorf("%s: same patch id or unread (%t)", name, ok)
		}
	}
	for name, files := range map[string][]ghFile{
		"binary":        {edit("@@ -1 +1 @@\n-a\n+b"), {from: "img.png", to: "img.png", header: []string{"index 1111111..2222222 100644", "Binary files a/img.png and b/img.png differ"}}},
		"binary patch":  {{from: "img.png", to: "img.png", header: []string{"index 1111111..2222222 100644", "GIT binary patch", "literal 4"}}},
		"edited rename": {{from: "b.go", to: "c.go", header: []string{"similarity index 90%", "rename from b.go", "rename to c.go", "index 1111111..2222222 100644"}, hunks: "@@ -1 +1 @@\n-x\n+y"}},
		"binary rename": {{from: "b.bin", to: "c.bin", header: []string{"similarity index 70%", "rename from b.bin", "rename to c.bin", "index 1111111..2222222 100644", "Binary files a/b.bin and b/c.bin differ"}}},
		"changed copy":  {{from: "b.go", to: "c.go", header: []string{"similarity index 80%", "copy from b.go", "copy to c.go"}}},
		"no files":      nil,
		"cut mode pair": {{from: "a.go", to: "a.go", header: []string{"old mode 100644"}}},
		"cut hunk":      {edit("@@ -1,3 +1,3 @@\n ctx\n-old\n+new")},
	} {
		if _, ok := id(files...); ok {
			t.Errorf("%s: incomplete diff counted", name)
		}
	}
	// The diff must agree with the compare of the same range, which proves it whole.
	cmp, diff := ghRange(edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+new"), pureRename)
	_, oneFile := ghRange(edit("@@ -1,2 +1,2 @@\n ctx\n-old\n+new"))
	_, cutHunk := ghRange(edit("@@ -1,2 +1,2 @@\n ctx\n-old"), pureRename)
	_, renamed := ghRange(ghFile{from: "a.go", to: "z.go", header: []string{"index 1111111..2222222 100644"}, hunks: "@@ -1,2 +1,2 @@\n ctx\n-old\n+new"}, pureRename)
	for name, raw := range map[string][2][]byte{
		"file missing from diff": {cmp, oneFile},
		"line counts differ":     {cmp, cutHunk},
		"paths differ":           {cmp, renamed},
		"text before the diff":   {cmp, jsonBytes(map[string]string{"text": "warning\n" + replanDocumentText(diff)})},
		"unexpected hunk line":   {cmp, jsonBytes(map[string]string{"text": strings.Replace(replanDocumentText(diff), "+new", "?new", 1)})},
		"compare unreadable":     {[]byte(`not json`), diff},
		"bytes not UTF-8":        {cmp, jsonBytes(map[string]any{"text": strings.Replace(replanDocumentText(diff), "+new", "+n\ufffdw", 1), "nonUtf8": true})},
		"300 files":              {jsonBytes(map[string]any{"files": make([]githubCompareFile, 300)}), diff},
	} {
		if _, ok := githubPatchID(raw[0], raw[1]); ok {
			t.Errorf("%s: counted", name)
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
