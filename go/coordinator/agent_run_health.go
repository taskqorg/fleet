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
	Draft       *workingPaperCheckout         `json:"draft,omitempty"`
}

type workingPaperCheckout struct {
	Cwd    string `json:"cwd"`
	Path   string `json:"path"`
	Branch string `json:"branch"`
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
var gitCommitCommand = regexp.MustCompile(`\bgit(?:[ \t]+-C[ \t]+[^ \t]+)?[ \t]+commit(?:[ \t]|$)`)

var gitCommitReport = regexp.MustCompile(`(?m)^\[([^\r\n\]]+) [0-9a-f]{7,64}\] [^\r\n]+`)

var workingPaperAdd = regexp.MustCompile(`^git worktree add -b ([A-Za-z0-9][A-Za-z0-9_./-]*) (\.egm/[A-Za-z0-9][A-Za-z0-9_-]*) [A-Za-z0-9][A-Za-z0-9_./-]*$`)
var workingPaperCommand = regexp.MustCompile(`^(diff --(?:check|stat)(?: [A-Za-z0-9][A-Za-z0-9_./-]*)?|status (?:-sb|--short)|add(?: [A-Za-z0-9][A-Za-z0-9_./-]*)+|(commit) -m '[A-Za-z0-9_./: ()-]+'|format-patch -1 --stdout > \.egm/[A-Za-z0-9_-]+\.patch)$`)

// ponytail: recognize literal Git chains; other shell syntax keeps the ordinary claim.
func workingPaperChain(commands []string, target string) (commits int, keepsCheckout, ok bool) {
	keepsCheckout = true
	for _, command := range commands {
		args, found := strings.CutPrefix(command, "git -C "+target+" ")
		match := workingPaperCommand.FindStringSubmatch(args)
		if !found || match == nil {
			return 0, false, false
		}
		if match[2] != "" {
			commits++
		}
		keepsCheckout = keepsCheckout && !strings.HasPrefix(args, "format-patch ")
	}
	return commits, commits == 0 && keepsCheckout, true
}

// Scope only native Codex commands whose checkout is established by an earlier
// Git worktree creation. Consume the evidence at the first commit or ambiguity.
func (h *runHealth) workingPaperCommit(e db.Execution, item rawObject, input, output string) bool {
	draft := h.Draft
	h.Draft = nil
	cwd := item.text("cwd")
	exit, exited := jsonAs[int](item["exitCode"])
	if deref(e.ProjectID) != "fleet" || deref(e.Harness) != "codex" || !exited || exit != 0 ||
		item.text("type") != "commandExecution" || item.text("command") != input || !path.IsAbs(cwd) || path.Clean(cwd) != cwd {
		return false
	}
	dispatch := rawObject(recOf(json.RawMessage(e.Data))).object("dispatch")
	managed, _ := jsonAs[bool](dispatch["branch"])
	if deref(e.SessionID) == "" || !managed || dispatch.text("workingDirectory") != "" ||
		!strings.HasSuffix(cwd, "/"+runWorktreeDirectory(e)+"/worktree") {
		return false
	}
	script, found := strings.CutPrefix(input, "/bin/bash -lc ")
	if !found || len(script) < 2 || (script[0] != '\'' && script[0] != '"') || script[len(script)-1] != script[0] {
		return false
	}
	body := script[1 : len(script)-1]
	if strings.ContainsRune(body, rune(script[0])) {
		return false
	}
	commands := strings.Split(body, " && ")
	if add := workingPaperAdd.FindStringSubmatch(commands[0]); add != nil {
		// Creation evidence permits only a read-only follow-up in this command.
		if (len(commands) == 1 || len(commands) == 2 && commands[1] == "git -C "+add[2]+" status -sb") &&
			strings.HasPrefix(output, "Preparing worktree (new branch '"+add[1]+"')\n") &&
			strings.Contains(output, "\nHEAD is now at ") && !gitCommitReport.MatchString(output) {
			h.Draft = &workingPaperCheckout{Cwd: cwd, Path: add[2], Branch: add[1]}
		}
		return false
	}
	if draft == nil || draft.Cwd != cwd {
		return false
	}
	commits, keepsCheckout, known := workingPaperChain(commands, draft.Path)
	if !known {
		return false
	}
	if keepsCheckout {
		h.Draft = draft
		return false
	}
	reports := gitCommitReport.FindAllStringSubmatch(output, 2)
	return commits == 1 && len(reports) == 1 && reports[0][1] == draft.Branch
}

func (h *runHealth) workClaims(e db.Execution, data rawObject) (edit, commit bool) {
	var blocks []gapBlock
	_ = json.Unmarshal(data.object("fleetNormalized")["blocks"], &blocks)
	for _, b := range blocks {
		if b.Kind != "tool" {
			continue
		}
		if b.State != "completed" {
			h.Draft = nil
			continue
		}
		switch b.Name {
		case "fileChange", "file_change":
			edit = edit || deref(e.ProjectID) != "fleet" || !fleetWorkingPaperChanges(e, b.Input)
			if h.Draft != nil && !h.Draft.keepsCheckout(b.Input) {
				h.Draft = nil
			}
		case "Edit", "MultiEdit", "Write", "apply_patch", "write_to_file", "replace_file_content", "multi_replace_file_content":
			edit = true
			h.Draft = nil
		case "commandExecution", "command_execution", "Bash", "bash", "shell", "run_shell_command", "exec_command", "local_shell":
			input, output := outputText(b.Input), outputText(b.Output)
			draftCommit := false
			if len(blocks) == 1 && b.Name == "commandExecution" {
				draftCommit = h.workingPaperCommit(e, data.object("item"), input, output)
			} else {
				h.Draft = nil
			}
			commit = commit || (!draftCommit && gitCommitCommand.MatchString(input) && gitCommitReport.MatchString(output))
		default:
			h.Draft = nil
		}
	}
	return edit, commit
}

type codexFileChange struct {
	Path string `json:"path"`
	Kind struct {
		Type     string          `json:"type"`
		MovePath json.RawMessage `json:"move_path"`
	} `json:"kind"`
}

func (d workingPaperCheckout) keepsCheckout(input json.RawMessage) bool {
	var changes []codexFileChange
	if json.Unmarshal(input, &changes) != nil || len(changes) == 0 {
		return false
	}
	for _, change := range changes {
		relative, inside := strings.CutPrefix(change.Path, path.Join(d.Cwd, d.Path)+"/")
		if !inside || relative == "" || path.Clean(relative) != relative ||
			slices.Contains(strings.Split(relative, "/"), ".git") ||
			relative == ".." || strings.HasPrefix(relative, "../") {
			return false
		}
		switch change.Kind.Type {
		case "add", "delete":
			if len(change.Kind.MovePath) != 0 && string(change.Kind.MovePath) != "null" {
				return false
			}
		case "update":
			if string(change.Kind.MovePath) != "null" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func runWorktreeDirectory(e db.Execution) string {
	session := deref(e.SessionID)
	if key := rawObject(recOf(json.RawMessage(e.Data))).object("dispatch").text("workspaceKey"); key != "" {
		return path.Join(session, "workspaces", contract.WorkspaceDirectory(key))
	}
	return session
}

// Fleet reserves the worktree's .egm directory for ignored working papers.
// A move can affect the sampled worktree at either endpoint.
func fleetWorkingPaperChanges(e db.Execution, input json.RawMessage) bool {
	var changes []codexFileChange
	if json.Unmarshal(input, &changes) != nil || len(changes) == 0 {
		return false
	}
	session := deref(e.SessionID)
	workspace := runWorktreeDirectory(e)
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
			draft := h.Draft
			edit, commit := h.workClaims(e, d)
			if !edit && !commit && draft == h.Draft {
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

// noChangeReport: the run ended with an observed unchanged worktree (runHealth, written by ingestRunHealth) and sent a
// worker report (written by workerDone) with outcome succeeded and a non-blank summary. It is a finished run, not a
// failed one, for every task, and its summary is the written result.
func noChangeReport(e rawObject) bool {
	var r struct {
		Outcome string `json:"outcome"`
		Summary string `json:"summary"`
	}
	lenientDecode(e["report"], &r)
	h := readRunHealth(e["runHealth"])
	return r.Outcome == "succeeded" && strings.TrimSpace(r.Summary) != "" && h.emptyExit() &&
		h.Start.State == "observed" && h.Last.State == "observed"
}

// The conditional report branch requires an unchanged checkout without edits carried into the run.
func otherwiseReportRun(e rawObject) bool {
	if !noChangeReport(e) {
		return false
	}
	h := readRunHealth(e["runHealth"])
	return !h.Handoff && h.Start.ChangedFiles != nil && *h.Start.ChangedFiles == 0 &&
		h.Last.ChangedFiles != nil && *h.Last.ChangedFiles == 0
}

// noChangeResult: the summary of a noChangeReport is all the task has: no result file, no result of an earlier run, no
// handed-off work and no change of its own. judge: one judgement decides about it, never an automatic acceptance. Only a
// task that declares it asks for no change (resultOnly or reportOnlyTask) and has no live check goes without.
func noChangeResult(q *Request, t db.Task, runID string) (noChange, judge bool, err error) {
	if runID == "" {
		return false, false, nil
	}
	e, err := executionRawMaybe(q, runID)
	if err != nil || e == nil || !noChangeReport(e) || readRunHealth(e["runHealth"]).Handoff {
		return false, false, err
	}
	req, policyErr := taskAcceptancePolicy(t)
	check, checkErr := taskLiveCheck(t)
	if policyErr != nil || checkErr != nil {
		return false, false, nil // the task waits for the correction of its policy
	}
	if stored, err := runStoredResult(q, runID, req); err != nil || stored {
		return false, false, err
	}
	if delivered, err := sessionDeliveredRun(q, t, runID); err != nil || delivered != "" {
		return false, false, err
	}
	if own, _, err := taskOwnChange(q, t); err != nil || own != "" {
		return false, false, err
	}
	if otherwisePRDestination(t) {
		return true, check != "" || !reportOnlyTask(t) || !otherwiseReportRun(e), nil
	}
	return true, check != "" || !req.ResultOnly && !reportOnlyTask(t), nil
}

func runStoredResult(q *Request, runID string, req taskCompletionReq) (bool, error) {
	names, err := q.db().RunHealthResultNames(q.ctx(), &runID)
	return req.ResultOnly && len(names) > 0 || slices.ContainsFunc(names, runResultArtifact), err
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
	worker, err := q.db().RunHealthTaskWorker(q.ctx(), db.RunHealthTaskWorkerParams{ID: id})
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
	if stored, err := runStoredResult(q, id, req); err != nil || stored {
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
		// A run without the browser its task needs is blocked on it whether or not its worktree could be observed.
		if missing := runMissingCapability(q, id); missing != "" {
			e["runHealth"] = jsonBytes(h)
			e["missingCapability"] = jsonBytes(missing)
			e["state"], e["error"] = jsonBytes("failed"), jsonBytes(missingCapabilityText(missing))
			return recordExecutionProblem(q, id, missingCapabilityText(missing))
		}
		e["state"], e["error"] = jsonBytes("failed"), jsonBytes("Worktree observation unavailable")
		return recordExecutionProblem(q, id, "Worktree observation unavailable")
	}
	// A run that never had a tool its session needs delivered nothing because it could not, not because it
	// chose not to: end it as blocked on that capability, which automatic recovery does not retry.
	if missing := runMissingCapability(q, id); missing != "" {
		e["runHealth"] = jsonBytes(h)
		e["missingCapability"] = jsonBytes(missing)
		e["state"], e["error"] = jsonBytes("failed"), jsonBytes(missingCapabilityText(missing))
		return recordExecutionProblem(q, id, missingCapabilityText(missing))
	}
	// A run whose site binding stopped being granted while it ran could not finish its live-data work: name that.
	if reason := runSiteAccessBlocked(q, id); reason != "" {
		e["runHealth"] = jsonBytes(h)
		e["state"], e["error"] = jsonBytes("failed"), jsonBytes(siteAccessBlockedText(reason))
		return recordExecutionProblem(q, id, siteAccessBlockedText(reason))
	}
	if noChangeReport(e) {
		return nil
	}
	h.Work.NothingDelivered = new(true)
	e["runHealth"] = jsonBytes(h)
	e["state"], e["error"] = jsonBytes("failed"), jsonBytes("Nothing delivered")
	return recordExecutionProblem(q, id, nothingDelivered)
}

const missingCapabilityBlocker = "missing_capability"

func missingCapabilityText(name string) string { return "blocked: missing capability " + name }

// runMissingCapability names the tool a run's session requires and the run was started without ("" when none):
// a session with a site target needs the browser, which the executor grants only to a profile the project's
// execution settings list. The frozen project snapshot is what the executor decided on.
func runMissingCapability(q *Request, id string) string {
	e, err := executionMaybe(q, id)
	if err != nil || e == nil || e.SessionID == "" {
		return ""
	}
	s, err := sessionMaybe(q, e.SessionID)
	frozen := agentView[siteAccessProject](agentView[projectSnapshot](e.ProjectSnapshot).Settings)
	if err != nil || s == nil {
		return ""
	}
	if firstString(e.SiteTargetID, s.SiteTargetID) == "" {
		var reviewer, access string
		var branch *bool
		if e.Dispatch != nil {
			reviewer, access, branch = e.Dispatch.Reviewer, deref(e.Dispatch.Access), e.Dispatch.Branch
		}
		if reviewSkipsTaskBrowserNeed(firstString(reviewer, s.ReviewChoice), s.Role, firstString(access, s.Access), firstBoolPtr(branch, s.Branch), s.ReviewHead, s.ReviewRecovery != nil) ||
			!taskNeedsBrowser(q, &e.TaskID, ambientSiteAccess(e.ProjectID, frozen.Config)) {
			return ""
		}
	}
	profile, ok := profileOf(e.AgentConfig)
	if !ok {
		return ""
	}
	if frozen.Execution == nil || browserProfileMissing(frozen.Execution.Tools, frozen.Execution.Profiles, profile.ID) {
		return "browser"
	}
	return ""
}
