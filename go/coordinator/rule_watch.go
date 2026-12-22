package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The watch of the PostgreSQL test rule after a merge (fleet.md#tests, DESIGN_RULES.md S12). The go check and the
// reviewer stop a pull request that grows the test list; a merge past them, or one that weakens the check itself, is
// seen only here. Every merge to main of the public repository is compared with its first parent. When it adds a list
// entry, or changes S12, the go job of ci.yml (with the jobs behind it) or CODEOWNERS, the owner gets one question per merged pull request:
// accept or revert. Without an answer in ruleWatchSilence, or on the answer Revert, Fleet creates one task that reverts
// the merge through an ordinary pull request. The watch never pushes to main and never holds a merge or a release.
const (
	ruleWatchSource  = "rule-watch"
	ruleWatchEvery   = 5 * time.Minute
	ruleWatchAccept  = "Accept"
	ruleWatchRevert  = "Revert"
	ruleWatchList    = "go/coordinator/testdata/pg-test-files.txt"
	ruleWatchTest    = "go/coordinator/design_rules_test.go"
	ruleWatchRules   = "go/coordinator/DESIGN_RULES.md"
	ruleWatchCI      = ".github/workflows/ci.yml"
	ruleWatchSilence = 24 * time.Hour
	ruleWatchPages   = 30 // GitHub lists at most 3000 files of a commit
	ruleWatchPerPage = 100
)

// ruleWatchFrom: merges before the watch existed are not asked about.
var ruleWatchFrom = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)

// ruleWatchOwners: the places GitHub reads CODEOWNERS from. Any change of one is asked about.
var ruleWatchOwners = []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}

var ruleWatchSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func init() {
	onStart(func(ctx context.Context, a *App) {
		judged := map[string]bool{} // merges judged by this process; the Problem of a merge keeps it asked once
		every(ctx, ruleWatchSource, ruleWatchEvery, func(ctx context.Context) error { return ruleWatchPass(ctx, a, judged) })
	})
}

type ruleWatchRead func(tool string, args map[string]string) ([]byte, error)

// ruleWatchPass settles the open questions, then judges each recent merge to main once. A failed read leaves its
// question or merge for the next pass.
func ruleWatchPass(ctx context.Context, a *App, judged map[string]bool) error {
	read := ruleWatchRead(func(tool string, args map[string]string) ([]byte, error) {
		args["owner"], args["repo"] = ciOwner, ciRepo
		b, _, err := githubRead(ctx, a, ciProject, tool, args)
		return b, err
	})
	return errors.Join(ruleWatchSettle(ctx, a, read, time.Now()), ruleWatchJudge(ctx, a, read, judged))
}

func ruleWatchJudge(ctx context.Context, a *App, read ruleWatchRead, judged map[string]bool) error {
	b, err := read("pulls_closed", map[string]string{})
	if err != nil {
		return err
	}
	var closed []ghPull
	if err := json.Unmarshal(b, &closed); err != nil {
		return err
	}
	// Oldest merge first, and none past a failed one: a revert read before the merge it takes back looks like a change of
	// its own, and silence would then bring the reverted change back.
	slices.SortStableFunc(closed, func(a, b ghPull) int { return strings.Compare(deref(a.MergedAt), deref(b.MergedAt)) })
	for _, pr := range closed {
		if !ruleWatchDue(pr) || judged[pr.MergeSHA] {
			continue
		}
		before, after, err := ruleWatchFiles(read, pr.MergeSHA)
		if err == nil {
			if changes := ruleWatchChanges(before, after); len(changes) > 0 {
				var undo, byTask bool
				if undo, byTask, err = ruleWatchUndo(ctx, a, read, pr, before, after); err == nil && !undo {
					err = a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return ruleWatchAsk(q, pr, changes, !byTask) })
				}
			}
		}
		if err != nil {
			return fmt.Errorf("rule watch of #%d: %w", pr.Number, err)
		}
		judged[pr.MergeSHA] = true
	}
	return nil
}

// ruleWatchDue: a pull request merged to main since the watch exists.
func ruleWatchDue(pr ghPull) bool {
	at, err := time.Parse(time.RFC3339, deref(pr.MergedAt))
	return err == nil && !at.Before(ruleWatchFrom) && pr.Base.Ref == "main" && ruleWatchSHA.MatchString(pr.MergeSHA)
}

// ghCommitFile: one file of a commit against its first parent.
type ghCommitFile struct {
	Name     string `json:"filename"`
	Status   string `json:"status"`
	Previous string `json:"previous_filename"`
}

// ruleWatchFiles: the watched files the merge changed, before (at its first parent) and after. A file that does not
// exist on a side is "".
func ruleWatchFiles(read ruleWatchRead, sha string) (before, after map[string]string, err error) {
	before, after = map[string]string{}, map[string]string{}
	var parent string
	files := []ghCommitFile{}
	for page := 1; page <= ruleWatchPages; page++ {
		b, err := read("merged_commit", map[string]string{"sha": sha, "page": strconv.Itoa(page)})
		if err != nil {
			return nil, nil, err
		}
		var c struct {
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
			Files []ghCommitFile `json:"files"`
		}
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, nil, err
		}
		if len(c.Parents) == 0 || !ruleWatchSHA.MatchString(c.Parents[0].SHA) {
			return nil, nil, fmt.Errorf("commit %s has no parent", sha)
		}
		parent = c.Parents[0].SHA
		files = append(files, c.Files...)
		if len(c.Files) < ruleWatchPerPage {
			break
		}
	}
	for path, sides := range ruleWatchSides(files) {
		before[path], after[path] = "", ""
		if sides[0] {
			if before[path], err = read.text(path, parent); err != nil {
				return nil, nil, err
			}
		}
		if sides[1] {
			if after[path], err = read.text(path, sha); err != nil {
				return nil, nil, err
			}
		}
	}
	return before, after, nil
}

func (read ruleWatchRead) text(path, ref string) (string, error) {
	b, err := read("merged_rule_file", map[string]string{"path": path, "ref": ref})
	if err == nil {
		b, err = pinsFileOf(b)
	}
	return string(b), err
}

// ruleWatchSides: the watched paths among files, and whether each exists before and after the change.
func ruleWatchSides(files []ghCommitFile) map[string][2]bool {
	watched := append([]string{ruleWatchList, ruleWatchTest, ruleWatchRules, ruleWatchCI}, ruleWatchOwners...)
	out := map[string][2]bool{}
	mark := func(path string, before, after bool) {
		if slices.Contains(watched, path) {
			s := out[path]
			out[path] = [2]bool{s[0] || before, s[1] || after}
		}
	}
	for _, f := range files {
		mark(f.Name, f.Status != "added" && f.Status != "renamed" && f.Status != "copied", f.Status != "removed")
		if f.Status == "renamed" {
			mark(f.Previous, true, false)
		}
	}
	return out
}

// ruleWatchChanges: what the owner is asked about, in plain words; none for a list that only shrinks and for an edit
// of ci.yml or design_rules_test.go outside the go job and S12.
func ruleWatchChanges(before, after map[string]string) []string {
	out := []string{}
	if added := ruleWatchAdded(before[ruleWatchList], after[ruleWatchList]); len(added) > 0 {
		names, more := added, ""
		if len(names) > 2 {
			names, more = names[:2], fmt.Sprintf(" and %d more", len(added)-2)
		}
		out = append(out, "lets more tests use the test database: "+strings.Join(names, ", ")+more)
	}
	if ruleWatchS12(before[ruleWatchTest]) != ruleWatchS12(after[ruleWatchTest]) || ruleWatchRow(before[ruleWatchRules]) != ruleWatchRow(after[ruleWatchRules]) {
		out = append(out, "changes the check that limits such tests")
	}
	if ruleWatchGoJob(before[ruleWatchCI]) != ruleWatchGoJob(after[ruleWatchCI]) {
		out = append(out, "changes the go job that runs the tests before a merge")
	}
	if slices.ContainsFunc(ruleWatchOwners, func(p string) bool { return before[p] != after[p] }) {
		out = append(out, "changes CODEOWNERS, the list of who approves changes")
	}
	return out
}

// ruleWatchPart: what the watch compares of a file other than the list.
func ruleWatchPart(path, text string) string {
	switch path {
	case ruleWatchTest:
		return ruleWatchS12(text)
	case ruleWatchRules:
		return ruleWatchRow(text)
	case ruleWatchCI:
		return ruleWatchGoJob(text)
	}
	return text
}

// ruleWatchChanged: the watched files other than the list whose compared part differs.
func ruleWatchChanged(before, after map[string]string) []string {
	out := []string{}
	for path := range before {
		if path != ruleWatchList && ruleWatchPart(path, before[path]) != ruleWatchPart(path, after[path]) {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// ruleWatchGone: nothing the merge (before, after) loosened is in now any more.
func ruleWatchGone(before, after, now map[string]string) bool {
	for _, line := range ruleWatchAdded(before[ruleWatchList], after[ruleWatchList]) {
		name, _, _ := strings.Cut(line, " ")
		if slices.ContainsFunc(ruleWatchAdded("", now[ruleWatchList]), func(l string) bool { n, _, _ := strings.Cut(l, " "); return n == name }) {
			return false
		}
	}
	return !slices.ContainsFunc(ruleWatchChanged(before, after), func(path string) bool {
		return ruleWatchPart(path, now[path]) != ruleWatchPart(path, before[path])
	})
}

// ruleWatchUndoes: the later merge adds no list entry, and every other part it changes goes back to what it was before
// the earlier merge changed it.
func ruleWatchUndoes(before, after, laterBefore, laterAfter map[string]string) bool {
	changed := ruleWatchChanged(before, after)
	return len(ruleWatchAdded(laterBefore[ruleWatchList], laterAfter[ruleWatchList])) == 0 &&
		!slices.ContainsFunc(ruleWatchChanged(laterBefore, laterAfter), func(path string) bool {
			return !slices.Contains(changed, path) || ruleWatchPart(path, laterAfter[path]) != ruleWatchPart(path, before[path])
		})
}

// ruleWatchUndo: whether pr only takes back a merge whose question is open or that Fleet reverts (undo: nobody is
// asked), and whether pr is the pull request of such a revert task (byTask: silence must not revert the revert). The
// newest earlier merge that changed the same part decides, so taking back an accepted change is asked about.
func ruleWatchUndo(ctx context.Context, a *App, read ruleWatchRead, pr ghPull, before, after map[string]string) (undo, byTask bool, err error) {
	var asked []db.RuleWatchMergesRow
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		if asked, err = q.db().RuleWatchMerges(q.ctx()); err != nil {
			return err
		}
		for _, m := range asked {
			if m.RevertTask == "" {
				continue
			}
			id, err := q.db().TaskIDByCode(q.ctx(), m.RevertTask)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			own, err := q.db().TaskLatestPublishedPR(q.ctx(), id)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			byTask = byTask || err == nil && own.Number == pr.Number && strings.EqualFold(own.Repo, ciOwner+"/"+ciRepo)
		}
		return nil
	}); err != nil {
		return false, false, err
	}
	parts := ruleWatchChanged(before, after)
	for _, m := range asked {
		merge, ok := jsonAs[ruleWatchMerge](m.Data)
		if !ok || merge.MergedAt >= deref(pr.MergedAt) {
			continue
		}
		was, then, err := ruleWatchFiles(read, merge.MergeSHA)
		if err != nil {
			return false, false, err
		}
		if slices.ContainsFunc(ruleWatchChanged(was, then), func(path string) bool { return slices.Contains(parts, path) }) {
			return m.Undoing && ruleWatchUndoes(was, then, before, after), byTask, nil
		}
	}
	return false, byTask, nil
}

// ruleWatchSettle ends the open questions that need no answer: the change is gone from main, or nobody answered in
// time and Fleet creates the revert task. It also closes the Problem of a question that a person withdrew.
func ruleWatchSettle(ctx context.Context, a *App, read ruleWatchRead, now time.Time) error {
	var open []db.RuleWatchPendingRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) { open, err = q.db().RuleWatchPending(q.ctx()); return err }); err != nil {
		return err
	}
	withdrawn := []string{}
	open = slices.DeleteFunc(open, func(r db.RuleWatchPendingRow) bool {
		if r.Withdrawn {
			withdrawn = append(withdrawn, r.ProblemID)
		}
		return r.Withdrawn
	})
	if len(withdrawn) > 0 {
		if err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			return problemsCloseIDsWithNote(q, withdrawn, "cleared", "The question was withdrawn. The change stays.")
		}); err != nil {
			return err
		}
	}
	if len(open) == 0 {
		return nil
	}
	b, err := read("delivery_required_branch", map[string]string{"ref": "main"})
	if err != nil {
		return err
	}
	var main struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(b, &main); err != nil {
		return err
	}
	if !ruleWatchSHA.MatchString(main.Commit.SHA) {
		return errors.New("rule watch: the head of main is unknown")
	}
	var failed []error
	for _, row := range open {
		gone, err := ruleWatchGoneAt(read, row.Data, main.Commit.SHA)
		if err == nil && (gone || row.RevertAt > 0 && now.UnixMilli() >= row.RevertAt) {
			err = a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return ruleWatchEnd(q, row, gone) })
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("rule watch of question %s: %w", row.QuestionID, err))
		}
	}
	return errors.Join(failed...)
}

func ruleWatchGoneAt(read ruleWatchRead, data []byte, head string) (bool, error) {
	merge, ok := jsonAs[ruleWatchMerge](data)
	if !ok {
		return false, errors.New("the problem names no merge")
	}
	before, after, err := ruleWatchFiles(read, merge.MergeSHA)
	if err != nil {
		return false, err
	}
	now := map[string]string{}
	for path := range before {
		if now[path], err = read.text(path, head); err != nil && !ruleWatchAbsent(err) {
			return false, err
		}
	}
	return ruleWatchGone(before, after, now), nil
}

// ruleWatchAbsent: GitHub has no such file, through the gateway (readForgeGateway) or the public read (githubPublic).
func ruleWatchAbsent(err error) bool {
	return strings.HasSuffix(err.Error(), ": http-404 404") || strings.Contains(err.Error(), "GitHub 404 ")
}

// ruleWatchEnd withdraws an open question with its reason. An answer that came first wins: then nothing is done here.
func ruleWatchEnd(q *Request, row db.RuleWatchPendingRow, gone bool) error {
	reason := "No answer in time. Fleet reverts the change."
	if gone {
		reason = "The change is no longer on main."
	}
	moved, err := questionTransition(q, row.QuestionID, questionEvent{To: "withdrawn", Withdrawal: jsonBytes(struct {
		Reason string `json:"reason"`
		Actor  string `json:"actor"`
		At     int64  `json:"at"`
	}{reason, "fleet", nowMs()})})
	if err != nil || !moved {
		return err
	}
	if err := audit(q, "question:"+row.QuestionID, "state", "open", "withdrawn", auditExtra{ProjectID: ptr(ciProject), Reason: reason}); err != nil {
		return err
	}
	p, err := q.db().ProblemLock(q.ctx(), row.ProblemID)
	if err != nil {
		return err
	}
	if gone {
		return problemsCloseIDsWithNote(q, []string{p.ID}, "cleared", reason)
	}
	return ruleWatchRevertTask(q, p, "Nobody answered the question about it in time")
}

// ruleWatchRevertTask creates the task that reverts the merge and closes the Problem with its code. A merge has one
// Problem and one question, and this runs only when that question ends, so a merge gets at most one such task.
func ruleWatchRevertTask(q *Request, p db.Problem, why string) error {
	merge, ok := jsonAs[ruleWatchMerge](p.Data)
	if !ok {
		return fmt.Errorf("problem %s names no merge", problemCode(p.Seq))
	}
	title, outcome := ruleWatchRevertBrief(merge, why)
	id, err := createTask(q, newTask{ProjectID: ptr(ciProject), Title: title, ExpectedOutcome: &outcome,
		CompletionRequirements: json.RawMessage(`{"visualImpact":"nonvisual"}`), CreatedBy: "fleet", DirectedBy: ownerEmail(q)})
	if err != nil {
		return err
	}
	code, err := q.db().TaskCodeByID(q.ctx(), id)
	if err != nil {
		return err
	}
	if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Work: code}); err != nil {
		return err
	}
	return problemsCloseIDsWithNote(q, []string{p.ID}, "tracked", why+". Task "+deref(code)+" reverts the change.")
}

func ruleWatchRevertBrief(m ruleWatchMerge, why string) (title, outcome string) {
	return fmt.Sprintf("Revert pull request #%d: it loosened the PostgreSQL test rule", m.Number), fmt.Sprintf(
		"%s, so pull request #%d (%s), merge commit %s, is reverted on main.\n\n"+
			"- Open one ordinary pull request that undoes that merge commit. It passes review and CI like any other. Never push to main.\n"+
			"- Put %s, design rule S12 (%s, %s), the go job of %s and CODEOWNERS back exactly as they were before the merge, where the merge changed them. Keep later unrelated changes.\n"+
			"- If an earlier merge had already loosened the same part and that is undone on main, keep the stricter state. Never make the rule looser than main has it.\n"+
			"- If tests the merge added need the test list entries it added, take those tests out too.\n"+
			"- If the change is already gone from main, open no pull request and report that.\n"+
			"- Rules: fleet.md#tests.",
		why, m.Number, m.URL, m.MergeSHA, ruleWatchList, ruleWatchTest, ruleWatchRules, ruleWatchCI)
}

// ruleWatchAdded: the list entries after has and before does not, each with the question code on its line.
func ruleWatchAdded(before, after string) []string {
	entries := func(src string) (names []string, lines map[string]string) {
		lines = map[string]string{}
		for _, l := range strings.Split(src, "\n") {
			name, note, _ := strings.Cut(l, "#")
			if name = strings.TrimSpace(name); name != "" {
				names, lines[name] = append(names, name), strings.TrimSpace(note)
			}
		}
		return names, lines
	}
	_, old := entries(before)
	names, lines := entries(after)
	out := []string{}
	for _, name := range names {
		if _, ok := old[name]; ok {
			continue
		}
		if note := lines[name]; note != "" {
			name += " (names " + note + ")"
		}
		out = append(out, name)
	}
	return out
}

// ruleWatchS12: the code of design rule S12 in design_rules_test.go without its comments: the test that runs it, the
// reader of the test files and every declaration named designPG* or designCheckPG*, and the file's build constraints.
// A file that does not parse is compared whole.
func ruleWatchS12(src string) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "design_rules_test.go", src, parser.SkipObjectResolution)
	if err != nil {
		return src
	}
	ours := func(name string) bool {
		return name == "TestDesignRules" || name == "designSources" || strings.HasPrefix(name, "designPG") || strings.HasPrefix(name, "designCheckPG")
	}
	var out bytes.Buffer
	for _, l := range strings.Split(src, "\n") {
		if strings.HasPrefix(l, "package ") {
			break
		}
		if strings.HasPrefix(l, "//go:build") {
			out.WriteString(l + "\n")
		}
	}
	for _, d := range f.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if !ours(x.Name.Name) {
				continue
			}
		case *ast.GenDecl:
			if !slices.ContainsFunc(x.Specs, func(s ast.Spec) bool {
				v, ok := s.(*ast.ValueSpec)
				return ok && slices.ContainsFunc(v.Names, func(n *ast.Ident) bool { return ours(n.Name) })
			}) {
				continue
			}
		}
		if err := format.Node(&out, fset, d); err != nil {
			return src
		}
		out.WriteString("\n")
	}
	return out.String()
}

// ruleWatchRow: the S12 row of DESIGN_RULES.md.
func ruleWatchRow(src string) string {
	for _, l := range strings.Split(src, "\n") {
		if strings.HasPrefix(l, "| S12 |") {
			return strings.TrimSpace(l)
		}
	}
	return ""
}

// ruleWatchGoJobs: the required go check and the jobs it needs, which run its checks (go-test runs S12). Removing or
// renaming one changes the compared text.
var ruleWatchGoJobs = []string{"go:", "go-build:", "go-test:", "ui-stability:"}

// ruleWatchGoJob: the go job of ci.yml and the jobs behind it, without comments and blank lines.
func ruleWatchGoJob(src string) string {
	var out []string
	in := false
	for _, l := range strings.Split(src, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if indent := len(l) - len(strings.TrimLeft(l, " ")); indent <= 2 {
			in = indent == 2 && slices.Contains(ruleWatchGoJobs, t)
		}
		if in {
			out = append(out, strings.TrimRight(l, " \r"))
		}
	}
	return strings.Join(out, "\n")
}

// ruleWatchCard: the question's data. Its ruleWatch field marks a card that only a person with owner authority answers
// (questionAnswerAuthority), with one of its two options (productChoiceMayAnswer).
// RevertAt (Unix ms) is when Fleet reverts the merge without an answer; 0 is never.
type ruleWatchCard struct {
	workStallDecision
	productChoiceData
	RevertAt int64 `json:"revertAt,omitempty"`
}

// ruleWatchMerge: the merge a Problem of the watch is about.
type ruleWatchMerge struct {
	Number   int64  `json:"pullRequest"`
	URL      string `json:"pullRequestUrl"`
	MergeSHA string `json:"mergeSha"`
	MergedAt string `json:"mergedAt"` // RFC 3339 in UTC, as GitHub writes it
}

func ruleWatchCause(pr ghPull) string { return fmt.Sprintf("%s:pr-%d", ruleWatchSource, pr.Number) }

// ruleWatchChoice: the owner's card. Revert is the default: Fleet applies it at revertAt (0: the change stays until the
// owner answers).
func ruleWatchChoice(pr ghPull, changes []string, revertAt int64) *contract.ProductChoice {
	silence := "Fleet does not revert this by itself, because it comes from a revert task: the change stays on main until you answer."
	if revertAt > 0 {
		silence = "Fleet creates a task that reverts the change, on " + time.UnixMilli(revertAt).UTC().Format("2 January 2006 at 15:04 UTC") + "."
	}
	return &contract.ProductChoice{
		Decision:  ptr(cutRunes(fmt.Sprintf("Keep pull request #%d (%s)? It is already merged and %s.", pr.Number, pr.URL, strings.Join(changes, "; it ")), 400)),
		OnSilence: &silence,
		Options:   []string{ruleWatchRevert, ruleWatchAccept},
		OptionDetails: map[string]contract.ProductChoiceOption{
			ruleWatchRevert: {Label: ptr("Revert"), Effect: ptr("Fleet creates a task that opens a pull request which undoes this change, with review and CI.")},
			ruleWatchAccept: {Label: ptr("Accept"), Effect: ptr("The change stays on main and this question is closed.")},
		},
		Recommendation: &contract.QuestionRecommendation{Option: ruleWatchRevert, Reason: "Such a change needs your decision. Accept it only if you agreed to it."},
	}
}

// ruleWatchAsk opens the merge's Problem and its owner question. The Problem's row, open or closed, is the record that
// the merge was asked about.
func ruleWatchAsk(q *Request, pr ghPull, changes []string, byDefault bool) error {
	seen, err := q.db().ProblemCauseSeen(q.ctx(), ruleWatchCause(pr))
	if err != nil || seen {
		return err
	}
	owner := ownerEmail(q)
	if owner == "" {
		return errors.New("the Fleet owner is unavailable")
	}
	id, err := problemRaiseID(q, ruleWatchSource, Problem{Cause: ruleWatchCause(pr), ProjectID: ciProject,
		Data: ruleWatchMerge{Number: pr.Number, URL: pr.URL, MergeSHA: pr.MergeSHA, MergedAt: deref(pr.MergedAt)},
		Text: fmt.Sprintf("Change nothing and leave this problem open until the owner answers the linked question. Merged pull request #%d (%s) %s.",
			pr.Number, pr.URL, strings.Join(changes, "; it "))})
	if err != nil {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), id)
	if err != nil {
		return err
	}
	var revertAt int64
	if byDefault {
		revertAt = time.Now().Add(ruleWatchSilence).UnixMilli()
	}
	choice := ruleWatchChoice(pr, changes, revertAt)
	_, err = createProblemDecision(q, p, questionAsk{
		Kind: "operator_decision", AskedBy: ptr("fleet"), ProjectID: ciProject, DirectToOwner: true,
		Text: fmt.Sprintf("%s\n\n%s: %s\n%s: %s\n\nNo answer: %s", *choice.Decision,
			ruleWatchRevert, *choice.OptionDetails[ruleWatchRevert].Effect, ruleWatchAccept, *choice.OptionDetails[ruleWatchAccept].Effect, *choice.OnSilence),
		Options: jsonBytes(choice.Options),
		Data: jsonBytes(ruleWatchCard{workStallDecision{ProblemID: p.ID, Problem: problemCode(p.Seq), Escalation: "product"},
			productChoiceData{Choice: choice, RuleWatch: pr.Number}, revertAt}),
	}, owner)
	return err
}

// ruleWatchAnswered: Accept closes the Problem and records the decision. Revert creates the revert task.
func ruleWatchAnswered(q *Request, p db.Problem, answer string) error {
	if answer == ruleWatchAccept {
		return problemsCloseIDsWithNote(q, []string{p.ID}, "cleared", "The owner accepted the change")
	}
	return ruleWatchRevertTask(q, p, "The owner answered "+ruleWatchRevert)
}
