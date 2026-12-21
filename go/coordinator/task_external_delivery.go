package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// externalDeliveryConfirmation is the separate confirmation of a delivery whose installed head differs
// from the head of Fleet's managed publication receipt. It is submitted as the `externalDelivery` key
// of task_request_acceptance, re-verified at every offer and settle, and audited together with a copy
// of the untouched receipt. The receipt itself is never rewritten.
//
// The operator names only the change. Every proof is read by Fleet itself (externalDeliveryFacts): both
// patches from the forge, the PR CI and merge-queue runs from the retained delivery history, and the
// requirement rows from the task. Nothing the operator asserts counts as evidence.
type externalDeliveryConfirmation struct {
	Repo          string `json:"repo"`
	Number        int64  `json:"number"`
	ReceiptHead   string `json:"receiptHead"`   // Fleet's managed publication head, as stored
	DeliveredHead string `json:"deliveredHead"` // the head that was merged and released
	MergeSHA      string `json:"mergeSha"`      // merge commit
	Release       string `json:"release"`       // release tag that carries the merge
	// Verified is what Fleet read at the check; it is never taken from the request.
	Verified *externalDeliveryFacts `json:"verified,omitempty"`
}

// externalDeliveryFacts are the delivery facts Fleet read itself for one confirmation.
type externalDeliveryFacts struct {
	PatchBase      string `json:"patchBase,omitempty"`      // pull request base both patches are read against
	ReceiptPatch   string `json:"receiptPatch,omitempty"`   // sha256 of the normalized receipt-head patch
	DeliveredPatch string `json:"deliveredPatch,omitempty"` // sha256 of the normalized delivered-head patch
	PatchError     string `json:"patchError,omitempty"`
	CIHead         string `json:"ciHead,omitempty"`    // head of the retained PR record with a green pull_request ci run
	CIDone         string `json:"ciDone,omitempty"`    // when that run finished
	CIMerge        string `json:"ciMerge,omitempty"`   // merge commit of the retained PR record
	CIRelease      string `json:"ciRelease,omitempty"` // release of the retained PR record
	QueueRun       int64  `json:"queueRun,omitempty"`  // retained successful merge_group run of this pull request on the merge commit
	QueueURL       string `json:"queueUrl,omitempty"`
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
func externalDeliveryGaps(pr deliveryMergedPR, pub db.TaskLatestPublishedPRRow, reviewFound bool, rows []contract.TaskRequirement,
	c externalDeliveryConfirmation, f externalDeliveryFacts) []string {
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
	for _, field := range []struct{ name, sha string }{{"receiptHead", c.ReceiptHead}, {"deliveredHead", c.DeliveredHead}, {"mergeSha", c.MergeSHA}} {
		gap(validCommitSHA(field.sha), "exact SHA: %s is not a full commit SHA", field.name)
	}
	gap(c.ReceiptHead == pub.HeadSha, "exact SHA: receiptHead differs from the stored Fleet receipt")
	gap(c.DeliveredHead == pr.HeadSHA, "exact SHA: deliveredHead differs from the installed delivery head")
	gap(c.DeliveredHead != c.ReceiptHead, "exact SHA: heads are equal, use the native path")
	gap(c.MergeSHA == pr.MergeSHA, "merge: mergeSha differs from the retained merge commit")
	gap(pr.MergedAt != "", "merge: the change is not merged")
	// Review: the receipt head has an independent managed review, and Fleet read the same patch on both heads.
	gap(reviewFound, "review: no independent managed review of the receipt head")
	gap(f.PatchError == "" && f.ReceiptPatch != "" && f.DeliveredPatch != "",
		"review: Fleet could not read both patches (%s)", firstString(f.PatchError, "missing"))
	gap(f.ReceiptPatch == "" || f.DeliveredPatch == "" || f.ReceiptPatch == f.DeliveredPatch,
		"review: the delivered patch differs from the independently reviewed patch")
	// CI and merge queue: retained delivery history, never the request.
	gap(f.CIDone != "" && f.CIHead == c.DeliveredHead && f.CIHead == pr.HeadSHA && f.CIMerge == pr.MergeSHA,
		"CI: no retained successful pull_request CI run on the delivered head of #%d", pr.Number)
	gap(f.QueueRun != 0, "merge queue: no retained successful merge-queue run of #%d on the merge commit", pr.Number)
	// Release and installation.
	gap(pr.Release != "" && c.Release == pr.Release && f.CIRelease == pr.Release, "release: confirmation or delivery history differs from the retained release")
	gap(pr.Delivered && pr.ReleaseTarget != "", "install: the retained delivery has no installation proof")
	// Every requirement row is settled in Fleet (satisfied with recorded evidence, or waived); a string is never proof.
	gap(len(rows) > 0, "requirements: the task has no recorded requirement rows")
	for _, row := range rows {
		gap(row.Disposition == reqSatisfied && len(row.Evidence) > 0 || row.Disposition == reqWaived,
			"requirement %s is not settled in Fleet with recorded evidence", row.Id)
	}
	slices.Sort(gaps)
	return gaps
}

// externalDeliveryOf reads the optional `externalDelivery` key of a task_request_acceptance request.
// Verified is always dropped: Fleet fills it from its own reads.
func externalDeliveryOf(rest map[string]json.RawMessage) *externalDeliveryConfirmation {
	raw, ok := rest["externalDelivery"]
	if !ok {
		return nil
	}
	var c externalDeliveryConfirmation
	if json.Unmarshal(raw, &c) != nil {
		return &externalDeliveryConfirmation{} // present but unreadable: every link then reports a gap
	}
	c.Verified = nil
	return &c
}

// externalForgeReply is one forge read taken before the write lock.
type externalForgeReply struct {
	Body []byte
	Err  error
}

func externalForgeKey(tool string, args map[string]string) string {
	return tool + " " + args["owner"] + "/" + args["repo"] + " " + args["number"] + " " + args["base"] + " " + args["head"]
}

// externalForgeRead answers one GitHub tool for the external delivery check from the reads taken before the lock
// (prefetchExternalForge): a read here would run inside the write transaction, where the token mint waits for GLOBAL.
// Tests replace it.
var externalForgeRead = func(q *Request, project, tool string, args map[string]string) ([]byte, error) {
	if r, ok := q.externalForge[externalForgeKey(tool, args)]; ok {
		return r.Body, r.Err
	}
	return nil, fmt.Errorf("forge read %s was not taken before the lock", tool)
}

// prefetchExternalForge takes the forge reads of an external-delivery confirmation (the pull request, then both
// compares) before the operation takes its write lock, each bounded to 20 s. Nothing here decides: refusals and
// unreadable replies are kept and judged by the locked step.
func (a *App) prefetchExternalForge(q *Request, name string, b json.RawMessage) map[string]externalForgeReply {
	var raw struct {
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal(b, &raw) != nil || !idOK(raw.TaskID) {
		return nil
	}
	var c *externalDeliveryConfirmation
	var project string
	pq := *q
	pq.tx, pq.accessTx, pq.externalForge = nil, nil, nil
	_ = a.store.Read(withDBPoolOperation(q.ctx(), name), &pq, func(sub *Request) error {
		t, err := taskLoad(sub, raw.TaskID)
		if err != nil {
			return err
		}
		// Authority and the task's own publication come first: a viewer, or a request naming another change, reads nothing.
		if !mayOperatePausedResult(sub, t) || !maySettleDeliveredResult(sub, t, false) {
			return nil
		}
		pub, err := sub.db().TaskLatestPublishedPR(sub.ctx(), t.ID)
		if err != nil {
			return nil
		}
		project = deref(t.ProjectID)
		defer func() {
			if c != nil && (!strings.EqualFold(c.Repo, pub.Repo) || c.Number != pub.Number) {
				c = nil
			}
		}()
		if name == "task_accept" {
			if offer, ok := deliveredTaskResultOf(t); ok {
				c = offer.PausedExternal
			}
		} else if rest := map[string]json.RawMessage{}; json.Unmarshal(b, &rest) == nil {
			c = externalDeliveryOf(rest)
		}
		return nil
	})
	if c == nil || project == "" || !validCommitSHA(c.ReceiptHead) || !validCommitSHA(c.DeliveredHead) {
		return nil
	}
	owner, repo, _ := strings.Cut(c.Repo, "/")
	out := map[string]externalForgeReply{}
	read := func(tool string, args map[string]string) []byte {
		args["owner"], args["repo"] = owner, repo
		ctx, cancel := context.WithTimeout(q.ctx(), 20*time.Second)
		defer cancel()
		// The read runs on its own goroutine: some steps (the token snapshot) ignore the deadline, the wait does not.
		type result struct {
			body []byte
			err  error
		}
		done := make(chan result, 1)
		go func() {
			body, err := githubReadKeyed(ctx, a, project, tool, args)
			done <- result{body, err}
		}()
		var body []byte
		var err error
		select {
		case r := <-done:
			body, err = r.body, r.err
		case <-ctx.Done():
			err = ctx.Err()
		}
		out[externalForgeKey(tool, args)] = externalForgeReply{body, err}
		if err != nil {
			return nil
		}
		return body
	}
	var pull struct {
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}
	if json.Unmarshal(read("pull_get", map[string]string{"number": strconv.FormatInt(c.Number, 10)}), &pull) != nil || !validCommitSHA(pull.Base.SHA) {
		return out
	}
	for _, head := range []string{c.ReceiptHead, c.DeliveredHead} {
		read("compare_commits", map[string]string{"base": pull.Base.SHA, "head": head})
	}
	return out
}

// readExternalDeliveryFacts reads every proof of the confirmation from Fleet's own sources: the retained
// delivery history (PR CI, merge queue, release) and both patches from the forge.
func readExternalDeliveryFacts(q *Request, project string, pr deliveryMergedPR, c externalDeliveryConfirmation) (externalDeliveryFacts, error) {
	var f externalDeliveryFacts
	prs, err := dhLoad[contract.DeliveryPr](q, "delivery-pr")
	if err != nil {
		return f, err
	}
	for _, p := range prs {
		if p.Number == pr.Number && p.PrCiDone != nil {
			f.CIHead, f.CIDone, f.CIMerge, f.CIRelease = p.HeadSha, *p.PrCiDone, p.MergeSha, deref(p.Release)
		}
	}
	runs, err := dhLoad[contract.DeliveryRun](q, "delivery-run")
	if err != nil {
		return f, err
	}
	for _, r := range runs {
		if r.Pr != nil && *r.Pr == pr.Number && r.Sha == pr.MergeSHA && r.Conclusion == "success" && r.Id > f.QueueRun {
			f.QueueRun, f.QueueURL = r.Id, r.Url
		}
	}
	if !validCommitSHA(c.ReceiptHead) || !validCommitSHA(c.DeliveredHead) {
		f.PatchError = "heads are not full commit SHAs"
		return f, nil
	}
	owner, repo, _ := strings.Cut(c.Repo, "/") // the prefetch reads the confirmation's repository; the gap check refuses a mismatch with pr.Repo
	read := func(tool string, args map[string]string) ([]byte, error) {
		args["owner"], args["repo"] = owner, repo
		return externalForgeRead(q, project, tool, args)
	}
	raw, err := read("pull_get", map[string]string{"number": strconv.FormatInt(pr.Number, 10)})
	var pull struct {
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}
	if err != nil || json.Unmarshal(raw, &pull) != nil || !validCommitSHA(pull.Base.SHA) {
		f.PatchError = "pull request base unreadable"
		return f, nil
	}
	f.PatchBase = pull.Base.SHA
	var problems []string
	patch := func(head string) string {
		raw, err := read("compare_commits", map[string]string{"base": pull.Base.SHA, "head": head})
		if err != nil {
			problems = append(problems, "compare of "+head+" unreadable")
			return ""
		}
		id, ok := githubPatchID(raw)
		if !ok {
			problems = append(problems, "patch of "+head+" is incomplete")
		}
		return id
	}
	f.ReceiptPatch, f.DeliveredPatch = patch(c.ReceiptHead), patch(c.DeliveredHead)
	f.PatchError = strings.Join(problems, "; ")
	return f, nil
}

type githubCompareFile struct {
	Filename         string  `json:"filename"`
	PreviousFilename string  `json:"previous_filename"`
	Status           string  `json:"status"`
	Patch            *string `json:"patch"`
	Changes          *int64  `json:"changes"`
}

// githubPatchID normalizes a GitHub three-dot compare the way gitLabPatchID does: files in path order, status
// and paths kept, hunk positions dropped, every removed, added and context line kept verbatim. A compare that
// may be cut (300 files or more, or a changed file without a text patch) cannot be compared.
func githubPatchID(raw []byte) (string, bool) {
	var cmp struct {
		Files []githubCompareFile `json:"files"`
	}
	if json.Unmarshal(raw, &cmp) != nil || len(cmp.Files) == 0 || len(cmp.Files) >= 300 {
		return "", false
	}
	files := slices.Clone(cmp.Files)
	slices.SortFunc(files, func(a, b githubCompareFile) int {
		return strings.Compare(a.PreviousFilename+"\x00"+a.Filename, b.PreviousFilename+"\x00"+b.Filename)
	})
	var b strings.Builder
	for _, f := range files {
		if f.Patch == nil && (f.Status != "renamed" || f.Changes == nil || *f.Changes != 0) {
			return "", false // binary or too large (a changed rename too): GitHub omits the patch
		}
		if f.Status == "renamed" && (f.Patch != nil || f.Changes == nil || *f.Changes != 0) {
			return "", false // a rename that also changed content, with or without a patch
		}
		fmt.Fprintf(&b, "file %q %q %s\n", f.PreviousFilename, f.Filename, f.Status)
		for _, line := range strings.Split(deref(f.Patch), "\n") {
			if strings.HasPrefix(line, "@@") {
				b.WriteString("@@\n")
				continue
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:]), true
}
