package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

// externalDeliveryConfirmation is the separate confirmation of a delivery whose installed head differs
// from the head of Fleet's managed publication receipt. It is submitted as the `externalDelivery` key
// of task_request_acceptance, re-verified at every offer and settle, and audited together with a copy
// of the untouched receipt. The receipt itself is never rewritten.
type externalDeliveryConfirmation struct {
	Repo            string            `json:"repo"`
	Number          int64             `json:"number"`
	ReceiptHead     string            `json:"receiptHead"`     // Fleet's managed publication head, as stored
	DeliveredHead   string            `json:"deliveredHead"`   // the head that was merged and released
	MergeSHA        string            `json:"mergeSha"`        // merge commit
	Release         string            `json:"release"`         // release tag that carries the merge
	ReviewedPatchID string            `json:"reviewedPatchId"` // git patch-id of the independently reviewed head
	DeliveredPatch  string            `json:"deliveredPatchId"`
	CIRun           string            `json:"ciRun"`
	CIHead          string            `json:"ciHead"` // commit the CI run tested
	QueueRun        string            `json:"queueRun"`
	QueueHead       string            `json:"queueHead"`
	Requirements    map[string]string `json:"requirements"` // requirement row ID -> evidence reference
}

// fleetReceiptCopy is the immutable original: what Fleet's own records said when the confirmation was taken.
type fleetReceiptCopy struct {
	Repo        string `json:"repo"`
	Number      int64  `json:"number"`
	Branch      string `json:"branch"`
	HeadSHA     string `json:"headSha"`
	ExecutionID string `json:"sourceExecutionId"`
	ReviewSeq   int64  `json:"reviewAuditSequence"`
	ReviewSHA   string `json:"reviewArtifactSha256"`
}

func receiptCopyOf(pub db.TaskLatestPublishedPRRow, review db.TaskPausedIndependentReviewRow) fleetReceiptCopy {
	return fleetReceiptCopy{pub.Repo, pub.Number, pub.Branch, pub.HeadSha, pub.SourceExecutionID, review.Seq, review.ContentHash}
}

// externalDeliveryGaps lists every link of the chain the confirmation does not prove. Empty means
// proven. Any gap refuses: the caller never accepts on a partial chain.
// reviewFound says the independent managed review of the receipt head was found and verified by the caller.
func externalDeliveryGaps(pr deliveryMergedPR, pub db.TaskLatestPublishedPRRow, reviewFound bool, rows []contract.TaskRequirement, c externalDeliveryConfirmation) []string {
	var gaps []string
	gap := func(ok bool, format string, args ...any) {
		if !ok {
			gaps = append(gaps, fmt.Sprintf(format, args...))
		}
	}
	// Task link: the receipt is the task's own latest publication, and it names the delivered change.
	gap(strings.EqualFold(c.Repo, pr.Repo) && c.Number == pr.Number && strings.EqualFold(pub.Repo, pr.Repo) && pub.Number == pr.Number &&
		pub.Branch == pr.Branch && pub.SourceExecutionID != "", "task link: receipt and confirmation must name the delivered change %s #%d", pr.Repo, pr.Number)
	// Exact SHA.
	for name, sha := range map[string]string{"receiptHead": c.ReceiptHead, "deliveredHead": c.DeliveredHead, "mergeSha": c.MergeSHA,
		"ciHead": c.CIHead, "queueHead": c.QueueHead} {
		gap(validCommitSHA(sha), "exact SHA: %s is not a full commit SHA", name)
	}
	gap(c.ReceiptHead == pub.HeadSha, "exact SHA: receiptHead differs from the stored Fleet receipt")
	gap(c.DeliveredHead == pr.HeadSHA, "exact SHA: deliveredHead differs from the installed delivery head")
	gap(c.DeliveredHead != c.ReceiptHead, "exact SHA: heads are equal, use the native path")
	gap(c.MergeSHA == pr.MergeSHA, "merge: mergeSha differs from the retained merge commit")
	gap(pr.MergedAt != "", "merge: the change is not merged")
	// Review: the receipt head has an independent managed review, and the delivered head carries the same patch.
	gap(reviewFound, "review: no independent managed review of the receipt head")
	gap(c.ReviewedPatchID != "" && c.ReviewedPatchID == c.DeliveredPatch, "review: reviewed and delivered patch IDs are missing or differ")
	// CI and merge queue ran on the delivered change.
	gap(c.CIRun != "" && (c.CIHead == c.DeliveredHead || c.CIHead == c.MergeSHA), "CI: no run on the delivered head or merge commit")
	gap(c.QueueRun != "" && (c.QueueHead == c.DeliveredHead || c.QueueHead == c.MergeSHA), "merge queue: no run on the delivered change")
	// Release and installation.
	gap(pr.Release != "" && c.Release == pr.Release, "release: confirmation differs from the retained release")
	gap(pr.Delivered && pr.ReleaseTarget != "", "install: the retained delivery has no installation proof")
	// Every requirement row has evidence; no evidence for an unknown row.
	for _, row := range rows {
		gap(strings.TrimSpace(c.Requirements[row.Id]) != "", "requirement %s has no evidence", row.Id)
	}
	for id := range c.Requirements {
		gap(slices.ContainsFunc(rows, func(r contract.TaskRequirement) bool { return r.Id == id }), "requirement %s is unknown", id)
	}
	slices.Sort(gaps)
	return gaps
}

// externalDeliveryOf reads the optional `externalDelivery` key of a task_request_acceptance request.
func externalDeliveryOf(rest map[string]json.RawMessage) *externalDeliveryConfirmation {
	raw, ok := rest["externalDelivery"]
	if !ok {
		return nil
	}
	var c externalDeliveryConfirmation
	if json.Unmarshal(raw, &c) != nil {
		return &externalDeliveryConfirmation{} // present but unreadable: every link then reports a gap
	}
	return &c
}
