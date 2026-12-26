package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"fleet/contract"
	"fleet/projectpublisher"
)

func closeForgeRequest(ctx forgeContext, ref contract.RepoRef, head, requestID, comment string) (M, error) {
	cli := "gh"
	if ref.Provider == "gitlab" {
		cli = "glab"
	}
	api := func(_ context.Context, method, path string, payload, out any) error {
		args := []string{"api", "--hostname", ref.Host, "--method", method, "--include", strings.TrimPrefix(path, "/")}
		if payload != nil {
			args = append(args, "--input", "-")
		}
		cmd := forgeCommand(ctx, cli, args...)
		if payload != nil {
			body, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			cmd.Stdin = bytes.NewReader(body)
		}
		response, _, runErr := forgeRun(cmd)
		reply, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(response)), nil)
		if err != nil {
			return errors.New("publisher-provider-reply-unconfirmed")
		}
		defer reply.Body.Close()
		if reply.StatusCode < 200 || reply.StatusCode >= 300 {
			return fmt.Errorf("publisher-provider-http-%d", reply.StatusCode)
		}
		if runErr != nil || (out != nil && json.NewDecoder(reply.Body).Decode(out) != nil) {
			return errors.New("publisher-provider-reply-unconfirmed")
		}
		return nil
	}

	op := projectpublisher.Operation{
		Action: projectpublisher.ClosePR, Number: ctx.Number, Branch: ctx.Branch, Prefix: ctx.Prefix,
		Base: ctx.Base, Head: head, Body: comment, KeepBranch: ctx.KeepBranch,
		RetirementStep: ctx.HygieneStep, ProviderRepositoryID: ctx.HygieneRepositoryID, HygieneRequestState: ctx.HygieneRequestState,
	}
	provider := func(step projectpublisher.Operation) (projectpublisher.RetirementObservation, error) {
		return projectpublisher.ManagedRetirementStep(context.Background(), ref, step, api, "", func(branch, head string) error {
			if step.RetirementStep == projectpublisher.ConfirmBranchCleanup {
				_, err := ctx.checkpointRetirement(contract.PublishingRetirementRequest{Checkpoint: "hygiene-delete"})
				if err != nil {
					return err
				}
			}
			return deleteForgeBranch(ctx, ref, cli, branch, head)
		})
	}
	var result map[string]any
	var err error
	if projectpublisher.IsHygieneStep(op.RetirementStep) {
		result, err = projectpublisher.RunPublishingHygiene(ref, op, provider)
	} else {
		result, err = projectpublisher.RunRetirement(ref, op, provider, ctx.checkpointRetirement)
	}
	if err != nil {
		return nil, err
	}
	result["requestId"] = requestID
	return M(result), nil
}

func deleteForgeBranch(ctx forgeContext, ref contract.RepoRef, cli, branch, head string) error {
	dir, err := os.MkdirTemp("", "fleet-close-pr-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	ctx.Workdir = dir
	if _, err := boundedOutput(forgeCommand(ctx, "git", "init", "--bare", "--template=", "."), probeWait); err != nil {
		return errors.New("close_pr could not prepare branch deletion")
	}
	remote := "https://" + ref.Host + "/" + ref.Slug + ".git"
	args := []string{"-c", "core.hooksPath=/dev/null", "-c", "credential.helper=",
		"-c", "credential.helper=!" + cli + " auth git-credential", "-c", "http.followRedirects=false",
		"-c", "protocol.allow=never", "-c", "protocol.https.allow=always"}
	args = append(args, projectpublisher.DeleteBranchArgs(branch, head, remote)...)
	if _, err := boundedOutput(forgeCommand(ctx, "git", args...), probeWait); err != nil {
		return errors.New("close_pr leased branch deletion unconfirmed")
	}
	return nil
}
