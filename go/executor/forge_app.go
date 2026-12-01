package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"fleet/contract"
	"fleet/executor/supervise"
	"fleet/projectpublisher"
)

func appProbe(wait time.Duration) projectpublisher.Readiness {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return projectpublisher.Probe(ctx)
}

func appPublishing(ctx forgeContext, ref contract.RepoRef, action string, args publishingArgs) (M, error) {
	if ctx.ProjectId != "fleet" || ctx.HostId == "" ||
		!contract.ForgeRepoGranted(ctx.Repositories, ref) {
		return nil, errors.New("repository App publication authority unavailable")
	}
	if action == "capabilities" && ctx.HostId == projectpublisher.Executor {
		out := publishingCapabilitiesReply(ctx, ref, githubAdapter{host: ref.Host})
		out["publicationIdentity"], out["providerActor"] = projectpublisher.Mode, projectpublisher.Actor
		ready := appProbe(3 * time.Second)
		out["appReadiness"] = ready
		if !ready.Ready {
			out["actions"] = []string{"capabilities", "ci_logs"}
		}
		return out, nil
	}
	if ctx.ReadOnly && action != "status" && action != "capabilities" {
		return nil, errors.New("project-forge-read-only")
	}
	sourceContext := ctx
	if ctx.requestAppPublishing != nil {
		sourceContext.ExecutionId = ""
	}
	head, source, err := checkExpectedHeadAndSource(sourceContext, args.ExpectedHeadSha, args.SourceExecutionId)
	if err != nil {
		return nil, err
	}
	push := projectpublisher.PushAction(action)
	if action == projectpublisher.RepublishDraft &&
		(!validForgeHex40(head) || !validForgeHex40(args.leaseSHA) || head == args.leaseSHA ||
			args.Number == nil || *args.Number <= 0 || !validForgeArtifact(str0(args.ArtifactId)) ||
			strings.TrimSpace(str0(args.RequestId)) == "") {
		return nil, errors.New("rebase recovery requires the existing PR number, distinct exact local and remote heads, a stored review artifact and requestId; read status and use the owning branch")
	}
	if args.PackArtifactId != nil &&
		(action != projectpublisher.RepublishDraft || ctx.HostId == projectpublisher.Executor || !validForgeArtifact(*args.PackArtifactId)) {
		return nil, errors.New("a stored pack ID is only allowed for remote Fleet rebase recovery")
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
		ArtifactId: args.ArtifactId, Description: args.Description}
	if action == projectpublisher.RepublishDraft {
		req.Number = args.Number
	}
	request := ctx.requestAppPublishing
	if request == nil {
		request = func(r contract.PublishingAppRequest) (contract.PublishingAppReply, error) {
			return appJournalRequest(ctx, r)
		}
	}
	remotePush := push && ctx.HostId != projectpublisher.Executor
	remoteRecovery := remotePush && action == projectpublisher.RepublishDraft
	req.PackArtifactId = args.PackArtifactId
	needPack := remotePush && !remoteRecovery
	var reply contract.PublishingAppReply
	for deadline := time.Now().Add(2 * time.Minute); ; {
		if needPack {
			id, state, err := uploadPublishingPack(ctx, source, head)
			if err != nil {
				return nil, err
			}
			if state != "stored" {
				if !remoteRecovery {
					return nil, errors.New("publishing pack upload unconfirmed")
				}
				return pendingPublishingPack(*args.RequestId, id, state), nil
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
			if action == projectpublisher.RepublishDraft && req.PackArtifactId != nil {
				return nil, fmt.Errorf("%w. Read live status before retrying with packArtifactId %s", err, *req.PackArtifactId)
			}
			return nil, err
		}
		if reply.Error != nil {
			return nil, errors.New(*reply.Error)
		}
		if remoteRecovery && req.PackArtifactId == nil && typedRaw[struct {
			State string `json:"state"`
		}](reply.Result).State == projectpublisher.PackRequired {
			needPack = true
			req.AgentToolKey = ctx.CommandId + ":publishing-app:" + newID()
			continue
		}
		if reply.Pending == nil || !*reply.Pending {
			break
		}
		if time.Now().After(deadline) {
			if action == projectpublisher.RepublishDraft && req.PackArtifactId != nil {
				return nil, fmt.Errorf("recovery relay unconfirmed. Read live status and resume the same request with packArtifactId %s", *req.PackArtifactId)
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
	if action == projectpublisher.RepublishDraft {
		out["artifactId"] = *args.ArtifactId
		if req.PackArtifactId != nil {
			switch out["state"] {
			case projectpublisher.PackPending:
				return pendingPublishingPack(*args.RequestId, *req.PackArtifactId, projectpublisher.PackPending), nil
			case projectpublisher.PackUnreserved:
				id := *req.PackArtifactId
				if failedPublishingTransfer(ctx, id, head) {
					return nil, errors.New("publishing pack transfer failed before reservation. Read live status before staging another pack")
				}
				return pendingPublishingPack(*args.RequestId, id, projectpublisher.PackUnreserved), nil
			}
		}
	}
	if args.RequestId != nil {
		out["requestId"] = *args.RequestId
	}
	if source != "" && out["sourceExecutionId"] == nil {
		out["sourceExecutionId"] = source
	}
	pr := typed[forgePRView](out)
	adapter := githubAdapter{host: ref.Host}
	view := pubView{Number: pr.Number, URL: pr.URL, Title: pr.Title, IsDraft: pr.IsDraft, HeadRefOid: pr.HeadRefOid,
		HeadRefName: pr.HeadRefName, BaseRefName: pr.BaseRefName, State: pr.State, AutoMergeEnabled: typed[bool](out["autoMergeEnabled"])}
	if action != "status" {
		view.State = "OPEN"
	}
	recordPublishingToJournal(ctx, ref, adapter, action, view, str0(args.RequestId), out)
	return out, nil
}

func pendingPublishingPack(request, artifact, state string) M {
	next := "Read live PR status. If the lease still matches, resume the same recovery with this packArtifactId. It publishes only once the pack is stored."
	if state == projectpublisher.PackUnreserved {
		next = "Fleet has no visible reservation for this pack yet. If this is the ID returned by your transfer, read live status and resume the same recovery with it. Resume on the source host to check a pre-reservation failure."
	}
	return M{"state": state, "published": false, "packArtifactId": artifact, "requestId": request, "next": next}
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
	return cmd
}

func checkAppLocalHead(ctx forgeContext, expected string, fence bool) error {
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
	return projectpublisher.Push(c, ticket, pack)
}

func createPublishingPack(ctx forgeContext, head, dir string) (*os.File, error) {
	if err := checkAppLocalHead(ctx, head, true); err != nil {
		return nil, err
	}
	pack, err := os.CreateTemp(dir, "fleet-publish-pack-")
	if err != nil {
		return nil, errors.New("cannot stage execution objects")
	}
	cmd := appLocalGit(ctx, "pack-objects", "--stdout", "--revs", "--compression=2")
	cmd.Stdin, cmd.Stdout = strings.NewReader(head+"\n"), pack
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

func uploadPublishingPack(ctx forgeContext, source, head string) (string, string, error) {
	db, err := openJournal(ctx.Journal)
	if err != nil {
		return "", "", err
	}
	defer db.Close()
	dir := filepath.Join(filepath.Dir(ctx.Journal), "spool")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	pack, err := createPublishingPack(ctx, head, dir)
	if err != nil {
		return "", "", err
	}
	path := pack.Name()
	pack.Close()
	id := newID()
	body := M{"path": path, "spool": true, "name": "publishing-" + head + ".pack",
		"mediaType": projectpublisher.PackMediaType, "executionId": source, "publishingBranch": ctx.Branch}
	if err := enqueue(db, id, "upload", body); err != nil {
		os.Remove(path)
		return "", "", err
	}
	return awaitPublishingPack(db, id, 120)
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

func (c *transferClient) publishingPack(command, artifact, source string) (io.ReadCloser, error) {
	r, f := transferReply(c, contract.RouteArtifactsGet, contract.HostArtifactGetRequest{
		HostId: c.host, ArtifactId: artifact, CommandId: &command,
	})
	if f != nil {
		return nil, f
	}
	if r.Id != artifact || (source != "" && str0(r.ExecutionId) != source) || r.State != "stored" || r.Url == nil {
		return nil, errors.New("publishing pack does not match the granted execution")
	}
	pack, f := c.get(*r.Url)
	if f != nil {
		return nil, f
	}
	return pack, nil
}
