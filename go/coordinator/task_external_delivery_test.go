package main

import (
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

func TestExternalDeliveryGaps(t *testing.T) {
	sha := func(c string) string { return strings.Repeat(c, 40) }
	pr := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 2328, Branch: "b", HeadSHA: sha("2"), MergeSHA: sha("3"), MergedAt: "x",
		Release: "v1", ReleaseTarget: sha("3"), Delivered: true}
	pub := db.TaskLatestPublishedPRRow{Repo: "taskqorg/fleet", Number: 2328, Branch: "b", HeadSha: sha("1"), SourceExecutionID: "e"}
	rows := []contract.TaskRequirement{{Id: "R1"}, {Id: "R2"}}
	good := func() externalDeliveryConfirmation {
		return externalDeliveryConfirmation{Repo: "taskqorg/fleet", Number: 2328, ReceiptHead: sha("1"), DeliveredHead: sha("2"), MergeSHA: sha("3"),
			Release: "v1", ReviewedPatchID: "p", DeliveredPatch: "p", CIRun: "c", CIHead: sha("2"), QueueRun: "q", QueueHead: sha("3"),
			Requirements: map[string]string{"R1": "a", "R2": "b"}}
	}
	if g := externalDeliveryGaps(pr, pub, true, rows, good()); len(g) != 0 {
		t.Fatalf("complete chain refused: %v", g)
	}
	cases := map[string]func(*externalDeliveryConfirmation, *bool){
		"task link":    func(c *externalDeliveryConfirmation, _ *bool) { c.Number = 1 },
		"receipt":      func(c *externalDeliveryConfirmation, _ *bool) { c.ReceiptHead = sha("9") },
		"delivered":    func(c *externalDeliveryConfirmation, _ *bool) { c.DeliveredHead = sha("9") },
		"short sha":    func(c *externalDeliveryConfirmation, _ *bool) { c.CIHead = "abc" },
		"merge":        func(c *externalDeliveryConfirmation, _ *bool) { c.MergeSHA = sha("9") },
		"no review":    func(_ *externalDeliveryConfirmation, r *bool) { *r = false },
		"patch":        func(c *externalDeliveryConfirmation, _ *bool) { c.DeliveredPatch = "other" },
		"no CI":        func(c *externalDeliveryConfirmation, _ *bool) { c.CIRun = "" },
		"CI other sha": func(c *externalDeliveryConfirmation, _ *bool) { c.CIHead = sha("1") },
		"no queue":     func(c *externalDeliveryConfirmation, _ *bool) { c.QueueRun = "" },
		"release":      func(c *externalDeliveryConfirmation, _ *bool) { c.Release = "v2" },
		"requirement":  func(c *externalDeliveryConfirmation, _ *bool) { delete(c.Requirements, "R2") },
		"unknown row":  func(c *externalDeliveryConfirmation, _ *bool) { c.Requirements["R9"] = "x" },
		"same heads":   func(c *externalDeliveryConfirmation, _ *bool) { c.ReceiptHead, c.DeliveredHead = sha("2"), sha("2") },
	}
	for name, mutate := range cases {
		c, review := good(), true
		mutate(&c, &review)
		if len(externalDeliveryGaps(pr, pub, review, rows, c)) == 0 {
			t.Errorf("%s: gap accepted", name)
		}
	}
	notInstalled := pr
	notInstalled.Delivered = false
	if len(externalDeliveryGaps(notInstalled, pub, true, rows, good())) == 0 {
		t.Error("uninstalled delivery accepted")
	}
}
