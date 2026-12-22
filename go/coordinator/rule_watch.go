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

	"fleet/contract"
	"fleet/coordinator/db"
)

// The watch of the PostgreSQL test rule after a merge (fleet.md#tests, DESIGN_RULES.md S12). The go check and the
// reviewer stop a pull request that grows the test list; a merge past them, or one that weakens the check itself, is
// seen only here. Every merge to main of the public repository is compared with its first parent. When it adds a list
// entry, or changes S12, the go job of ci.yml or CODEOWNERS, the owner gets one question per merged pull request:
// accept or revert. The watch never holds a merge or a release.
const (
	ruleWatchSource  = "rule-watch"
	ruleWatchEvery   = 5 * time.Minute
	ruleWatchAccept  = "Accept"
	ruleWatchRevert  = "Revert"
	ruleWatchList    = "go/coordinator/testdata/pg-test-files.txt"
	ruleWatchTest    = "go/coordinator/design_rules_test.go"
	ruleWatchRules   = "go/coordinator/DESIGN_RULES.md"
	ruleWatchCI      = ".github/workflows/ci.yml"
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

// ruleWatchPass judges each recent merge to main once. A failed read leaves its merge for the next pass.
func ruleWatchPass(ctx context.Context, a *App, judged map[string]bool) error {
	read := func(tool string, args map[string]string) ([]byte, error) {
		args["owner"], args["repo"] = ciOwner, ciRepo
		b, _, err := githubRead(ctx, a, ciProject, tool, args)
		return b, err
	}
	b, err := read("pulls_closed", map[string]string{})
	if err != nil {
		return err
	}
	var closed []ghPull
	if err := json.Unmarshal(b, &closed); err != nil {
		return err
	}
	var failed []error
	for _, pr := range closed {
		if !ruleWatchDue(pr) || judged[pr.MergeSHA] {
			continue
		}
		before, after, err := ruleWatchFiles(read, pr.MergeSHA)
		if err == nil {
			if changes := ruleWatchChanges(before, after); len(changes) > 0 {
				err = a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return ruleWatchAsk(q, pr, changes) })
			}
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("rule watch of #%d: %w", pr.Number, err))
			continue
		}
		judged[pr.MergeSHA] = true
	}
	return errors.Join(failed...)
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
// exist on a side is "". CODEOWNERS is compared by its presence in the change, so its text is not read.
func ruleWatchFiles(read func(string, map[string]string) ([]byte, error), sha string) (before, after map[string]string, err error) {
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
	text := func(path, ref string) (string, error) {
		b, err := read("merged_rule_file", map[string]string{"path": path, "ref": ref})
		if err == nil {
			b, err = pinsFileOf(b)
		}
		return string(b), err
	}
	for path, sides := range ruleWatchSides(files) {
		if slices.Contains(ruleWatchOwners, path) {
			before[path], after[path] = fmt.Sprint(sides[0]), "changed"
			continue
		}
		before[path], after[path] = "", ""
		if sides[0] {
			if before[path], err = text(path, parent); err != nil {
				return nil, nil, err
			}
		}
		if sides[1] {
			if after[path], err = text(path, sha); err != nil {
				return nil, nil, err
			}
		}
	}
	return before, after, nil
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

// ruleWatchGoJob: the go job of ci.yml without comments and blank lines.
func ruleWatchGoJob(src string) string {
	var out []string
	in := false
	for _, l := range strings.Split(src, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if indent := len(l) - len(strings.TrimLeft(l, " ")); indent <= 2 {
			in = indent == 2 && t == "go:"
		}
		if in {
			out = append(out, strings.TrimRight(l, " \r"))
		}
	}
	return strings.Join(out, "\n")
}

// ruleWatchCard: the question's data. Its ruleWatch field marks a card that only a person with owner authority answers
// (questionAnswerAuthority), with one of its two options (productChoiceMayAnswer).
type ruleWatchCard struct {
	workStallDecision
	productChoiceData
}

// ruleWatchMerge: the merge a Problem of the watch is about.
type ruleWatchMerge struct {
	Number   int64  `json:"pullRequest"`
	URL      string `json:"pullRequestUrl"`
	MergeSHA string `json:"mergeSha"`
}

func ruleWatchCause(pr ghPull) string { return fmt.Sprintf("%s:pr-%d", ruleWatchSource, pr.Number) }

// ruleWatchChoice: the owner's card. Revert is the default option; nothing answers it for the owner yet.
func ruleWatchChoice(pr ghPull, changes []string) *contract.ProductChoice {
	return &contract.ProductChoice{
		Decision:  ptr(cutRunes(fmt.Sprintf("Keep pull request #%d (%s)? It is already merged and %s.", pr.Number, pr.URL, strings.Join(changes, "; it ")), 400)),
		OnSilence: ptr("Revert is the default, but Fleet does not apply it by itself: the change stays on main until you answer."),
		Options:   []string{ruleWatchRevert, ruleWatchAccept},
		OptionDetails: map[string]contract.ProductChoiceOption{
			ruleWatchRevert: {Label: ptr("Revert"), Effect: ptr("A Fleet agent (problem duty, else a project PM) is told to open a pull request that undoes this change.")},
			ruleWatchAccept: {Label: ptr("Accept"), Effect: ptr("The change stays on main and this question is closed.")},
		},
		Recommendation: &contract.QuestionRecommendation{Option: ruleWatchRevert, Reason: "Such a change needs your decision. Accept it only if you agreed to it."},
	}
}

// ruleWatchAsk opens the merge's Problem and its owner question. The Problem's row, open or closed, is the record that
// the merge was asked about.
func ruleWatchAsk(q *Request, pr ghPull, changes []string) error {
	seen, err := q.db().ProblemCauseSeen(q.ctx(), ruleWatchCause(pr))
	if err != nil || seen {
		return err
	}
	owner := ownerEmail(q)
	if owner == "" {
		return errors.New("the Fleet owner is unavailable")
	}
	id, err := problemRaiseID(q, ruleWatchSource, Problem{Cause: ruleWatchCause(pr), ProjectID: ciProject,
		Data: ruleWatchMerge{Number: pr.Number, URL: pr.URL, MergeSHA: pr.MergeSHA},
		Text: fmt.Sprintf("Change nothing and leave this problem open until the owner answers the linked question. Merged pull request #%d (%s) %s.",
			pr.Number, pr.URL, strings.Join(changes, "; it "))})
	if err != nil {
		return err
	}
	p, err := q.db().ProblemGet(q.ctx(), id)
	if err != nil {
		return err
	}
	choice := ruleWatchChoice(pr, changes)
	_, err = createProblemDecision(q, p, questionAsk{
		Kind: "operator_decision", AskedBy: ptr("fleet"), ProjectID: ciProject, DirectToOwner: true,
		Text: fmt.Sprintf("%s\n\n%s: %s\n%s: %s\n\nNo answer: %s", *choice.Decision,
			ruleWatchRevert, *choice.OptionDetails[ruleWatchRevert].Effect, ruleWatchAccept, *choice.OptionDetails[ruleWatchAccept].Effect, *choice.OnSilence),
		Options: jsonBytes(choice.Options),
		Data: jsonBytes(ruleWatchCard{workStallDecision{ProblemID: p.ID, Problem: problemCode(p.Seq), Escalation: "product"},
			productChoiceData{Choice: choice, RuleWatch: pr.Number}}),
	}, owner)
	return err
}

// ruleWatchAnswered: Accept closes the Problem. Revert makes the Problem's text the instruction to revert, which its
// owner bot is woken with. Without an active owner bot it stays unowned and unlinked, so the owner deadline
// (assignDueProblemOwners) hands it to the next agent.
func ruleWatchAnswered(q *Request, p db.Problem, answer string) error {
	if answer == ruleWatchAccept {
		return problemsCloseIDsWithNote(q, []string{p.ID}, "cleared", "The owner accepted the change")
	}
	merge, ok := jsonAs[ruleWatchMerge](p.Data)
	if !ok {
		return fmt.Errorf("problem %s names no merge", problemCode(p.Seq))
	}
	if err := q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: p.ID, Text: ptr(fmt.Sprintf(
		"The owner answered %s. Open a pull request that reverts merge commit %s (pull request #%d) on main, deliver it, then close this problem. %s",
		ruleWatchRevert, merge.MergeSHA, merge.Number, merge.URL))}); err != nil {
		return err
	}
	active := false
	if p.OwnerBotID != nil {
		var err error
		if active, err = botUnpaused(q, *p.OwnerBotID); err != nil {
			return err
		}
	}
	return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working"), ClearQuestion: true, WakeOwner: active, AnswerReceived: active})
}
