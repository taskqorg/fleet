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
	"unicode/utf8"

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

// externalDeliveryRequestFields are the only keys of an `externalDelivery` request object Fleet reads: the
// names of the change. Every other key, whatever its spelling or case, is dropped before decoding.
var externalDeliveryRequestFields = []string{"repo", "number", "receiptHead", "deliveredHead", "mergeSha", "release"}

// externalDeliveryOf reads the optional `externalDelivery` key of a task_request_acceptance request.
// Only the exact name fields are decoded: a supplied proof (`verified`, or any case-folded spelling of it or of
// another field, which Go's decoder would otherwise match) never reaches the decoder, so it can neither count
// nor, when malformed, empty a valid confirmation. Verified is filled by Fleet from its own reads.
func externalDeliveryOf(rest map[string]json.RawMessage) *externalDeliveryConfirmation {
	raw, ok := rest["externalDelivery"]
	if !ok {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return &externalDeliveryConfirmation{} // present but unreadable: every link then reports a gap
	}
	named := map[string]json.RawMessage{}
	for _, k := range externalDeliveryRequestFields {
		if v, ok := fields[k]; ok {
			named[k] = v
		}
	}
	var c externalDeliveryConfirmation
	if json.Unmarshal(jsonBytes(named), &c) != nil {
		return &externalDeliveryConfirmation{}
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

// externalForgeFetch makes one forge read of the prefetch, bounded by externalForgeTimeout. Tests replace both.
var (
	externalForgeFetch   = githubReadKeyed
	externalForgeTimeout = 20 * time.Second
)

// prefetchExternalForge takes the forge reads of an external-delivery confirmation (the pull request, then the
// compare and the raw diff of both heads) before the operation takes its write lock, each bounded to 20 s. Nothing here decides: refusals and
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
		// The operation's own authorization first (an app caller, a declared auth rule): the dispatcher would refuse the
		// call after the reads otherwise.
		if err := authorizeOp(sub, name); err != nil {
			return nil
		}
		t, err := taskLoad(sub, raw.TaskID)
		if err != nil {
			return err
		}
		// Authority and the task's own publication come first: a viewer, or a request naming another change, reads nothing.
		// Offering needs the operator's authority only (offerPausedTaskResult); accepting also needs the settle authority,
		// so a task reserved to a person still gets the offer the person then accepts.
		if !mayOperatePausedResult(sub, t) || name == "task_accept" && !maySettleDeliveredResult(sub, t, false) {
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
	// One deadline for the whole prefetch: the reads run one after another, so a hung step must not cost each of them.
	ctx, cancel := context.WithTimeout(q.ctx(), externalForgeTimeout)
	defer cancel()
	read := func(tool string, args map[string]string) []byte {
		args["owner"], args["repo"] = owner, repo
		// Some steps (the token snapshot) ignore the deadline; the wait does not.
		fetch := externalForgeFetch
		body, err := boundedCall(ctx, func() ([]byte, error) { return fetch(ctx, a, project, tool, args) })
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
		read(externalDiffTool, map[string]string{"base": pull.Base.SHA, "head": head})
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
		args := map[string]string{"base": pull.Base.SHA, "head": head}
		cmp, err := read("compare_commits", args)
		if err != nil {
			problems = append(problems, "compare of "+head+" unreadable")
			return ""
		}
		diff, err := read(externalDiffTool, map[string]string{"base": pull.Base.SHA, "head": head})
		if err != nil {
			problems = append(problems, "diff of "+head+" unreadable")
			return ""
		}
		id, ok := githubPatchID(cmp, diff)
		if !ok {
			problems = append(problems, "patch of "+head+" is incomplete")
		}
		return id
	}
	f.ReceiptPatch, f.DeliveredPatch = patch(c.ReceiptHead), patch(c.DeliveredHead)
	f.PatchError = strings.Join(problems, "; ")
	return f, nil
}

// externalDiffTool reads GitHub's raw three-dot diff (application/vnd.github.diff) of the same range as
// compare_commits: the only GitHub reply that carries file modes, rename similarity and binary markers.
const externalDiffTool = "external_delivery_diff"

type githubCompareFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Additions        *int64 `json:"additions"`
	Deletions        *int64 `json:"deletions"`
}

// githubPatchID is the identity of one head's change against the pull request base, read from GitHub's raw
// three-dot diff of that range. The JSON compare of the same range proves the diff whole: the same files in the
// same order with the same added and removed line counts, and fewer than 300 files (GitHub's compare limit).
// Index lines (blob ids, which move with the base on a rebase) and hunk positions are dropped; every other header
// line (file modes, new and deleted files, rename and copy paths) and every removed, added and context line is
// kept verbatim. A diff that cannot be read whole refuses: a binary file, a rename or copy that also changed
// content, an unexpected line, or any mismatch with the compare.
func githubPatchID(compareJSON, diffReply []byte) (string, bool) {
	var cmp struct {
		Files []githubCompareFile `json:"files"`
	}
	if json.Unmarshal(compareJSON, &cmp) != nil || len(cmp.Files) == 0 || len(cmp.Files) >= 300 {
		return "", false
	}
	text := replanDocumentText(diffReply)
	var flag struct {
		NonUTF8 bool `json:"nonUtf8"`
	}
	if json.Unmarshal(diffReply, &flag) == nil && flag.NonUTF8 || !utf8.ValidString(text) {
		return "", false // the gateway flags a reply whose bytes were not UTF-8 (it replaced them): never read whole
	}
	sections, ok := splitGitDiff(text)
	if !ok || len(sections) != len(cmp.Files) {
		return "", false
	}
	var b strings.Builder
	for i, sec := range sections {
		f := cmp.Files[i]
		from := firstString(f.PreviousFilename, f.Filename)
		if sec[0] != "diff --git "+gitQuotePath("a/"+from)+" "+gitQuotePath("b/"+f.Filename) || f.Additions == nil || f.Deletions == nil {
			return "", false
		}
		var added, removed int64
		inHunks, moved, whole := false, false, false
		var oldMode, newMode bool
		var wantOld, wantNew, haveOld, haveNew int64 // the line counts each hunk header declares, and those it carries
		closeHunk := func() bool { return haveOld == wantOld && haveNew == wantNew }
		for _, line := range sec {
			switch {
			case strings.HasPrefix(line, "@@"):
				if inHunks && !closeHunk() {
					return "", false
				}
				if !hunkCounts(line, &wantOld, &wantNew) {
					return "", false
				}
				haveOld, haveNew = 0, 0
				inHunks = true
				b.WriteString("@@\n")
				continue
			case inHunks:
				switch {
				case strings.HasPrefix(line, "+"):
					added++
					haveNew++
				case strings.HasPrefix(line, "-"):
					removed++
					haveOld++
				case strings.HasPrefix(line, " "):
					haveOld++
					haveNew++
				case strings.HasPrefix(line, "\\"):
				default:
					return "", false
				}
			case strings.HasPrefix(line, "Binary files "), line == "GIT binary patch":
				return "", false // binary content is never read whole
			case strings.HasPrefix(line, "rename from "), strings.HasPrefix(line, "copy from "):
				moved = true
			case strings.HasPrefix(line, "old mode "):
				oldMode = true
			case strings.HasPrefix(line, "new mode "):
				newMode = true
			case line == "similarity index 100%":
				whole = true
			case strings.HasPrefix(line, "index "):
				// Blob ids move with the base; the mode that follows them (present when it did not change) does not.
				if parts := strings.Fields(line); len(parts) > 2 {
					b.WriteString("index " + parts[2] + "\n")
				}
				continue
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
		// A section with no hunk (a pure rename or copy, a mode-only change, an empty file) changes no content: its headers
		// are in the patch id, and a binary file prints the same way. Any content change of a binary file carries its marker.
		if inHunks && !closeHunk() || oldMode != newMode {
			return "", false // a hunk or a mode pair cut short
		}
		if moved && (!whole || inHunks) || added != *f.Additions || removed != *f.Deletions {
			return "", false // a rename or copy that also changed content, or a diff that disagrees with the compare
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:]), true
}

// splitGitDiff cuts a git diff into its file sections, each starting with its "diff --git" line. A diff with text
// before its first section, or with none, is not a whole diff.
func splitGitDiff(text string) ([][]string, bool) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	var out [][]string
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			out = append(out, []string{line})
			continue
		}
		if len(out) == 0 {
			return nil, false
		}
		out[len(out)-1] = append(out[len(out)-1], line)
	}
	return out, len(out) > 0
}

// gitQuotePath is git's quoting of a path in a diff header (core.quotePath on): a path with a control character, a
// quote, a backslash or a byte of 0x80 or more is wrapped in double quotes with C escapes and octal bytes.
func gitQuotePath(p string) string {
	plain := true
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == '"' || c == '\\' || c >= 0x7f {
			plain = false
		}
	}
	if plain {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 7 && c <= 13:
			b.WriteString(`\` + string("abtnvfr"[c-7]))
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, `\%03o`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// hunkCounts reads the old and new line counts of a "@@ -a[,b] +c[,d] @@" header (a missing count is 1).
func hunkCounts(line string, oldN, newN *int64) bool {
	f := strings.Fields(line)
	if len(f) < 3 || f[0] != "@@" || !strings.HasPrefix(f[1], "-") || !strings.HasPrefix(f[2], "+") {
		return false
	}
	count := func(s string) (int64, bool) {
		_, n, found := strings.Cut(s[1:], ",")
		if !found {
			return 1, true
		}
		v, err := strconv.ParseInt(n, 10, 64)
		return v, err == nil && v >= 0
	}
	var ok1, ok2 bool
	*oldN, ok1 = count(f[1])
	*newN, ok2 = count(f[2])
	return ok1 && ok2
}
