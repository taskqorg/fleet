package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/projectpublisher"
)

func appProbe(repo string, wait time.Duration) projectpublisher.Readiness {
	return appProbeContext(context.Background(), repo, wait)
}

func appProbeContext(parent context.Context, repo string, wait time.Duration) projectpublisher.Readiness {
	ctx, cancel := context.WithTimeout(parent, wait)
	defer cancel()
	return projectpublisher.Probe(ctx, repo)
}

func appPublishing(ctx forgeContext, ref contract.RepoRef, action string, args publishingArgs) (M, error) {
	if !projectpublisher.Serves(ctx.ProjectId, ref) || ctx.HostId == "" ||
		!contract.ForgeRepoGranted(ctx.Repositories, ref) {
		return nil, errors.New("repository App publication authority unavailable")
	}
	if action == "capabilities" && ctx.HostId == projectpublisher.Executor {
		out := publishingCapabilitiesReply(ctx, ref, githubAdapter{host: ref.Host})
		out["publicationIdentity"], out["providerActor"] = projectpublisher.Mode, projectpublisher.Actor
		ready := appProbe(ref.Slug, 3*time.Second)
		out["appReadiness"] = ready
		if !ready.Ready {
			out["actions"] = []string{"capabilities", "ci_logs"}
		}
		return out, nil
	}
	if ctx.ReadOnly && action != "status" && action != "capabilities" {
		return nil, errors.New("project-forge-read-only")
	}
	head, source, err := checkExpectedHeadAndSource(ctx, args.ExpectedHeadSha, args.SourceExecutionId)
	if err != nil {
		return nil, err
	}
	push := projectpublisher.PushAction(action)
	remotePush := push && ctx.HostId != projectpublisher.Executor
	remoteDraft := remotePush && action == "publish_draft"
	if action == projectpublisher.RepublishDraft &&
		(!validForgeHex40(head) || !validForgeHex40(args.leaseSHA) || head == args.leaseSHA ||
			args.Number == nil || *args.Number <= 0 || (args.ArtifactId != nil && !validForgeArtifact(*args.ArtifactId)) ||
			strings.TrimSpace(str0(args.RequestId)) == "") {
		return nil, errors.New("rebase recovery requires the existing PR number, distinct exact local and remote heads and requestId; read status and use the owning branch")
	}
	if args.PackArtifactId != nil && (!remotePush || !validForgeArtifact(*args.PackArtifactId) ||
		!validForgeHex40(head) || strings.TrimSpace(str0(args.RequestId)) == "") {
		return nil, errors.New("publishing pack resume requires a remote Fleet draft, requestId and exact expectedHeadSha")
	}
	if remoteDraft && strings.TrimSpace(str0(args.RequestId)) == "" {
		id := newID()
		args.RequestId = &id
	}
	if !ctx.SkipWorktreeHead {
		if ctx.Branch == "" || (!ctx.ReportPublishing && push && ctx.Branch == ctx.Base) ||
			(ctx.ReportPublishing && ctx.Branch != ctx.SessionBranch) {
			return nil, errors.New("execution branch changed")
		}
		if err := checkAppLocalHead(ctx, head, push || action == "record_code_review"); err != nil {
			return nil, err
		}
	}
	if push {
		if (ctx.SkipWorktreeHead && ctx.openPublishingPack == nil) || args.Title == nil || args.Body == nil || strings.TrimSpace(*args.Title) == "" {
			return nil, errors.New("invalid App draft publication")
		}
		if head == "" {
			b, err := boundedOutput(appLocalGit(ctx, "rev-parse", "--verify", "HEAD^{commit}"), probeWait)
			head = strings.TrimSpace(string(b))
			if err != nil || !validForgeHex40(head) {
				return nil, errors.New("execution head unavailable")
			}
		}
	}
	req := contract.PublishingAppRequest{HostId: ctx.HostId, ExecutionId: ctx.ExecutionId, CommandId: ctx.CommandId,
		AgentToolKey: ctx.CommandId + ":publishing-app:" + newID(), Action: action, RequestId: args.RequestId, ExpectedHeadSha: optStr(head),
		Title: args.Title, Body: args.Body, Lease: optStr(args.leaseSHA), MergeMethod: args.MergeMethod,
		ArtifactId: args.ArtifactId, Description: args.Description, Replaces: args.Replaces, ReleaseNow: args.ReleaseNow}
	if !remotePush && action != "status" && action != "capabilities" && str0(req.RequestId) == "" {
		// Older callers may omit a request ID. The journaled provider result
		// still needs the identity of the coordinator's direct handout.
		req.RequestId = optStr(req.AgentToolKey)
		args.RequestId = req.RequestId
	}
	if action == projectpublisher.RepublishDraft {
		req.Number = args.Number
	}
	request := ctx.requestAppPublishing
	if request == nil {
		request = func(r contract.PublishingAppRequest) (contract.PublishingAppReply, error) {
			return appJournalRequest(ctx, r)
		}
	}
	req.PackArtifactId = args.PackArtifactId
	needPack := false
	var packOffer projectpublisher.PackOffer
	var reply contract.PublishingAppReply
	for deadline := time.Now().Add(2 * time.Minute); ; {
		if needPack {
			uploadID := newID()
			if remoteDraft {
				uploadID = projectpublisher.DraftPackID(source, *args.RequestId)
			}
			id, state, err := uploadPublishingPack(ctx, source, head, uploadID, packOffer)
			if err != nil {
				return nil, err
			}
			if state != "stored" {
				return pendingPublishingPack(*args.RequestId, head, id, state), nil
			}
			req.PackArtifactId = &id
			if err := checkAppLocalHead(ctx, head, true); err != nil {
				return nil, err
			}
			needPack = false
			deadline = time.Now().Add(2 * time.Minute)
		}
		reply, err = request(req)
		if err != nil {
			// An older coordinator requires the pack on the first request.
			if remoteDraft && req.PackArtifactId == nil && err.Error() == "Remote draft requires its verified publishing pack" {
				needPack = true
				req.AgentToolKey = ctx.CommandId + ":publishing-app:" + newID()
				continue
			}
			if remotePush && req.PackArtifactId != nil {
				return nil, fmt.Errorf("%w. Read live status and resume the same request %s with packArtifactId %s", err, *args.RequestId, *req.PackArtifactId)
			}
			return nil, err
		}
		if reply.Error != nil {
			return nil, errors.New(*reply.Error)
		}
		packOffer = typedRaw[projectpublisher.PackOffer](reply.Result)
		if remotePush && req.PackArtifactId == nil && packOffer.State == projectpublisher.PackRequired {
			needPack = true
			req.AgentToolKey = ctx.CommandId + ":publishing-app:" + newID()
			continue
		}
		if reply.Pending == nil || !*reply.Pending {
			break
		}
		if time.Now().After(deadline) {
			if remotePush && req.PackArtifactId != nil {
				return nil, fmt.Errorf("draft relay unconfirmed. Read live status and resume the same request %s with packArtifactId %s", *args.RequestId, *req.PackArtifactId)
			}
			return nil, errors.New("repository App draft unconfirmed; inspect live status before retry")
		}
		req.AgentToolKey = ctx.CommandId + ":publishing-app:" + newID()
	}
	if push && !remotePush {
		if reply.Ticket == nil || *reply.Ticket == "" {
			return nil, errors.New("repository App push ticket missing")
		}
		pushed, err := appPush(ctx, head, *reply.Ticket)
		if err != nil {
			return nil, err
		}
		reply.Result = pushed.Result
	}
	value, err := dec(string(reply.Result))
	out, ok := value.(M)
	if err != nil || !ok {
		return nil, errors.New("repository publisher returned an invalid result")
	}
	if action == "capabilities" {
		capabilities := publishingCapabilitiesReply(ctx, ref, githubAdapter{host: ref.Host})
		capabilities["publicationIdentity"], capabilities["providerActor"] = projectpublisher.Mode, projectpublisher.Actor
		capabilities["appReadiness"] = out
		if !typed[bool](out["ready"]) {
			capabilities["actions"] = []string{"capabilities", "ci_logs"}
		}
		return capabilities, nil
	}
	if action == projectpublisher.RepublishDraft && args.ArtifactId != nil {
		out["artifactId"] = *args.ArtifactId
	}
	if remotePush && req.PackArtifactId != nil {
		switch out["state"] {
		case projectpublisher.PackPending:
			return pendingPublishingPack(*args.RequestId, head, *req.PackArtifactId, projectpublisher.PackPending), nil
		case projectpublisher.PackUnreserved:
			id := *req.PackArtifactId
			if failedPublishingTransfer(ctx, id, head) {
				return nil, errors.New("publishing pack transfer failed before reservation. Read live status before staging another pack")
			}
			return pendingPublishingPack(*args.RequestId, head, id, projectpublisher.PackUnreserved), nil
		}
	}
	if args.RequestId != nil {
		out["requestId"] = *args.RequestId
	}
	if source != "" && out["sourceExecutionId"] == nil {
		out["sourceExecutionId"] = source
	}
	if action == projectpublisher.ClosePR {
		return out, nil // The publishing host job retains the terminal provider receipt.
	}

	pr := typed[forgePRView](out)
	adapter := githubAdapter{host: ref.Host}
	view := pubView{Number: pr.Number, URL: pr.URL, Title: pr.Title, IsDraft: pr.IsDraft, HeadRefOid: pr.HeadRefOid,
		HeadRefName: pr.HeadRefName, BaseRefName: pr.BaseRefName, State: pr.State, AutoMergeEnabled: typed[bool](out["autoMergeEnabled"]),
		Mergeable: pr.Mergeable, MergeStateStatus: pr.MergeStateStatus}
	if action == "cancel_merge_request" {
		view.State = firstStr(pr.State, "OPEN") // the publisher names the state only of an ended pull request
	} else if action != "status" {
		view.State = "OPEN"
	} else if strings.EqualFold(pr.State, "OPEN") {
		obs := contract.ForgeBaseState(ref.Provider, pr.Mergeable, pr.MergeStateStatus, false, pr.HeadRefOid, time.Now().UTC())
		if advice := contract.FormatBaseAdvice(obs, pr.BaseRefName, false); advice != "" {
			out["advice"] = advice
		}
	}
	journalResult := out
	if action != "status" && !remotePush {
		journalResult = maps.Clone(out)
		journalResult["appAuthorizationKey"] = req.AgentToolKey
	}
	if push && (out["publicationReadback"] != nil || out["draftRebase"] == true) {
		// A relay returns the original command's retained receipt. A native
		// call must confirm its own receipt before acknowledging recovery.
		if !remotePush && ctx.ReportPublishing && !journalPublishingRecord(ctx, ref, adapter, action, view, str0(args.RequestId), journalResult, nil).Ok {
			return nil, errors.New("GitHub confirmed the exact publication; Fleet publication receipt is unconfirmed")
		}
	} else if !remoteDraft {
		recordPublishingToJournal(ctx, ref, adapter, action, view, str0(args.RequestId), journalResult)
	}
	return out, nil
}

func pendingPublishingPack(request, head, artifact, state string) M {
	next := "Read live PR status, then resume the same request with project-publishing.publish_draft using this packArtifactId and expectedHeadSha. For a rebase, confirm the remote lease still matches."
	if state == projectpublisher.PackUnreserved {
		next = "Fleet has no visible reservation for this pack yet. Read live status, then resume the same request with project-publishing.publish_draft using this packArtifactId and expectedHeadSha. Resume on the source host to check a pre-reservation failure."
	}
	return M{"state": state, "published": false, "packArtifactId": artifact, "requestId": request, "expectedHeadSha": head, "next": next}
}

func failedPublishingTransfer(ctx forgeContext, id, head string) bool {
	db, err := openJournal(ctx.Journal)
	if err != nil {
		return false
	}
	defer db.Close()
	var state string
	err = db.QueryRow(`SELECT state FROM transfers WHERE id=? AND kind='upload'
		AND json_extract(body,'$.publishingBranch')=? AND json_extract(body,'$.name')=?`,
		id, ctx.Branch, "publishing-"+head+".pack").Scan(&state)
	return err == nil && state == "failed"
}

func appJournalRequest(ctx forgeContext, req contract.PublishingAppRequest) (contract.PublishingAppReply, error) {
	var reply contract.PublishingAppReply
	if !isFile(ctx.Journal) || ctx.CommandId == "" || ctx.ExecutionId == "" {
		return reply, errors.New("repository publisher execution context unavailable")
	}
	db, err := openJournal(ctx.Journal)
	if err != nil {
		return reply, err
	}
	defer db.Close()
	if err := journalOnce(db, req.AgentToolKey, enc(req), contract.RoutePublishingApp.Path, ctx.ExecutionId); err != nil {
		return reply, err
	}
	r, err := wait(db, "delegation_requests", req.AgentToolKey, 35, false)
	if err != nil {
		return reply, err
	}
	if r == nil {
		return reply, errors.New("repository App operation unconfirmed; inspect live status before retry")
	}
	if r.Keys.Error.Set {
		v := typed[struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}](r.Value)
		return reply, errors.New(firstStr(v.Message, v.Error))
	}
	return contractOf[contract.PublishingAppReply](r.Value)
}

func appLocalGit(ctx forgeContext, args ...string) *exec.Cmd {
	cmd := cleanCmd("git", append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null", "-C", ctx.Workdir}, args...)...)
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	return cmd.Cmd
}

func checkAppLocalHead(ctx forgeContext, expected string, fence bool) error {
	if err := checkLivePrivatePublishingHead(ctx); err != nil {
		return err
	}
	out, err := boundedOutput(appLocalGit(ctx, "symbolic-ref", "--short", "HEAD"), probeWait)
	if err != nil || strings.TrimSpace(string(out)) != ctx.Branch {
		return errors.New("execution branch changed")
	}
	if fence && expected != "" {
		out, err := boundedOutput(appLocalGit(ctx, "rev-parse", "--verify", "HEAD^{commit}"), probeWait)
		if err != nil || strings.TrimSpace(string(out)) != expected {
			return errors.New("local branch head does not match reviewed head_sha")
		}
	}
	return nil
}

func appPush(ctx forgeContext, head, ticket string) (projectpublisher.Reply, error) {
	open := ctx.openPublishingPack
	if open == nil {
		open = func() (io.ReadCloser, error) {
			return createPublishingPack(ctx, head, "")
		}
	}
	pack, err := open()
	if err != nil {
		return projectpublisher.Reply{}, err
	}
	defer pack.Close()
	if file, ok := pack.(*os.File); ok {
		defer os.Remove(file.Name())
	}
	c, cancel := context.WithTimeout(context.Background(), 95*time.Second)
	defer cancel()
	return projectpublisher.Push(c, ctx.Repo, ticket, pack)
}

func createPublishingPack(ctx forgeContext, head, dir string) (*os.File, error) {
	return createPublishingPackWithBase(ctx, head, dir, "")
}

func createPublishingPackWithBase(ctx forgeContext, head, dir, base string) (*os.File, error) {
	ctx, cleanup, err := privatePublishingCheckout(ctx)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := checkAppLocalHead(ctx, head, true); err != nil {
		return nil, err
	}
	args := []string{"pack-objects", "--stdout", "--compression=2"}
	var input io.Reader = strings.NewReader(head + "\n")
	if base == "" {
		args = append(args, "--revs")
	} else {
		prior, err := boundedOutput(appLocalGit(ctx, "rev-list", "--objects", "--no-object-names", base), probeWait)
		if err != nil {
			return nil, errors.New("cannot enumerate previous publishing objects")
		}
		candidate, err := boundedOutput(appLocalGit(ctx, "rev-list", "--objects", "--no-object-names", head), probeWait)
		if err != nil {
			return nil, errors.New("cannot enumerate candidate publishing objects")
		}
		input = bytes.NewReader(projectpublisher.NewPackObjects(candidate, prior))
	}
	pack, err := os.CreateTemp(dir, "fleet-publish-pack-")
	if err != nil {
		return nil, errors.New("cannot stage execution objects")
	}
	if base != "" {
		if _, err := fmt.Fprintln(pack, projectpublisher.IncrementalPackV1+base); err != nil {
			pack.Close()
			os.Remove(pack.Name())
			return nil, errors.New("cannot write execution pack prerequisite")
		}
	}
	cmd := appLocalGit(ctx, args...)
	cmd.Stdin, cmd.Stdout = input, pack
	job, err := supervise.Spawn(supervise.Spec{Cmd: cmd, Deadline: 45 * time.Second, KillLeftovers: true})
	if err == nil && job.Wait() == nil && !job.TimedOut() {
		if _, err := pack.Seek(0, 0); err == nil {
			return pack, nil
		}
	}
	pack.Close()
	os.Remove(pack.Name())
	return nil, errors.New("cannot pack execution objects")
}

func uploadPublishingPack(ctx forgeContext, source, head, id string, offer projectpublisher.PackOffer) (string, string, error) {
	db, err := openJournal(ctx.Journal)
	if err != nil {
		return "", "", err
	}
	defer db.Close()
	var name string
	err = db.QueryRow(`SELECT json_extract(body,'$.name') FROM transfers WHERE id=? AND kind='upload'`, id).Scan(&name)
	if err == nil {
		if name != "publishing-"+head+".pack" {
			return "", "", errors.New("publishing request already stages a different head")
		}
		return awaitPublishingPack(db, id, 120)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	dir := filepath.Join(filepath.Dir(ctx.Journal), "spool")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	var base, parent string
	if offer.IncrementalPack {
		if contract.ValidPublishingSHA(offer.BaseHead) && validForgeArtifact(offer.BaseArtifact) {
			if _, err := boundedOutput(appLocalGit(ctx, "cat-file", "-e", offer.BaseHead+"^{commit}"), probeWait); err == nil {
				base, parent = offer.BaseHead, offer.BaseArtifact
			}
		}
		if base == "" {
			base = publishingPackBase(ctx, head)
		}
	}
	pack, err := createPublishingPackWithBase(ctx, head, dir, base)
	if err != nil {
		return "", "", err
	}
	path := pack.Name()
	pack.Close()
	body := M{"path": path, "spool": true, "name": "publishing-" + head + ".pack",
		"mediaType": projectpublisher.PackMediaType, "executionId": source, "publishingBranch": ctx.Branch, "derivedFrom": parent}
	if err := enqueue(db, id, "upload", body); err != nil {
		os.Remove(path)
		return "", "", err
	}
	var stagedPath string
	if err := db.QueryRow(`SELECT json_extract(body,'$.path'),json_extract(body,'$.name') FROM transfers WHERE id=?`, id).Scan(&stagedPath, &name); err != nil {
		return "", "", err
	}
	if stagedPath != path {
		os.Remove(path)
	}
	if name != "publishing-"+head+".pack" {
		return "", "", errors.New("publishing request already stages a different head")
	}
	return awaitPublishingPack(db, id, 120)
}

func publishingPackBase(ctx forgeContext, head string) string {
	const ref = "refs/remotes/origin/main"
	// Explicit rebase recovery skips the stale-base preflight. Its private
	// checkout needs the same trusted remote ref before it can omit objects.
	if _, err := boundedOutput(appLocalGit(ctx, "rev-parse", "--verify", ref+"^{commit}"), probeWait); err != nil {
		if err := fetchStaleBaseRef(ctx, "main"); err != nil {
			return ""
		}
	}
	out, err := boundedOutput(appLocalGit(ctx, "merge-base", head, ref), probeWait)
	base := strings.TrimSpace(string(out))
	if err != nil || !contract.ValidPublishingSHA(base) {
		return ""
	}
	return base
}

func awaitPublishingPack(db *sql.DB, id string, seconds int) (string, string, error) {
	r, err := wait(db, "transfers", id, seconds, false)
	if err != nil {
		return "", "", err
	}
	if r == nil {
		// Verification backoff overwrites the reply, while the upload body retains
		// its reservation. Read the terminal state and reservation in one snapshot.
		var state, body string
		var raw sql.NullString
		if err := db.QueryRow("SELECT state,body,response FROM transfers WHERE id=?", id).Scan(&state, &body, &raw); err != nil {
			return "", "", err
		}
		switch state {
		case "done", "failed":
			r, err = readReply(raw.String)
			if err != nil {
				return "", "", err
			}
		default:
			if reserved := str0(readJob(body).ArtifactId); reserved != "" {
				return reserved, projectpublisher.PackPending, nil
			}
			return id, projectpublisher.PackUnreserved, nil
		}
	}
	result := typed[struct {
		ArtifactId string `json:"artifactId"`
		State      string `json:"state"`
		Error      string `json:"error"`
	}](r.Value)
	switch result.State {
	case "stored":
		if result.ArtifactId != "" {
			return result.ArtifactId, "stored", nil
		}
	case "pending", "verifying", "copying":
		if result.ArtifactId != "" {
			return result.ArtifactId, projectpublisher.PackPending, nil
		}
	}
	return "", "", errors.New(firstStr(result.Error, "publishing pack unavailable"))
}

func (c *transferClient) publishingPack(command, artifact, head string) (io.ReadCloser, error) {
	var chain []contract.ArtifactGetReply
	seen := map[string]bool{}
	for id := artifact; id != ""; {
		if seen[id] {
			return nil, errors.New("publishing pack dependency cycle")
		}
		seen[id] = true
		req := contract.HostArtifactGetRequest{HostId: c.host, ArtifactId: id, CommandId: &command}
		r, f := c.artifactDownloadView(req)
		if f != nil {
			return nil, f
		}
		packHead := projectpublisher.PackHead(r.Name)
		if r.Id != id || str0(r.ExecutionId) == "" || r.State != "stored" || r.Url == nil || r.Size <= 0 ||
			r.MediaType != projectpublisher.PackMediaType || packHead == "" || (id == artifact && packHead != head) {
			return nil, errors.New("publishing pack does not match the granted execution")
		}
		chain = append(chain, r)
		id = str0(r.DerivedFromArtifactId)
	}
	if len(chain) == 1 {
		r := chain[0]
		body, f := c.getArtifactCopies(context.Background(), *r.Url, r.DownloadCandidates,
			contract.HostArtifactGetRequest{HostId: c.host, ArtifactId: r.Id, CommandId: &command}, r.Size)
		if f != nil {
			return nil, f
		}
		return body, nil
	}
	slices.Reverse(chain)
	return c.stagePublishingPackChain(command, chain)
}

func (c *transferClient) stagePublishingPackChain(command string, chain []contract.ArtifactGetReply) (*os.File, error) {
	out, err := os.CreateTemp("", "fleet-publishing-chain-")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			out.Close()
			os.Remove(out.Name())
		}
	}()
	if _, err := out.WriteString(projectpublisher.PackChainV1); err != nil {
		return nil, err
	}
	for _, entry := range chain {
		if err := binary.Write(out, binary.BigEndian, uint64(entry.Size)); err != nil {
			return nil, err
		}
		if _, err := out.WriteString(projectpublisher.PackHead(entry.Name)); err != nil {
			return nil, err
		}
		req := contract.HostArtifactGetRequest{HostId: c.host, ArtifactId: entry.Id, CommandId: &command}
		body, f := c.getArtifactCopies(context.Background(), *entry.Url, entry.DownloadCandidates, req, entry.Size)
		if f != nil {
			return nil, f
		}
		n, err := io.CopyN(out, body, entry.Size)
		if err = errors.Join(err, body.Close()); err != nil || n != entry.Size {
			return nil, errors.New("publishing pack dependency download incomplete")
		}
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	ok = true
	return out, nil
}
