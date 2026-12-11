package main

import (
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"
)

const nothingDelivered = "nothing_delivered"

type runHealth struct {
	Work        contract.RunWork              `json:"work"`
	Start       *contract.WorktreeObservation `json:"start,omitempty"`
	Last        *contract.WorktreeObservation `json:"last,omitempty"`
	Sequence    int64                         `json:"sequence"`
	EditClaim   bool                          `json:"editClaim,omitempty"`
	CommitClaim bool                          `json:"commitClaim,omitempty"`
	Handoff     bool                          `json:"handoff,omitempty"` // passed on an open handoff
	Draft       *runHealthDraft               `json:"draft,omitempty"`
}

type runHealthDraft struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Cwd    string `json:"cwd"`
}

func readRunHealth(raw json.RawMessage) runHealth {
	var h runHealth
	_ = json.Unmarshal(raw, &h)
	return h
}

func validWorktreeObservation(s *contract.WorktreeObservation) bool {
	if s == nil {
		return false
	}
	switch s.State {
	case "observed":
		return s.Head != nil && (len(*s.Head) == 40 || len(*s.Head) == 64) &&
			s.ChangedFiles != nil && *s.ChangedFiles >= 0 && validDigest(deref(s.WorktreeDigest))
	case "no_worktree":
		return true
	}
	return false
}

func (h *runHealth) observe(s *contract.WorktreeObservation, at int64) string {
	h.Draft = nil
	if s.Phase == "start" {
		h.Start = s
		h.Work.Since = at
	}
	if h.Start == nil {
		return ""
	}
	h.Work.CheckedAt = at
	if s.Phase == "exit" {
		h.Work.Ended = new(true)
	}
	h.Work.State = "unknown"
	if !validWorktreeObservation(h.Start) || !validWorktreeObservation(s) || s.State != h.Start.State {
		h.Last = s
		return ""
	}
	h.Work.State = "observed"
	var missing string
	if validWorktreeObservation(h.Last) && s.State == h.Last.State {
		change := observedWorkChange(h.Last, s)
		if change != "" {
			h.Work.LastChange, h.Work.LastChangeAt = &change, &at
		}
		switch {
		case h.CommitClaim && deref(h.Last.Head) == deref(s.Head):
			missing = "commit"
		case h.EditClaim && change != "edit" && change != "commit":
			missing = "edit"
		}
	}
	h.Last = s
	h.EditClaim, h.CommitClaim = false, false
	return missing
}

func observedWorkChange(before, after *contract.WorktreeObservation) string {
	switch {
	case deref(before.Head) != deref(after.Head):
		return "commit"
	case deref(before.WorktreeDigest) != deref(after.WorktreeDigest):
		return "edit"
	case !isTrue(before.Pushed) && isTrue(after.Pushed):
		return "push"
	}
	return ""
}

// Read positive tool reports only. An attempted edit or commit is not a claim
// of success, and ordinary prose is not reliable effect evidence.
var gitCommitCommand = regexp.MustCompile(`\bgit(?:[ \t]+-C[ \t]+([^ \t]+))?[ \t]+commit(?:[ \t]|$)`)

var gitCommitReport = regexp.MustCompile(`(?m)^\[([^\r\n\]]+) [0-9a-f]{7,64}\] [^\r\n]+`)

var draftWorktreeAdd = regexp.MustCompile(`^git worktree add -b ([A-Za-z0-9_./-]+) (\.egm/[A-Za-z0-9_./-]+) [A-Za-z0-9_./-]+$`)
var draftWorktreeReady = regexp.MustCompile(`(?m)^HEAD is now at [0-9a-f]{7,64} [^\r\n]+`)
var draftGitCommand = regexp.MustCompile(`^(?:diff --(?:check|stat)(?: [A-Za-z0-9_./-]+)?|status (?:-sb|--short)|add(?: [A-Za-z0-9_./-]+)+|commit -m '[A-Za-z0-9_./: ()-]+'|format-patch -1 --stdout > \.egm/[A-Za-z0-9_-]+\.patch)$`)

// ponytail: recognize literal Git chains from the retained Codex command shape.
// Other shell syntax keeps the existing claim and clears the checkout evidence.
func draftGitChain(commands []string, target string) bool {
	for _, command := range commands {
		args, ok := strings.CutPrefix(command, "git -C "+target+" ")
		if !ok || !draftGitCommand.MatchString(args) {
			return false
		}
	}
	return true
}

func (h *runHealth) shellCommitClaim(e db.Execution, b gapBlock, cwd string) bool {
	input, output := outputText(b.Input), outputText(b.Output)
	commit := b.State == "completed" && gitCommitCommand.MatchString(input) && gitCommitReport.MatchString(output)
	previous := h.Draft
	h.Draft = nil
	if deref(e.ProjectID) != "fleet" || deref(e.Harness) != "codex" || b.State != "completed" || !path.IsAbs(cwd) {
		return commit
	}
	if script, ok := strings.CutPrefix(input, "/bin/bash -lc "); ok && len(script) >= 2 &&
		(script[0] == '\'' || script[0] == '"') && script[len(script)-1] == script[0] {
		input = script[1 : len(script)-1]
	}
	commands := strings.Split(input, " && ")
	if previous != nil && previous.Cwd == cwd && draftGitChain(commands, previous.Path) {
		if !commit {
			h.Draft = previous
			return false
		}
		reports := gitCommitReport.FindAllStringSubmatch(output, 2)
		matches := gitCommitCommand.FindAllStringSubmatch(input, 2)
		return len(matches) != 1 || len(reports) != 1 || reports[0][1] != previous.Branch
	}
	add := draftWorktreeAdd.FindStringSubmatch(commands[0])
	if add == nil || path.Clean(add[2]) != add[2] || !draftGitChain(commands[1:], add[2]) ||
		!strings.HasPrefix(output, "Preparing worktree (new branch '"+add[1]+"')\n") || !draftWorktreeReady.MatchString(output) {
		return commit
	}
	session := deref(e.SessionID)
	dispatch := rawObject(recOf(json.RawMessage(e.Data))).object("dispatch")
	managed, _ := jsonAs[bool](dispatch["branch"])
	if session != "" && managed && dispatch.text("workingDirectory") == "" &&
		!strings.HasSuffix(add[1], "/"+contract.WorkspaceSession(session, dispatch.text("workspaceKey"))) {
		h.Draft = &runHealthDraft{Path: add[2], Branch: add[1], Cwd: cwd}
	}
	return commit
}

func (h *runHealth) workClaims(e db.Execution, data rawObject) (edit, commit bool) {
	var blocks []gapBlock
	_ = json.Unmarshal(data.object("fleetNormalized")["blocks"], &blocks)
	for _, b := range blocks {
		if b.Kind != "tool" {
			continue
		}
		switch b.Name {
		case "fileChange", "file_change":
			edit = edit || b.State == "completed" && (deref(e.ProjectID) != "fleet" || !fleetWorkingPaperChanges(e, b.Input))
		case "Edit", "MultiEdit", "Write", "apply_patch", "write_to_file", "replace_file_content", "multi_replace_file_content":
			edit = edit || b.State == "completed"
		case "commandExecution", "command_execution", "Bash", "bash", "shell", "run_shell_command", "exec_command", "local_shell":
			claim := h.shellCommitClaim(e, b, data.object("item").text("cwd"))
			commit = commit || claim
		}
	}
	return edit, commit
}

// Fleet reserves the worktree's .egm directory for ignored working papers.
// A move can affect the sampled worktree at either endpoint.
func fleetWorkingPaperChanges(e db.Execution, input json.RawMessage) bool {
	var changes []struct {
		Path string `json:"path"`
		Kind struct {
			Type     string          `json:"type"`
			MovePath json.RawMessage `json:"move_path"`
		} `json:"kind"`
	}
	if json.Unmarshal(input, &changes) != nil || len(changes) == 0 {
		return false
	}
	session := deref(e.SessionID)
	workspace := session
	if key := rawObject(recOf(json.RawMessage(e.Data))).object("dispatch").text("workspaceKey"); key != "" {
		workspace = path.Join(session, "workspaces", contract.WorkspaceDirectory(key))
	}
	workingPaper := func(name string) bool {
		if path.IsAbs(name) {
			if session == "" {
				return false
			}
			_, name, _ = strings.Cut(name, "/"+workspace+"/worktree/")
		}
		return strings.HasPrefix(path.Clean(name), ".egm/")
	}
	for _, change := range changes {
		if !workingPaper(change.Path) {
			return false
		}
		switch change.Kind.Type {
		case "add", "delete":
		case "update":
			var destination *string
			if json.Unmarshal(change.Kind.MovePath, &destination) != nil || destination != nil && !workingPaper(*destination) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func ingestRunHealth(q *Request, e db.Execution, batch []preparedEvent) error {
	if e.Kind != db.ExecutionKindAgentRun {
		return nil
	}
	h := readRunHealth(recOf(json.RawMessage(e.Data))["runHealth"])
	changed := false
	batch = slices.Clone(batch)
	slices.SortStableFunc(batch, func(a, b preparedEvent) int {
		x, _ := a.value.seq()
		y, _ := b.value.seq()
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	})
	for _, p := range batch {
		v := p.value
		seq, _ := v.seq()
		if seq <= h.Sequence {
			continue
		}
		d := v.object("data")
		var s *contract.WorktreeObservation
		switch v.text("type") {
		case string(contract.FleetEventTypeWorktreeObservation):
			_ = json.Unmarshal(v["data"], &s)
			if s != nil && s.Phase != "start" && s.Phase != "turn" {
				s = nil
			}
		case string(contract.FleetEventTypeProcessClosed):
			_ = json.Unmarshal(d["worktreeObservation"], &s)
			if s != nil && s.Phase != "exit" {
				s = nil
			}
		}
		if s == nil {
			previousDraft := h.Draft
			edit, commit := h.workClaims(e, d)
			if !edit && !commit && previousDraft == h.Draft {
				continue
			}
			h.EditClaim, h.CommitClaim = h.EditClaim || edit, h.CommitClaim || commit
		} else {
			if s.Phase == "start" && h.Start != nil {
				continue
			}
			at, ok := jsonAs[int64](v["timestamp"])
			if !ok || at <= 0 {
				at = nowMs()
			}
			if missing := h.observe(s, at); missing != "" && !executionEnds(string(e.State)) {
				if err := raiseRunGap(q, e, "unobserved-"+missing, "Work reported but no "+missing+" observed", "The executor sampled the worktree at the turn boundary."); err != nil {
					return err
				}
			}
		}
		h.Sequence, changed = seq, true
	}
	if !changed {
		return nil
	}
	return q.db().RunHealthPut(q.ctx(), db.RunHealthPutParams{ID: e.ID, Health: jsonBytes(h)})
}

func (h runHealth) emptyExit() bool {
	return h.Work.State == "observed" && h.Start != nil && h.Last != nil && h.Last.Phase == "exit" &&
		observedWorkChange(h.Start, h.Last) == ""
}

func runResultArtifact(name string) bool {
	// Verification artifacts attest to a change. A standalone review or UI
	// regression report is not the work it claims to verify.
	for _, prefix := range []string{"code-review-", "ui-before-", "ui-after-", "ui-regression-"} {
		if strings.HasPrefix(path.Base(name), prefix) {
			return false
		}
	}
	return !diagnosticFile(name)
}

// The native process receipt establishes exit, while this gate establishes
// whether the task worker produced an effect, result, or outstanding handoff.
func qualifyRunWork(q *Request, e rawObject, taskID string) error {
	if e.text("state") != "succeeded" || taskID == "" {
		return nil
	}
	h := readRunHealth(e["runHealth"])
	if h.Start == nil || h.Last == nil || h.Last.Phase != "exit" {
		return nil
	}
	id := e.text("id")
	worker, err := q.db().RunHealthTaskWorker(q.ctx(), id)
	if err != nil || !worker {
		return err
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return err
	}
	req, _ := taskAcceptancePolicy(t)
	if !req.ResultOnly && h.Work.State == "observed" && !h.emptyExit() {
		return nil
	}
	names, err := q.db().RunHealthResultNames(q.ctx(), &id)
	if err != nil || req.ResultOnly && len(names) > 0 || slices.ContainsFunc(names, runResultArtifact) {
		return err
	}
	// A wake or child-result turn of a conversation whose earlier run delivered
	// an unrejected result keeps that delivery.
	if delivered, err := sessionDeliveredRun(q, t, id); err != nil || delivered != "" {
		return err
	}
	waiting, err := q.db().RunHealthQuestionOrDelivery(q.ctx(), db.RunHealthQuestionOrDeliveryParams{TaskID: taskID, ResultOnly: req.ResultOnly})
	if err != nil || waiting {
		return err
	}
	// Delegations and conversations this run or an earlier run of the conversation
	// started that are still working are an outstanding handoff (RunHealthOpenHandoff).
	handoff, err := q.db().RunHealthOpenHandoff(q.ctx(), id)
	if err != nil {
		return err
	}
	if handoff {
		h.Handoff = true
		e["runHealth"] = jsonBytes(h)
		return nil
	}
	if !req.ResultOnly {
		publication, err := q.db().ThreadPublishingResults(q.ctx(), db.ThreadPublishingResultsParams{Ids: []string{id}, Changed: []string{}})
		if err != nil || len(publication) > 0 {
			return err
		}
		// An admitted forge request with an unconfirmed outcome owns the existing
		// recovery path. It would be unsafe to conclude that it delivered nothing.
		pending, err := q.db().LostRunPublishingUnconfirmed(q.ctx(), id)
		if err != nil || pending {
			return err
		}
	}
	if !req.ResultOnly && h.Work.State != "observed" {
		e["state"], e["error"] = jsonBytes("failed"), jsonBytes("Worktree observation unavailable")
		return recordExecutionProblem(q, id, "Worktree observation unavailable")
	}
	h.Work.NothingDelivered = new(true)
	e["runHealth"] = jsonBytes(h)
	e["state"], e["error"] = jsonBytes("failed"), jsonBytes("Nothing delivered")
	return recordExecutionProblem(q, id, nothingDelivered)
}
