package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"fleet/cidiagnostics"
	"fleet/contract"
	"fleet/projectpublisher"
)

func (e *executor) runCIRerunCommand(cmd contract.Command, execution, cid string) error {
	p := *cmd.Publishing.Payload
	ctx := forgeContext{Provider: p.Provider, Host: p.Host, Repo: p.Repo,
		Store: os.Getenv("FLEET_FORGE_CONFIG_DIR"), CredentialHome: os.Getenv("HOME")}
	ref, ok := ctx.resolvedRef()
	out := contract.PublishingCIObservation{State: contract.PublishingCIStateRefused, Reason: "host_ci_grant_unavailable"}
	if p.CiRecovery.ObserveOnly {
		out.State = contract.PublishingCIStateObserving
	}
	runCtx, cancel := context.WithTimeout(e.stopCtx, 100*time.Second)
	defer cancel()
	claim := func(jobs []contract.PublishingCIFailedJob) (bool, string) {
		b := contract.PublishingCIClaim{HostId: e.host, CommandId: cid, ExecutionId: execution,
			RecoveryId: p.CiRecovery.Id, OriginalJobs: jobs}
		a := sendWithClient(runCtx, outboxClient, e.url, e.token, contract.RoutePublishingCiClaim.Path, contract.RoutePublishingCiClaim.Path, b)
		r := typedRaw[contract.PublishingCIClaimReply](a.value)
		return a.kind == answerOK && r.Ok, str0(r.PublisherTicket)
	}
	claimed := false
	if ok && forgeRepoGrantedRef(ref) {
		switch {
		case projectpublisher.Required(ref):
			if e.host == projectpublisher.Executor && str0(p.CiRecovery.PublisherTicket) != "" {
				out, claimed = projectpublisher.RecoverCI(runCtx, *p.CiRecovery.PublisherTicket, claim)
			}
		case contract.CIRerunProvider(ref) && ctx.hasCredentialStore(ref.Provider):
			if token := forgeCredential(ctx, ref.Provider, ref.Host); token != "" {
				out, claimed = projectpublisher.RecoverGitHubCI(runCtx, p, token, httpClient(probeWait).Do,
					func(name string) string { return str0(cidiagnostics.MetadataText(name, token)) }, func(jobs []contract.PublishingCIFailedJob) bool {
						ok, _ := claim(jobs)
						return ok
					})
			}
		}
	}
	return e.inTx(func() error {
		if out.State != "" {
			b := contract.PublishingCIReport{HostId: e.host, CommandId: cid, ExecutionId: execution,
				RecoveryId: p.CiRecovery.Id, Claimed: claimed, Observation: out}
			if err := queueTo(e.ex, contract.RoutePublishingCiObservation, b); err != nil {
				return err
			}
		}
		return e.finish(cmd, "completed", "")
	})
}

func publishingCIProxy(name string, args json.RawMessage, ctx forgeContext) (any, error) {
	if ctx.Journal == "" || ctx.CommandId == "" || ctx.ExecutionId == "" {
		return nil, errors.New("CI recovery requires a bound Fleet execution")
	}
	if name == "rerun_failed" {
		if ctx.ReadOnly || ctx.Branch == "" || ctx.Branch != ctx.SessionBranch {
			return nil, errors.New("CI recovery requires a granted execution branch")
		}
		if exactKeys(args, "requestId", "number", "expectedHeadSha", "runId", "attempt", "reason") != nil {
			return nil, errors.New("invalid CI recovery arguments")
		}
		r, err := contractOf[contract.PublishingRerunFailedRequest](decRaw(args))
		if err != nil || r.ProjectId != nil || r.SourceExecutionId != nil {
			return nil, errors.New("invalid CI recovery arguments")
		}
	}
	db, err := openJournal(ctx.Journal)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	operation := "publishing_" + name
	delegation := &delegationContext{HostId: &ctx.HostId, CommandId: &ctx.CommandId,
		ExecutionId: jsonValue{Set: true, V: ctx.ExecutionId}, Operations: []fleetOperation{{Name: operation}}}
	return delegationCall(operation, decRaw(args), delegation, db)
}
