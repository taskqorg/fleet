package main

import (
	"errors"
	"strings"

	"fleet/cidiagnostics"
	"fleet/contract"
)

func ciLogsCall(arguments any, ctx forgeContext) (any, error) {
	keys, _ := jClone(arguments).(M)
	args := typed[contract.PublishingCILogsRequest](keys)
	if len(keys) != 2 || args.JobId <= 0 || !validForgeHex40(args.ExpectedHeadSha) {
		return nil, errors.New("ci_logs requires a positive jobId and a full 40-character lowercase expectedHeadSha")
	}
	if ctx.SkipWorktreeHead || ctx.Branch == "" || ctx.Branch != ctx.SessionBranch || ctx.Branch == "main" || ctx.Branch == strings.TrimPrefix(ctx.Base, "refs/heads/") {
		return nil, errors.New("ci_logs requires a granted execution branch")
	}
	ref, _, err := validatePublishingContext(ctx)
	if err != nil {
		return nil, err
	}
	token := forgeCredential(ctx, ref.Provider, ref.Host)
	if token == "" {
		return nil, errors.New("forge-credential-unavailable")
	}
	reply, err := cidiagnostics.Read(ref, ctx.Branch, args, token, httpClient(probeWait).Do)
	if err != nil {
		return nil, err
	}
	return mcpText(reply, &no), nil
}
