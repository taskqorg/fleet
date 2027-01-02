package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"fleet/contract"
	"fleet/harnessrelease"
	"fleet/obs"
	"fleet/projectpublisher"
)

// A retained command proves identity and supports cleanup. The broker permit
// is needed only for the first launch and is never written to the journal.
func captureJournalBody(c M, cmd contract.Command) string {
	if !isDesignCaptureJob(cmd) {
		return enc(c)
	}
	payload, ok := c["payload"].(M)
	if !ok {
		return enc(c)
	}
	body := maps.Clone(c)
	privatePayload := maps.Clone(payload)
	delete(privatePayload, "designCapturePermit")
	body["payload"] = privatePayload
	return enc(body)
}

func (e *executor) run(c M) error {
	cid, idErr := cmdID(c, "id")
	execution, executionErr := cmdID(c, "executionId")
	session, sessionErr := workID(c) // its executionId for a host job without a session
	if err := cmp.Or(idErr, executionErr, sessionErr); err != nil {
		// Until all identities are validated this observation has no work scope.
		e.recordUnadmittedCommand(obs.NewDecision(obs.DecisionRefused, obs.ReasonParameters))
		return err
	}
	body := enc(c)
	// The command as its contract type (contract.Command); a payload that does not fit is refused by its kind below.
	var cmd contract.Command
	typedErr := json.Unmarshal([]byte(body), &cmd)
	kind := contract.CommandKind(cmd.Kind())
	if typedErr != nil || cmd.Value() == nil {
		kind = commandKind(body) // a payload that does not fit, or a kind this executor does not know (refused below)
	}
	if typedErr != nil {
		cmd = contract.Command{Raw: json.RawMessage(body)} // receipts and events still read its identities
	}
	if isDesignCaptureJob(cmd) {
		body = captureJournalBody(c, cmd)
	}
	ctx := obs.WithRun(obs.WithRemote(e.baseCtx(), str0(cmd.Traceparent())), commandSpanRun(cmd.Run(), execution))
	_, admission := obs.Start(ctx, "command.admission", obs.KindCheck)
	admission.Set("fleet.command_id", cid)
	if old, ok := e.commandBody(cid, false); ok {
		decision := obs.NewDecision(obs.DecisionOK, obs.ReasonNone)
		if old != body {
			decision = obs.NewDecision(obs.DecisionRefused, obs.ReasonConflict)
		}
		admission.RecordDecision(decision)
		admission.End(nil)
		if old != body {
			return errors.New("command identity conflict")
		}
		return nil
	}
	var pending *pendingReadiness
	if kind == contract.CommandKindReadiness && needsBrowserReadiness(cmd) {
		// Round the derived acceptance cut-off up to the journal's millisecond.
		pending = &pendingReadiness{command: cmd, deadline: time.Now().Add(browserReadinessWait).UnixMilli() + 1}
	}
	var targetID string
	var target *pendingReadiness
	if kind == contract.CommandKindStop {
		targetID, target = e.readinessForExecution(execution)
	}
	e.cleanupMu.Lock()
	acceptErr := e.inTx(func() error {
		var state any
		if pending != nil {
			state = pending.deadline
		}
		if _, err := e.ex.Exec("INSERT INTO commands(id,body,readiness_deadline_ms) VALUES(?,?,?)", cid, body, state); err != nil {
			return err
		}
		if err := e.receipt(cmd, "accepted", ""); err != nil {
			return err
		}
		if target != nil {
			if err := e.settleReadiness(targetID, target, nil, "stopped"); err != nil {
				return err
			}
			return e.finish(cmd, "stopped", "")
		}
		return nil
	})
	e.cleanupMu.Unlock()
	status := 200
	if acceptErr != nil {
		status = 500
	}
	admission.RecordDecision(obs.HTTPDecision(status, acceptErr))
	admission.End(acceptErr)
	if acceptErr != nil {
		return acceptErr
	}
	if pending != nil {
		e.trackReadiness(cid, pending)
		return nil
	}
	if target != nil {
		e.retireReadiness(targetID)
		return nil
	}
	payload := c["payload"]
	switch kind {
	case contract.CommandKindStop:
		if l, ok := e.live[execution]; ok {
			return e.deliverStop(cmd, l)
		}
		if handled, err := e.stopNativeBunStart(cmd, execution, session); handled {
			return err
		}
		if err := e.releaseLaunchWindow(execution, session); err != nil {
			return err
		}
		return e.finish(cmd, e.endedStopStatus(execution), "")
	case contract.CommandKindSteer:
		var sp contract.SteerPayload
		perr := typedErr
		if perr == nil && cmd.Steer.Payload != nil {
			sp = *cmd.Steer.Payload
		}
		sent := false
		if l, ok := e.live[execution]; ok && perr == nil && sp.Text != "" {
			sent = workerSteer(l.worker.sock, cid, sp.Text)
		}
		if sent {
			return nil
		}
		if perr != nil {
			if err := e.event(cmd, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: "invalid steer payload: " + perr.Error()}); err != nil {
				return err
			}
		}
		return e.finish(cmd, "failed", "")
	case contract.CommandKindHostProjectCleanup:
		if cmd.HostProjectCleanup == nil {
			return e.finishReceipt(cmd, "failed", "", nil, nil, "invalid host project cleanup command")
		}
		return e.runHostProjectCleanup(cmd)
	case contract.CommandKindPrepareCheckout:
		if typedErr != nil {
			return e.finishReceipt(cmd, "failed", "", nil, nil, "invalid checkout preparation command")
		}
		return e.runProjectCheckout(cmd)
	case contract.CommandKindLocalUsage:
		if typedErr != nil {
			return e.finishReceipt(cmd, "failed", "", nil, nil, "invalid local usage command")
		}
		return e.runLocalUsage(cmd)
	case contract.CommandKindReadiness:
		data := e.readinessChecks(cmd, payload)
		if err := e.queueReadiness(cmd, data); err != nil {
			return err
		}
		return e.finish(cmd, okStatus(data.Ok), "")
	case contract.CommandKindTeardown:
		data := e.teardownSession(cmd, cid, session)
		reason := str0(data.Reason)
		ok := data.Removed && reason == "" || reason == "bot-retained" || reason == "uncommitted" || reason == "unpushed" || reason == "no-worktree"
		// The teardown command reuses the last execution, whose seq 0.. are taken by its turn: use a fresh seq.
		if err := e.event(cmd, uint64(nowMs()), contract.FleetEventTypeTeardown, data); err != nil {
			return err
		}
		return e.finish(cmd, okStatus(ok), "")
	case contract.CommandKindArtifactCopy, contract.CommandKindArtifactVerify:
		// Long transfers run on the transfer worker, which sends the final receipt; the journal row resumes them.
		b, _ := payload.(M) // open JSON: the transfer job is the payload as received, plus the command and spool
		b = maps.Clone(b)
		if b == nil {
			b = M{}
		}
		b["command"] = M{"id": cid, "executionId": execution}
		b["spool"] = filepath.Join(e.root, "spool")
		k := "verify"
		if kind == contract.CommandKindArtifactCopy {
			k = "copy"
		}
		if err := enqueue(e.db, cid, k, b); err != nil {
			return err
		}
		_, err := e.db.Exec("UPDATE commands SET terminal=1 WHERE id=?", cid)
		return err
	case contract.CommandKindAccountInspect:
		return e.accountInspect(cmd)
	case contract.CommandKindConnectionRemove:
		if typedErr != nil || cmd.ConnectionRemove.Payload == nil || !removeConnection(connectionsDir(), cmd.ConnectionRemove.Payload.Connection) {
			return e.finish(cmd, "failed", "")
		}
		return e.finish(cmd, "completed", "")
	case contract.CommandKindPublishing:
		return e.runPublishingCommand(cmd, execution, cid)
	case contract.CommandKindScript:
		return e.script(cmd, execution, session)
	case contract.CommandKindStart, contract.CommandKindInput:
		p, _ := payload.(M) // open JSON: the harness adapters still read the start payload as a map
		if e.selectsNativeBun(cmd) {
			return e.prepareNativeBun(nativeBunStart{c, execution, session}, e.provisionNativeBun)
		}
		return e.start(cmd, cid, execution, session, p, "")
	}
	return e.finish(cmd, "failed", "")
}

func (e *executor) start(c contract.Command, cid, execution, session string, p M, bunDir string) error {
	// A session with a recorded launch is running, or its process from before a restart is not confirmed gone.
	var busy string
	err := e.db.QueryRow("SELECT execution FROM launches WHERE session=? LIMIT 1", session).Scan(&busy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if busy != "" {
		reason := "session busy: execution " + busy + " is live, or its process from before an executor restart is not confirmed gone"
		if _, live := e.live[busy]; !live {
			reason += "; a stop for execution " + busy + " accepts the uncertainty and releases the session"
		}
		if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: reason}); err != nil {
			return err
		}
		return e.finish(c, "failed", "")
	}
	sp, err := startPayload(c)
	if err != nil {
		if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: "invalid start payload: " + err.Error()}); err != nil {
			return err
		}
		return e.finish(c, "failed", "")
	}
	cfg, hasCfg := p["agentConfig"] // the profile as received: evidence and hashes keep its bytes
	var profile contract.Profile
	if hasCfg {
		if profile, err = contract.ParseProfile([]byte(enc(cfg))); err == nil && profile.ModelClass != nil {
			err = errors.New("model class was not resolved by the coordinator")
		}
		if err != nil {
			// The run fails with the validation message as its problem, never as an unreported end.
			if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: "invalid profile: " + err.Error()}); err != nil {
				return err
			}
			return e.finish(c, "failed", "")
		}
	}
	name := harnessName(sp)
	if hv, has := p["harness"]; has && hv == nil || p == nil && harnessNull(c) {
		name = "invalid"
	}
	key := str0(sp.WorkspaceKey)
	dir := e.commandDir(session, key)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if !e.insideDirs(dir) {
		return e.finish(c, "failed", "")
	}
	if err := os.WriteFile(filepath.Join(dir, ".fleet-instructions.tmp"), []byte(str0(sp.Instructions)), 0o644); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(dir, ".fleet-instructions.tmp"), filepath.Join(dir, "AGENTS.md")); err != nil {
		return err
	}
	// The coordinator owns the native id per harness:account continuation; no id means a new native session.
	native := str0(sp.NativeSessionId)
	if sp.NativeSessionId != nil && !safeNativeID(native) {
		if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: "invalid native session id"}); err != nil {
			return err
		}
		return e.finish(c, "failed", "")
	}
	// failSeq: the first event seq a failure may use; the setup event takes 1, so a failure after it uses 2 (two events
	// with one id are a conflict the coordinator refuses, and the failure reason was lost that way).
	failSeq := uint64(1)
	fail := func(seq uint64, reason string) error {
		seq = max(seq, failSeq)
		if err := e.event(c, seq, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: reason}); err != nil {
			return err
		}
		return e.finish(c, "failed", native)
	}
	var evidence M
	selectedMCP := M{}
	if hasCfg {
		ev, selected, err := profilePrepareParsed(profile, cfg, str0(sp.Account), p["skills"])
		if err != nil {
			return fail(1, err.Error())
		}
		evidence = ev
		selectedMCP = selected
	}
	h := Harnesses[name]
	if h == nil {
		return fail(1, "unknown harness")
	}
	attachTurn(p, filepath.Join(dir, "input"), name) // the same folder as FLEET_INPUT_DIR below
	cmd, nativeInput, err := h.Command(dir, native, p)
	if err != nil {
		return fail(1, err.Error())
	}
	codexNoNativeTools := name == "codex" && profile.Tools != nil && len(profile.Tools) == 0
	if codexNoNativeTools {
		p["gitNetwork"] = false
		// Codex 0.180 exposes local image reads separately from the shell features.
		cmd.Args = append(cmd.Args, "--disable", "view_image")
	}
	fleetTools := profile.FleetTools == nil || *profile.FleetTools
	fleetDesigner := contract.IsFleetDesigner(str0(sp.ProjectId), profile.Id)
	collaboration := profile.CollaborationTools == nil || *profile.CollaborationTools
	if name == "codex" && (!collaboration || codexNoNativeTools) {
		cmd.Args = append(cmd.Args, "--disable", "multi_agent", "--disable", "multi_agent_v2")
	}
	project, err := projectContext(sp.Project)
	if err != nil {
		return fail(1, err.Error())
	}
	project = gitReadsFor(project, str0(sp.ProjectId), execution)
	if bunDir != "" {
		applyNativeToolPath(cmd, bunDir)
	}
	wantOrigin, err := startCheckoutOrigin(sp, project)
	if err != nil {
		return fail(1, err.Error())
	}
	explicitCheckout := sp.WorkingDirectory != nil && *sp.WorkingDirectory != ""
	repo, hasRepo := repoPath(sp.WorkingDirectory, project, e.host)
	antigravityConfig := cfg
	if !hasCfg {
		antigravityConfig = p
	}
	privateGit := name == "antigravity" && !jIsTrue(p, "readOnly") &&
		jAt(antigravityConfig, "settings", "mode") == "accept-edits" && jIsTrue(antigravityConfig, "settings", "sandbox")
	checkoutTop := ""
	gitCheckout := ""
	// A conversation that only reads may go on with the local copy when origin does not answer; it is told which.
	var localCopy *string
	staleNotice := ""
	if agentConfig, _ := json.Marshal(sp.AgentConfig); (sp.ReadOnly != nil && *sp.ReadOnly) || contract.RunsWithoutCheckout(name, agentConfig) {
		localCopy = &staleNotice
	}
	var w, top string
	var created, hasW bool
	if sp.ReviewBundle == nil {
		w, top, created, hasW, err = worktreeWithCheckoutOrigin(dir, workspaceSession(session, key), repo, hasRepo, projectRootsFor(project, e.host), e.forbidden(), project, e.host, explicitCheckout, sp.Branch != nil && !*sp.Branch, privateGit, wantOrigin, localCopy)
		if err != nil {
			return fail(1, err.Error())
		}
	}
	if sp.ReviewBundle == nil && !hasW && project.Worktree != nil && project.Worktree.StartFromOrigin != nil && *project.Worktree.StartFromOrigin &&
		project.Worktree.BaseRef != nil && strings.HasPrefix(*project.Worktree.BaseRef, "origin/") {
		return fail(1, "start-fresh-checkout-unavailable: no verified Git worktree for requested base "+*project.Worktree.BaseRef)
	}
	if hasW {
		checkoutTop = top
		gitCheckout = top
		if privateGitPathExists(dir) {
			if err := verifyPrivateGitSource(w, top); err != nil {
				return fail(1, err.Error())
			}
			gitCheckout, err = privateWorktreeGit(w)
			if err != nil {
				return fail(1, err.Error())
			}
		}
		if created && project.Scripts != nil && project.Scripts.Setup != nil && str0(sp.Setup) != "skip" {
			r := projectScript("setup", *project.Scripts.Setup, top, w, session)
			failSeq = 2
			if err := e.event(c, 1, contract.FleetEventTypeSetup, r); err != nil {
				return err
			}
			if !r.Ok {
				return fail(2, "setup-failed")
			}
			if wantOrigin != nil {
				// Setup can change Git metadata in the workspace. Check its ownership before
				// reading origin again, using the kind of checkout verified before setup.
				if gitCheckout != top {
					if err := verifyPrivateGitSource(w, top); err != nil {
						return fail(2, err.Error())
					}
					if _, err := privateWorktreeGit(w); err != nil {
						return fail(2, err.Error())
					}
				} else if !ownsTeardownWorktree(top, w) {
					return fail(2, "worktree after setup belongs to a different Git checkout")
				}
				if err := verifyCheckoutOrigin(w, *wantOrigin); err != nil {
					return fail(2, "worktree after setup: "+err.Error())
				}
			}
		}
		cmd.Dir = w
	}
	work := dir
	outputRoot := dir
	if hasW {
		work, outputRoot = w, w
	}
	if sp.ReviewBundle != nil {
		work, err = e.prepareRecoveryReview(dir, execution, sp, project)
		if err != nil {
			return fail(1, err.Error())
		}
		cmd.Dir, gitCheckout = work, work
	}
	if privateGit && hasW {
		if err := addAntigravityGitWorkspace(cmd, work); err != nil {
			return fail(1, "could not verify the Antigravity worktree's Git directory")
		}
	}
	// Output collected when the run ends, and the folder artifact_get downloads into.
	outputDir, inputDir := filepath.Join(outputRoot, "output"), filepath.Join(dir, "input")
	handedOff := false
	if projectPersonal(sp.Project) {
		var created os.FileInfo
		if os.Mkdir(outputDir, 0o755) == nil {
			created, _ = os.Lstat(outputDir)
		}
		defer func() {
			if !handedOff {
				e.cleanPreparationOutput(c, dir, outputDir, created)
			}
		}()
	} else {
		os.MkdirAll(outputDir, 0o755)
	}
	os.MkdirAll(inputDir, 0o755)
	setEnvKV(cmd, "FLEET_OUTPUT_DIR="+outputDir, "FLEET_INPUT_DIR="+inputDir)
	if err := e.stageArtifactInputs(sp.Inputs, inputDir, execution, nil); err != nil {
		return fail(1, err.Error())
	}
	resolved, err := resolveStartAttemptContext(project, sp.ContextSourceBindings, e.host, e.forbidden(), inputDir)
	sourceGap := ""
	if err != nil {
		// A source is read from a host checkout. A run without one of its own starts all the same, and is told.
		agentConfig, _ := json.Marshal(sp.AgentConfig)
		if !contract.RunsWithoutCheckout(name, agentConfig) {
			return fail(1, err.Error())
		}
		resolved, sourceGap = attemptContext{Sources: []any{}}, "\nThe project's shared instruction sources could not be read on this host, so this run has none of them: "+err.Error()
	}
	if name == "claude" {
		resolved.Runtime = claudeLaunchInstructions(cmd, inputDir, outputDir)
	} else if name == "antigravity" {
		resolved.Runtime = antigravityLaunchInstructions(p)
	}
	resolved.Runtime += sourceGap
	if staleNotice != "" {
		resolved.Runtime += "\n" + staleNotice
	}
	if (hasW || sp.ReviewBundle != nil) && exactHeadReview(sp, project) {
		base := "main" // a recovery review compares with Fleet main, which its checkout fetched
		if hasW {
			_, boundRepo := hostEnvironmentForCheckout(project, e.host, top, explicitCheckout)
			base = reviewBaseBranch(project, boundRepo)
		}
		if name == "claude" {
			if hasW && projectStaleBaseDays(project) <= 0 { // otherwise the stale-base check has just fetched it
				if err := fetchOriginBranch(top, project, base); err != nil {
					return fail(1, fetchRefusal("review-change-unavailable", err))
				}
			}
			change, err := stageReviewChange(work, inputDir, base, *project.Worktree.BaseRef)
			if err != nil {
				return fail(1, err.Error())
			}
			resolved.Runtime += change
		}
		resolved.Runtime += e.stageEarlierReviews(sp.EarlierReviews, work, inputDir, execution, base, *project.Worktree.BaseRef)
	}
	p, evidence = prepareInstructions(name, p, str0(sp.Instructions), resolved, evidence)
	if bunDir != "" {
		evidence["nativeTools"] = M{"bun": M{"version": harnessrelease.NativeBunVersion, "hostId": e.host}}
	}
	if staleNotice != "" { // the conversation page shows this block
		evidence["fleetNormalized"] = M{"blocks": []any{contract.TranscriptText{Kind: "text", Role: "agent", Markdown: staleNotice}}}
	}
	if err := e.event(c, 0, contract.FleetEventTypePreparation, evidence); err != nil {
		return err
	}
	checkoutRef := checkoutTop
	if checkoutRef == "" {
		checkoutRef = str0(sp.WorkingDirectory)
	}
	var gitAccess []string
	if sp.Project != nil {
		// Bind git credentials to the actual checkout directory when present, else the primary repo.
		_, repo := hostEnvironmentForCheckout(project, e.host, checkoutRef, explicitCheckout)
		if repo != nil && str0(repo.Connection) == contract.FleetGitConnection {
			repo = nil // Fleet's read token is the executor's alone: the agent keeps the host's own access
		}
		access, err := gitEnv(project, repo, connectionsDir())
		if err != nil {
			return fail(1, err.Error())
		}
		gitAccess = access
		gitApply(cmd, access)
	}
	requirements := contract.ProjectExecution{}
	if r := projectRequirements(project, profile.Id); r != nil {
		requirements = *r
	}
	var browserCfg M
	var browserAccess *browserAuthority
	for _, tool := range requirements.Tools {
		var err error
		if tool == "browser" {
			browserCfg, browserAccess, err = e.prepareExecutionBrowser(p, execution, commandHome(cmd), siteAccessDeclared(browserProject(p), project.AgentSiteAccess))
			if err != nil {
				return fail(1, "coding-tool-unready: browser ("+err.Error()+")")
			}
		} else {
			err = codingTool(tool, commandHome(cmd))
		}
		if err != nil {
			return fail(1, "coding-tool-unready: "+tool+": "+err.Error())
		}
	}
	observed := e.observeHarness(cmd, name)
	servers := mcpAtRoot(selectedMCP, work)
	codeReadRoots := []string{work, inputDir}
	captureDir, launched := "", false
	defer func() {
		if captureDir != "" && !launched {
			_ = os.Remove(captureDir)
			_ = os.Remove(filepath.Dir(captureDir))
		}
	}()
	if browserCfg != nil {
		dir := browserCaptureDir(e.root, execution)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fail(1, "browser capture directory: "+err.Error())
		}
		captureDir = dir
		browserCfg["captureDir"] = captureDir
		writable := hasW && (sp.ReadOnly == nil || !*sp.ReadOnly)
		privateScenes := writable && fleetDesigner && sp.Branch != nil && !*sp.Branch
		fixtureBrowser := writable && browserProject(p) == "fleet" && runtime.GOOS == "linux" && hasPostgreSQLFixtureTools()
		if privateScenes || fixtureBrowser {
			if browserAccess == nil {
				node, err := managedBrowserRuntime(browserCfg)
				if err != nil {
					return fail(1, "managed preview browser: "+err.Error())
				}
				browserAccess = &browserAuthority{Config: browserCfg, Node: node}
			}
		}
		if fixtureBrowser {
			origin := "https://fixture-" + execution + ".invalid"
			socket := filepath.Join(runTempDir(e.root, execution), "fixture.sock")
			browserCfg["fixtureOrigin"], browserCfg["fixtureSocket"] = origin, socket
			setEnvKV(cmd, "FLEET_BROWSER_FIXTURE_ORIGIN="+origin)
			setEnvKV(cmd, "FLEET_BROWSER_FIXTURE_SOCKET="+socket)
		}
		if privateScenes {
			browserCfg["privateScenes"] = true
			scope := browserSceneScope{Checkout: work, Execution: execution}
			browserAccess.Scene = &scope
			setEnvKV(cmd, "FLEET_SCENE_DIR="+scope.directory())
		}
		codeReadRoots = append(codeReadRoots, captureDir)
		servers["project-browser"] = projectBrowserServer(browserCfg, browserAccess != nil)
	}
	if env := requirements.Environment; env != nil {
		if !hasW {
			return fail(1, "project-env-unready: no worktree")
		}
		servers["project-env"] = projectEnvServer(str0(sp.ProjectId), env, workspaceSession(session, key), w)
	}
	if requirements.Forge != nil && *requirements.Forge {
		_, repo := hostEnvironmentForCheckout(project, e.host, checkoutRef, explicitCheckout)
		if repo == nil {
			repo = &contract.ProjectRepo{}
		}
		ref, refOK := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
		if reason := publishingReadiness(context.WithoutCancel(e.baseCtx()), str0(repo.Remote), str0(repo.Forge), str0(repo.Host)); reason != "" {
			if reason == "forge-actor-auth-unready" {
				reason += ": no working " + ref.Provider + " login for " + ref.Host + " on " + e.host
			}
			return fail(1, reason)
		}
		store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
		branch := checkoutBranch(work)
		if hasW && branch == "" {
			// The session's own checkout, not the host: a host cause here would close the host for every other run.
			return fail(1, "session checkout is on no branch")
		}
		if branch == "" || !refOK || !forgeRepoGrantedRef(ref) || (!projectpublisher.Required(ref) && !filepath.IsAbs(store)) {
			return fail(1, "project-forge-unready")
		}
		prefix, mergeMethod, branchUpdate := "fleet", "squash", "rebase"
		var autoMerge bool
		var staleDays *int64
		var authorName, authorEmail string
		if project.Worktree != nil && str0(project.Worktree.BranchPrefix) != "" {
			prefix = str0(project.Worktree.BranchPrefix)
		}
		if in := project.Integration; in != nil {
			if m := str0(in.MergeMethod); m != "" {
				mergeMethod = m
			}
			if in.AutoMerge != nil {
				autoMerge = *in.AutoMerge
			}
			if in.StaleBaseDays != nil {
				staleDays = in.StaleBaseDays
			}
			if m := str0(in.BranchUpdateMethod); m != "" {
				branchUpdate = m
			}
		}
		if id := project.Identity; id != nil {
			authorName = str0(id.Name)
			authorEmail = str0(id.Email)
		}
		base := str0(repo.DefaultBranch)
		if base == "" {
			base = "main"
		}
		if autoMerge {
			if p := observeForgeMergeContext(context.Background(), str0(sp.ProjectId), *repo, e.host); p.CanMerge != nil && !*p.CanMerge {
				check := forgeMergeReadinessCheck(*repo, p)
				data := contract.Readiness{HostId: e.host, Ok: false, Checks: []contract.ReadinessCheck{check}}
				if err := e.event(c, failSeq, contract.FleetEventTypeReadiness, data); err != nil {
					return err
				}
				return fail(failSeq+1, str0(check.Reason))
			}
		}
		branchSession := session
		if projectpublisher.Required(ref) {
			branchSession = workspaceSession(session, key)
		}
		context := forgeContext{
			Repositories:       os.Getenv("FLEET_FORGE_REPOSITORIES"),
			CredentialHome:     os.Getenv("HOME"),
			Provider:           ref.Provider,
			Host:               ref.Host,
			Repo:               ref.Slug,
			Remote:             str0(repo.Remote),
			Connection:         str0(repo.Connection),
			ConnectionsDir:     connectionsDir(),
			Base:               base,
			Branch:             branch,
			SessionBranch:      contract.SessionBranch(project, branchSession),
			Prefix:             prefix,
			AutoMerge:          autoMerge,
			MergeMethod:        mergeMethod,
			StaleBaseDays:      staleDays,
			BranchUpdateMethod: branchUpdate,
			AuthorName:         authorName,
			AuthorEmail:        authorEmail,
			Workdir:            work,
			Home:               commandHome(cmd),
			Store:              store,
			GlabStore:          resolveGlabStore(store),
			HostId:             e.host,
			CommandId:          cid,
			ExecutionId:        execution,
			ProjectId:          str0(sp.ProjectId),
			RepoId:             str0(repo.Id),
			Journal:            filepath.Join(e.root, "journal.sqlite"),
			ReadOnly:           sp.ReadOnly != nil && *sp.ReadOnly,
			ReportPublishing:   true,
		}
		servers["project-publishing"] = M{"command": exe(), "args": []any{"mcp", "project-publishing", enc(context)}, "tools": []any{"capabilities", "publish_draft", "status", "ci_logs", "rerun_failed", "ci_recovery", "record_code_review", "mark_ready", "request_merge", "cancel_merge_request", "close_pr", "close_mr", "fleet_branches_cleanup"}}
		servers["project-forge"] = M{"command": exe(), "args": []any{"mcp", "project-forge", enc(context)}, "tools": []any{"publish_draft", "delivery", "ci_logs"}}
		if projectpublisher.Required(ref) && e.host != projectpublisher.Executor {
			// The native call covers packing, stored artifact upload and journaled relay readback.
			for _, server := range []string{"project-publishing", "project-forge"} {
				servers[server].(M)["toolTimeoutSec"] = 360
			}
		}
	}
	fleetMCP := []any{}
	var codeFleetTools *codeFleet
	if fleetTools {
		var projectID any
		if sp.ProjectId != nil {
			projectID = *sp.ProjectId
		}
		context := M{"hostId": e.host, "commandId": cid, "executionId": execution, "projectId": projectID, "workdir": work, "tempDir": runTempDir(e.root, execution), "captureDir": browserCaptureDir(e.root, execution), "inputDir": inputDir, "spool": filepath.Join(e.root, "spool"), "operations": p["fleetOperations"]}
		if fleetDesigner {
			context["fleetDesigner"] = true
		}
		if sp.HideQueueList != nil && *sp.HideQueueList {
			context["hideQueueList"] = true
		}
		if sp.HideSessionHandoffs != nil && *sp.HideSessionHandoffs {
			context["hideSessionHandoffs"] = true
		}
		_, repo := hostEnvironmentForCheckout(project, e.host, checkoutRef, explicitCheckout)
		if review := e.reviewRunFor(name, sp, project, repo); review != nil {
			context["review"] = review
		}
		journal := filepath.Join(e.root, "journal.sqlite")
		if err := os.MkdirAll(filepath.Join(e.root, "runs"), 0o700); err != nil {
			return err
		}
		server, err := delegationServer(context, journal, fleetContextFile(e.root, execution))
		if err != nil {
			return fail(1, "fleet MCP context: "+err.Error())
		}
		codeFleetTools = &codeFleet{journal, context}
		fleetMCP = jArr(server, "tools")
		servers["fleet"] = server
	}
	observed["fleetTools"], observed["collaborationTools"] = fleetTools, collaboration
	observed["cwd"], observed["worktree"], observed["platform"] = work, work != dir, platform()
	// Granted connections: one `<executor> mcp connection` server each, calling fleet-gateway with this run's token. The
	// token and gateway URL reach the servers through the private run file below, never the harness environment or argv.
	var connectionTools []string
	runFile := ""
	defer func() {
		if runFile != "" && !launched {
			os.Remove(runFile) // K2-6: a launch that failed never needs its run token
		}
		if !launched {
			os.Remove(codeSpecFile(e.root, execution))     // nor its code server spec
			os.Remove(fleetContextFile(e.root, execution)) // nor its Fleet server context
		}
	}()
	granted := sp.Connections
	if len(granted) > 0 {
		gateway := os.Getenv("FLEET_GATEWAY_URL")
		if gateway == "" || sp.RunToken == nil {
			return fail(1, "connections granted but FLEET_GATEWAY_URL or the run token is missing")
		}
		// The run token, gateway URL and Access file path reach only the connection servers, through a private run file
		// in the executor's data directory; the harness environment never carries them. The work and input folders are
		// the base of relative upload paths and the parent of downloaded attachments (fleet-connections.md §9).
		if strings.ContainsAny(work+inputDir+gateway+str0(sp.RunToken)+accessFile(), "\n\r") {
			return fail(1, "a run file value holds a line break") // it would add a key line of its own
		}
		lines := "FLEET_RUN_TOKEN=" + str0(sp.RunToken) + "\nFLEET_GATEWAY_URL=" + gateway + "\nFLEET_WORK_DIR=" + work + "\nFLEET_INPUT_DIR=" + inputDir + "\n"
		if f := accessFile(); f != "" && isFile(f) {
			lines += "FLEET_CF_ACCESS_FILE=" + f + "\n"
		}
		lines += uploadDenyLines(e.root)
		dir := filepath.Join(e.root, "runs")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		runFile = filepath.Join(dir, execution+".env")
		if err := os.WriteFile(runFile, []byte(lines), 0o600); err != nil {
			return err
		}
	}
	gatewayConns := map[string]bool{}
	codeMode := ""
	if profile.CodeMode != nil {
		codeMode = string(*profile.CodeMode)
	}
	var bridged []any // the granted connections with the tools their direct servers expose, for code mode
	for _, raw := range granted {
		// A grant names its connection and tools; the rest of the spec reaches the connection server as sent.
		spec := decRaw(raw) // decoded once: the checked name and tools are those of the spec forwarded
		grant := typed[struct {
			Name  string `json:"name"`
			Tools []any  `json:"tools"`
		}](spec)
		conn := grant.Name
		if conn == "" || !onlyBytes(conn, func(b byte) bool { return b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-' }) {
			continue
		}
		tools, specs := []any{}, []any{}
		for _, t := range grant.Tools {
			if n := typed[struct {
				Name string `json:"name"`
			}](t).Name; n != "" && onlyBytes(n, func(b byte) bool { return alnum(b) || b == '_' }) {
				tools, specs = append(tools, n), append(specs, jClone(t))
				connectionTools = append(connectionTools, "mcp__"+conn+"__"+n)
			}
		}
		if codeMode != "" {
			specMap, _ := spec.(M)
			b := maps.Clone(specMap)
			if b == nil {
				b = M{}
			}
			b["tools"] = specs
			bridged = append(bridged, b)
		}
		if _, taken := servers[conn]; taken {
			return fail(1, "MCP server name collides with a granted connection")
		}
		servers[conn] = M{"command": exe(), "args": []any{"mcp", "connection", conn, enc(spec), runFile}, "tools": tools, "env": []any{"HOME"}}
		gatewayConns[conn] = true
	}
	// Code mode (docs/designs/fleet-code-mode.md): one `code` server bridges the fleet server and the connection servers.
	// gitNetwork: Codex's sandbox network on and the checkout's common .git writable; code mode's sh gets the same.
	var gitRoots []any
	if name == "codex" && sp.GitNetwork != nil && *sp.GitNetwork && checkoutTop != "" {
		if gitRoots, err = nativeGitRoots(gitCheckout, work); err != nil {
			return fail(1, err.Error())
		}
	}
	if codeMode != "" {
		readOnly := sp.ReadOnly != nil && *sp.ReadOnly
		writable := gitRoots
		if name == "codex" && !readOnly { // Code Mode's sandboxed sh writes the project cache, as Codex's own sandbox does
			cache, err := projectCacheRoot(e.root, str0(sp.ProjectId))
			if err != nil {
				return fail(1, "project cache: "+err.Error())
			}
			writable = append([]any{cache}, gitRoots...)
		}
		auth := codeAuthorityFor(name, cfg, work, codeReadRoots, writable, sp.GitNetwork != nil && *sp.GitNetwork, readOnly, e.root)
		auth.env = M{"FLEET_INPUT_DIR": inputDir, "FLEET_OUTPUT_DIR": outputDir}
		if bunDir != "" && auth.shell != nil {
			auth.shell["toolDir"] = bunDir
			if jAt(auth.shell, "sandbox") == true {
				auth.shell["read"] = append(jArr(auth.shell, "read"), bunDir)
			}
		}
		if sp.Project != nil {
			auth.gitEnv = anyStrings(gitAccess)
		}
		// The worktree's Git directories stay readable to a sandboxed sh that hides the data directory. They come from the
		// checkout the executor made, now, never from .git files the sandboxed commands can rewrite.
		if jAt(auth.shell, "sandbox") == true && checkoutTop != "" {
			roots := gitRoots
			if roots == nil {
				roots, _ = nativeGitRoots(gitCheckout, work) // on a failure no extra read: sh lacks Git, nothing more
			}
			auth.shell["read"] = append(jArr(auth.shell, "read"), roots...)
		}
		if jAt(auth.shell, "sandbox") == true {
			auth.shell["pinned"] = true
			workRoot, err := canon(work)
			if err != nil {
				return fail(1, "code-mode work root: "+err.Error())
			}
			for _, key := range []string{"read", "write", "hide"} {
				var paths []any
				for _, path := range jArr(auth.shell, key) {
					s, _ := str(path) // the roots above are strings
					c, err := canon(s)
					if err != nil {
						return fail(1, "code-mode shell root: "+err.Error())
					}
					// The work root already covers its children. Avoid a separate bind of a movable descendant.
					if key == "read" && c != workRoot && under(c, workRoot) {
						continue
					}
					paths = append(paths, c)
				}
				auth.shell[key] = paths
			}
		}
		if err := addCodeServer(servers, codeMode, codeFleetTools, bridged, runFile, codeSpecFile(e.root, execution), work, auth); err != nil {
			return fail(1, err.Error())
		}
		observed["codeMode"], observed["codeTools"] = codeMode, jAt(servers, "code", "tools")
		if codeMode == "only" {
			connectionTools, fleetMCP = nil, []any{} // the fleet server is gone; its tools are reached through code
		}
	}
	if name == "codex" && (codeMode == "only" || codexNoNativeTools) {
		// In operations-only runs the read-only native sandbox also fences apply_patch.
		cmd.Args = append(cmd.Args, "--disable", "shell_tool", "--disable", "unified_exec")
	}
	// Codex: the fleet server's tools; other harnesses: the launch's servers without the connection servers.
	if name == "codex" {
		observed["fleetMcpTools"] = fleetMCP
	} else {
		var direct []string
		for _, k := range sortedKeys(servers) {
			if !gatewayConns[k] {
				direct = append(direct, k)
			}
		}
		observed["fleetMcpTools"] = anyStrings(direct)
	}
	// Built-in web for pipeline agent steps: off unless the step's run sets webRoute builtin.
	if name == "codex" && (sp.WebRoute != nil || codexNoNativeTools) {
		if !codexNoNativeTools && str0(sp.WebRoute) == "builtin" {
			cmd.Args = append(cmd.Args, "-c", `web_search="live"`)
		} else {
			cmd.Args = append(cmd.Args, "-c", `web_search="disabled"`)
		}
	}
	extra := connectionTools
	if name == "claude" {
		if str0(sp.WebRoute) == "builtin" {
			extra = append(extra, "WebSearch", "WebFetch")
		}
		if len(sp.Skills) > 0 {
			extra = append(extra, "Skill")
		}
	}
	root := work
	if err := e.launch(execution, cid, session); err != nil {
		return err
	}
	const harnessLaunchSeq = 3
	spec := workerSpec{
		Kind:         "harness",
		Execution:    execution,
		CommandId:    cid,
		Session:      session,
		DataDir:      e.root,
		Dir:          dir,
		ProjectID:    str0(sp.ProjectId),
		Work:         work,
		Root:         root,
		InputDir:     inputDir,
		Harness:      name,
		ACP:          contract.IsACPHarness(name),
		Native:       native,
		NativeInput:  string(nativeInput),
		CmdPath:      cmd.Path,
		CmdArgs:      cmd.Args,
		CmdEnv:       cmd.Env,
		CmdDir:       cmd.Dir,
		Profile:      p,
		Servers:      servers,
		Extra:        extra,
		GitRoots:     gitRoots,
		GatewayConns: gatewayConns,
		UseMCP:       len(servers) > 0,
		InitialSeq:   harnessLaunchSeq,
		ObserveSpawn: sp.ObserveNativeSpawn != nil && *sp.ObserveNativeSpawn,
	}
	handedOff = true // The worker may start even when its reply does not arrive.
	l, err := e.spawnWorker(c, spec, browserAccess)
	if err != nil {
		removeWorkerDir(e.root, execution)
		e.release(execution)
		if errors.Is(err, errWorkerStartUnknown) {
			captureDir = "" // Keep staging for a worker that may still start.
			return e.finish(c, "unknown", native)
		}
		var spawnErr *nativeSpawnError
		if sp.ObserveNativeSpawn != nil && errors.As(err, &spawnErr) {
			if err := e.event(c, failSeq, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: spawnErr.reason}); err != nil {
				return err
			}
			return e.finishWithSpawn(c, "failed", native, spawnErr.spawn)
		}
		return fail(1, err.Error())
	}
	e.live[execution], launched = l, true
	if l.worker.noStartReply {
		return nil
	}
	if err := e.event(c, harnessLaunchSeq, contract.FleetEventTypeHarness, observed); err != nil {
		return err
	}
	return e.receiptWithSpawn(c, "started", native, l.nativeSpawn)
}

// projectCacheEnv: the tool caches every writable harness turn keeps in its project cache root, by variable and
// folder. HOME stays the account home (it holds the agent's login), so a tool that falls back to $HOME/.cache would
// fill it (121 GB of go-build on 2026-12-21, T-FLT-1232). pnpm reads its store from npm_config_store_dir (pnpm 9) and
// pnpm_config_store_dir (pnpm 10); PNPM_STORE_DIR names the same folder for scripts.
var projectCacheEnv = [][2]string{
	{"GOCACHE", "build"}, {"GOMODCACHE", "modules"}, {"GOPATH", "path"}, // go install and tools that read GOPATH, not $HOME/go
	{"XDG_CACHE_HOME", "xdg"}, {"npm_config_cache", "npm"},
	{"PNPM_STORE_DIR", "pnpm-store"}, {"npm_config_store_dir", "pnpm-store"}, {"pnpm_config_store_dir", "pnpm-store"},
	{"PLAYWRIGHT_BROWSERS_PATH", "playwright"},
}

// projectCacheVars: the names of projectCacheEnv, for the environments that pass them on (MCP children, Code Mode sh).
func projectCacheVars() []string {
	out := make([]string, 0, len(projectCacheEnv))
	for _, kv := range projectCacheEnv {
		out = append(out, kv[0])
	}
	return out
}

// projectCacheRoot makes <root>/go-cache/<sha256(project)>, the host cache root of one project, and checks that it and
// its parent are real private folders of the executor user.
func projectCacheRoot(root, project string) (string, error) {
	root, err := canon(root)
	if err != nil {
		return "", err
	}
	parent := filepath.Join(root, "go-cache")
	sum := sha256.Sum256([]byte(project))
	cache := filepath.Join(parent, hex.EncodeToString(sum[:]))
	for _, path := range []string{parent, cache} {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		st, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !st.IsDir() || st.Mode().Perm() != 0o700 || owner(st) != os.Geteuid() {
			return "", errors.New("Go cache must be a real private directory owned by the executor user")
		}
	}
	return cache, nil
}

// goCacheLaunchProfile gives writable turns of every harness (Codex, Claude, ACP) the host project cache root: each
// projectCacheEnv variable points into it, and it is the first writable root (Codex's sandbox; Claude and
// Antigravity --add-dir).
func goCacheLaunchProfile(cmd *exec.Cmd, root, project string, p M, gitRoots []any) (M, error) {
	if jIsTrue(p, "readOnly") {
		return p, nil
	}
	cache, err := projectCacheRoot(root, project)
	if err != nil {
		return nil, err
	}
	for _, kv := range projectCacheEnv {
		setEnv(cmd, kv[0], filepath.Join(cache, kv[1]))
	}
	for _, r := range jStrings(gitRoots) {
		for _, ip := range installPaths() {
			if under(r, ip) || under(ip, r) {
				return nil, errors.New("a writable Git root lies in or over the trusted install paths")
			}
		}
	}
	profile := maps.Clone(p)
	if profile == nil {
		profile = M{}
	}
	profile["writableRoots"] = append([]any{cache}, gitRoots...)
	return profile, nil
}

// addDirWritableRoots passes the writable roots (the project cache root) via --add-dir for harnesses that take it:
// Claude's Write/Edit under --permission-mode dontAsk, and Antigravity's terminal sandbox (bwrap on Linux/WSL,
// Seatbelt on macOS) in ACP mode auto. Read-only turns never receive writable --add-dir roots.
func addDirWritableRoots(cmd *exec.Cmd, p M) {
	if jIsTrue(p, "readOnly") {
		return
	}
	for _, r := range jStrings(p["writableRoots"]) {
		cmd.Args = append(cmd.Args, "--add-dir", r)
	}
}

// observeHarness: harness version and model-visible built-in tools, cached per executable and argument set.
func (e *executor) observeHarness(cmd *exec.Cmd, harness string) M {
	exe := cmd.Path
	args := cmd.Args[1:]
	var flags []string
	for i := 0; i+1 < len(args); i++ {
		if contains([]string{"-c", "--enable", "--disable"}, args[i]) {
			flags = append(flags, args[i], args[i+1])
		}
	}
	key := harness + "\x00" + exe + "\x00"
	if harness == "codex" {
		key += strings.Join(flags, "\x00")
	}
	if v, ok := e.harnessCache[key]; ok {
		return maps.Clone(v) // callers set top-level keys only
	}
	var version any
	if o, err := obs.Command(exe, "--version").Output(); err == nil {
		version = strings.TrimSpace(string(o))
	}
	v := M{"harness": harness, "executable": exe, "version": version}
	switch harness {
	case "codex":
		// Same env, cwd and -c/--enable/--disable flags as the run; the prompt text is not sent anywhere.
		pargs := []string{"debug", "prompt-input"}
		for i := 0; i+1 < len(args); {
			if contains([]string{"-c", "--enable", "--disable"}, args[i]) {
				pargs = append(pargs, args[i], args[i+1])
				i += 2
			} else {
				i++
			}
		}
		probe := obs.Command(exe, append(pargs, "tools")...)
		probe.Env, probe.Dir = cmd.Env, cmd.Dir
		if probe.Env == nil {
			probe.Env = []string{}
		}
		var tools any
		if o, err := probe.Output(); err == nil {
			if all, err := dec(string(o)); err == nil {
				// A tool group {tools: [...]} nests; a leaf names a tool. Anything else is skipped.
				type node struct {
					Tools []any   `json:"tools"`
					Name  *string `json:"name"`
				}
				out := []any{}
				var walk func(v any)
				walk = func(v any) {
					for _, t := range typed[node](v).Tools {
						if x := typed[node](t); x.Tools != nil {
							walk(t)
						} else if x.Name != nil {
							out = append(out, *x.Name)
						}
					}
				}
				items, _ := all.([]any)
				for _, it := range items {
					walk(it)
				}
				tools = out
			}
		}
		v["builtinTools"] = tools
	case "claude":
		v["builtinTools"] = "reported in native system/init event"
	default:
		v["builtinTools"] = "not exposed by ACP"
	}
	e.harnessCache[key] = v
	return maps.Clone(v)
}

// script: a lab script step: `sh -c <command>` in its own process group, in the trial's own worktree at the pinned commit
// (or the session dir when the payload names no repository). Stop and timeout kill the whole group. Full stdout and stderr
// (output/script.stdout, output/script.stderr) and everything in FLEET_OUTPUT_DIR become artifacts.
func (e *executor) script(c contract.Command, execution, session string) error {
	dir := e.sessionDir(session)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if !e.insideDirs(dir) {
		return e.finish(c, "failed", "")
	}
	personal := personalScriptJob(c)
	capture := isDesignCaptureJob(c)
	preview := isPrivatePreviewJob(c)
	staging := false
	refuse := func(reason string) error {
		if err := e.event(c, 1, contract.FleetEventTypePreparationFailed, contract.PreparationFailed{Reason: reason}); err != nil {
			return err
		}
		if personal && staging {
			if err := e.event(c, 2, contract.FleetEventTypeScriptPersonalCleanup, contract.ScriptPersonalCleanup{Removed: e.removeScriptStaging(dir)}); err != nil {
				return err
			}
		}
		return e.finish(c, "failed", "")
	}
	sp, err := payloadOf[contract.ScriptPayload](c)
	if err != nil {
		return refuse("invalid script payload: " + err.Error())
	}
	if preview && (!personal || sp.Commit != nil || sp.Rest["workingDirectory"] != nil ||
		len(sp.Inputs) != 1 || sp.Inputs[0].Path != contract.PrivatePreviewInput || zoomReplaySocket() == "") {
		return refuse("private preview requires one managed package and an installed private replay unit")
	}
	var captureJob contract.DesignCaptureCommand
	var previewSHA string
	if preview {
		previewSHA = typedRaw[string](sp.Rest["previewSha256"])
		if !sceneSHA.MatchString(previewSHA) {
			return refuse("private preview input pin unavailable")
		}
	}
	var captureStageDir string
	var captureAdmission *captureAdmissionBinding
	var permit contract.DesignCapturePermit
	if capture {
		captureJob, permit, err = fixedCaptureCommand(c, e.host, execution)
		if err != nil || !captureBrokerReady() {
			return refuse(errCaptureBroker.Error())
		}
		if raw, exists := sp.Rest["heavyCaptureTicket"]; exists {
			var ticket contract.HeavyCommandTicket
			path := os.Getenv("FLEET_HEAVY_COMMAND_JOURNAL")
			if json.Unmarshal(raw, &ticket) != nil || ticket.RequestId != execution ||
				ticket.Generation != 1 || ticket.Round <= 0 || !filepath.IsAbs(path) {
				return refuse("invalid protected capture ticket")
			}
			captureAdmission = &captureAdmissionBinding{Journal: path, Ticket: ticket, Digest: captureJob.Request.Digest(), Expires: permit.ExpiresAt}
		}
		if captureJob.OriginHost == e.host {
			captureStageDir = e.captureStageInput(context.Background(), e.db, captureJob.Request.Execution, captureJob.Request.Session)
			if captureStageDir == "" || !captureStageReady(captureStageDir) {
				return refuse(errCaptureStageUnavailable.Error())
			}
		}
	}
	command := sp.Command
	if command == "" {
		return refuse("script command missing")
	}
	if sp.TimeoutMs != nil {
		if *sp.TimeoutMs <= 0 || *sp.TimeoutMs > math.MaxInt64/int64(time.Millisecond) {
			return refuse("timeout_ms must be a positive integer")
		}
	}
	staging = true
	output, input := filepath.Join(dir, "output"), filepath.Join(dir, "input")
	mode := os.FileMode(0o755)
	if capture || preview {
		mode = 0o700
	}
	for _, path := range []string{output, input} {
		if err := os.MkdirAll(path, mode); err != nil {
			if personal {
				return refuse("create script staging: " + err.Error())
			}
			return err
		}
	}
	var pins map[string]artifactInputPin
	if preview {
		pins = map[string]artifactInputPin{contract.PrivatePreviewInput: {contract.PrivatePreviewPackageBytes, previewSHA}}
	}
	if capture {
		r := captureJob.Request
		pins = map[string]artifactInputPin{
			"base.bundle": {60 << 20, r.BaseSHA256}, "overlay.json": {3 << 20, r.OverlaySHA256},
			"fixture.json": {256 << 10, r.FixtureSHA256},
		}
	}
	if err := e.stageArtifactInputs(sp.Inputs, input, execution, pins); err != nil {
		return refuse(err.Error())
	}
	if capture {
		f, err := os.OpenFile(filepath.Join(input, "request.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return refuse("stage fixed capture request")
		}
		_, writeErr := f.Write(captureJob.Request.Bytes())
		if errors.Join(writeErr, f.Close()) != nil {
			return refuse("stage fixed capture request")
		}
	}
	work := dir
	var trial *[2]string
	var cmd *exec.Cmd
	if capture {
		cmd = cleanCmd(exe(), "design-capture-client", input).Cmd
		cmd.Dir, cmd.Env = dir, []string{}
	} else if preview {
		cmd = cleanCmd(exe(), "private-preview-job", input, output).Cmd
		cmd.Dir, cmd.Env = dir, []string{"FLEET_OUTPUT_DIR=" + output}
	} else {
		project, err := projectContext(sp.Project)
		if err != nil {
			return refuse(err.Error())
		}
		wd := typedRaw[*string](sp.Rest["workingDirectory"])
		repo, hasRepo := repoPath(wd, project, e.host)
		switch {
		case hasRepo && sp.Commit != nil:
			w, top, err := trialWorktree(dir, repo, *sp.Commit, projectRootsFor(project, e.host), e.forbidden())
			if err != nil {
				return refuse(err.Error())
			}
			work, trial = w, &[2]string{top, w}
		case !hasRepo && sp.Commit == nil:
		default:
			return refuse("script needs both a repository and a commit, or neither")
		}
		cmd = cleanCmd("sh", "-c", command).Cmd
		cmd.Dir = work
		realSession, _ := idOf(c, "sessionId") // empty for a sessionless host job
		cmd.Env = append(cmd.Env, "FLEET_INPUT_DIR="+input, "FLEET_OUTPUT_DIR="+output, "FLEET_SESSION_ID="+realSession, "FLEET_EXECUTION_ID="+execution,
			// Lab scripts ship in the release next to the binary. Blender is a host setting.
			"FLEET_LAB_SCRIPTS="+filepath.Join(filepath.Dir(exe()), "scripts", "lab"))
		if v := os.Getenv("FLEET_BLENDER"); v != "" {
			cmd.Env = append(cmd.Env, "FLEET_BLENDER="+v)
		}
	}
	dropTrial := func() {
		if trial != nil {
			removeTrial(trial[0], trial[1])
		}
	}

	cid, _ := idOf(c, "id")
	if err := e.launch(execution, cid, session); err != nil {
		dropTrial()
		if personal {
			return refuse("journal script launch: " + err.Error())
		}
		return err
	}
	spec := workerSpec{
		Kind:       "script",
		Execution:  execution,
		CommandId:  cid,
		Session:    session,
		DataDir:    e.root,
		Dir:        dir,
		Work:       work,
		Root:       work,
		InputDir:   input,
		CmdPath:    cmd.Path,
		CmdArgs:    cmd.Args,
		CmdEnv:     cmd.Env,
		CmdDir:     cmd.Dir,
		UseMCP:     !capture && !preview,
		TimeoutMs:  sp.TimeoutMs,
		Trial:      trial,
		InitialSeq: 2,
	}
	var captureAuthority *captureUploadAuthority
	if capture {
		captureAuthority = &captureUploadAuthority{URL: e.url, Token: e.token, Access: accessToken(accessFile()),
			Execution: execution, OriginHost: captureJob.OriginHost, StageInput: captureStageDir, Permit: permit, Stores: storeAccessHosts(),
			Admission: captureAdmission}
	}
	l, err := e.spawnWorkerWithCapture(c, spec, nil, captureAuthority)
	if err != nil {
		if personal && errors.Is(err, errWorkerStartUnknown) {
			return e.finishUnconfirmedScript(c)
		}
		removeWorkerDir(e.root, execution)
		dropTrial()
		e.release(execution)
		if errors.Is(err, errWorkerStartUnknown) {
			return e.finish(c, "unknown", "")
		}
		return refuse(err.Error())
	}
	e.live[execution] = l
	if l.worker.noStartReply {
		return nil
	}
	if err := e.event(c, 1, contract.FleetEventTypeScriptStarted, contract.ScriptStarted{Commit: sp.Commit, TimeoutMs: sp.TimeoutMs, TrialWorktree: work}); err != nil {
		return err
	}
	return e.receipt(c, "started", "")
}

// stageInputs: payload inputs [{artifactId, path}] are downloaded to FLEET_INPUT_DIR/<path> before the step starts.
// Paths are relative and never leave the input folder.
func (e *executor) stageInputs(p M, input string, execution any) error {
	var in struct {
		Inputs []contract.InputArtifact `json:"inputs"`
	}
	if json.Unmarshal([]byte(enc(p)), &in) != nil {
		return errors.New("invalid input")
	}
	executionID, _ := execution.(string)
	return e.stageArtifactInputs(in.Inputs, input, executionID, nil)
}

type artifactInputPin struct {
	max    int64
	sha256 string
}

func (e *executor) stageArtifactInputs(list []contract.InputArtifact, input, executionID string, pins map[string]artifactInputPin) error {
	if len(list) == 0 {
		return nil
	}
	root, err := os.OpenRoot(input)
	if err != nil {
		return fmt.Errorf("input folder: %w", err)
	}
	defer root.Close()
	c := newTransferClient(e.url, e.token, e.host, accessToken(accessFile()))
	for _, i := range list {
		id, rel := i.ArtifactId, i.Path
		if strings.HasPrefix(rel, "/") || anyPart(rel, func(x string) bool { return x == "" || x == "." || x == ".." }) {
			return fmt.Errorf("invalid input path %s", rel)
		}
		req := contract.HostArtifactGetRequest{HostId: e.host, ExecutionId: optStr(executionID), ArtifactId: id}
		r, f := c.artifactDownloadView(req)
		if f != nil {
			return fmt.Errorf("input %s: %s", rel, f.msg)
		}
		if r.Url == nil {
			return fmt.Errorf("input %s unavailable", rel)
		}
		pin := pins[rel]
		mode := os.FileMode(0o644)
		if pins != nil {
			if pin.max <= 0 {
				return errors.New("capture input has no immutable pin")
			}
			mode = 0o600
		}
		if err := stageArtifactInput(root, c, rel, r, req, mode, pin); err != nil {
			return fmt.Errorf("input %s: %w", rel, err)
		}
	}
	return nil
}

func stageArtifactInput(root *os.Root, c *transferClient, rel string, view contract.ArtifactGetReply, req contract.HostArtifactGetRequest, mode os.FileMode, pin artifactInputPin) error {
	if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
		return err
	}
	src, failure := c.getArtifactCopies(context.Background(), *view.Url, view.DownloadCandidates, req, view.Size)
	if failure != nil {
		return errors.New(failure.msg)
	}
	defer src.Close()

	// Keep the temporary file at the held root so its cleanup is independent
	// of changes to the destination's parent path.
	tmp := ".fleet-input-" + rand.Text()
	out, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	if pin.max == 0 {
		_, err = io.Copy(out, src)
	} else {
		sum := sha256.New()
		var n int64
		n, err = io.Copy(io.MultiWriter(out, sum), io.LimitReader(src, pin.max+1))
		if err == nil && (n <= 0 || n > pin.max || hex.EncodeToString(sum.Sum(nil)) != pin.sha256) {
			err = errors.New("stored capture input differs from its immutable pin")
		}
	}
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	info, err := root.Lstat(rel)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && !info.Mode().IsRegular() {
		return errors.New("destination is not a regular file")
	}
	return root.Rename(tmp, rel)
}

func anyPart(rel string, bad func(string) bool) bool {
	for _, x := range strings.Split(rel, "/") {
		if bad(x) {
			return true
		}
	}
	return false
}

func anyStrings(s []string) []any {
	out := make([]any, len(s))
	for i, x := range s {
		out[i] = x
	}
	return out
}
