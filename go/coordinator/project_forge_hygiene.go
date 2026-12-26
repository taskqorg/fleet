package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"fleet/contract"
)

const forgeHygieneOp = "project_forge_hygiene_apply"

var forgeHygieneLocks keyedLock

func init() {
	op(forgeHygieneOp, projectForgeHygieneApply)
	opGates[forgeHygieneOp] = func(q *Request) error {
		if strings.HasPrefix(q.agent, "execution:") {
			return fail(403, "Repository hygiene requires Fleet administration access outside a managed run")
		}
		return nil
	}
}

func hygieneRepo(q *Request, project, repoID string) (contract.RepoRef, error) {
	settings, err := projectSettingsByID(q, project)
	if err != nil {
		return contract.RepoRef{}, err
	}
	repos := agentView[runSettings](settings).Repos
	i := slices.IndexFunc(repos, func(repo projectRepo) bool { return repo.ID == repoID })
	if i < 0 {
		return contract.RepoRef{}, fail(404, "Unknown repository ID for this Fleet project")
	}
	repo := repos[i]
	ref, ok := contract.ParseRepoRemote(repo.Remote, repo.Forge, repo.Host)
	if !ok {
		return ref, fail(409, "The selected repository has no supported forge remote")
	}
	host := "github.com"
	if ref.Provider == "gitlab" {
		origin, _ := url.Parse(gitlabHygieneOrigin())
		host = origin.Host
	}
	if !strings.EqualFold(ref.Host, host) {
		return ref, fail(409, "The selected repository does not match the configured forge hygiene origin")
	}
	return ref, nil
}

func projectForgeHygieneApply(q *Request, r *contract.ProjectForgeHygieneApplyRequest) (contract.ProjectForgeHygieneApplyReply, error) {
	var out contract.ProjectForgeHygieneApplyReply
	previewArg := strings.TrimSpace(string(recOf(q.body)["preview"]))
	if previewArg != "true" && previewArg != "false" {
		return out, fail(400, "Expected preview as a boolean")
	}
	reason := strings.TrimSpace(r.Reason)
	if r.ProjectId == "" || r.RepoId == "" || len(r.Settings) == 0 || reason == "" || utf8.RuneCountInString(r.Reason) > 4000 {
		return out, fail(400, "Specify a project, repository, settings and a reason of at most 4000 characters")
	}
	if !r.Preview && deref(r.PreviewToken) == "" {
		return out, fail(400, "Preview the repository first and supply its previewToken")
	}

	ctx := q.ctx()
	var ref contract.RepoRef
	if err := q.app.store.Read(ctx, q, func(q *Request) (err error) {
		ref, err = hygieneRepo(q, r.ProjectId, r.RepoId)
		return err
	}); err != nil {
		return out, err
	}
	connection := ref.Provider + "-hygiene"
	settings := slices.Clone(r.Settings)
	slices.Sort(settings)
	settings = slices.Compact(settings)
	for _, setting := range settings {
		if !contract.ForgeHygieneSettingAllowed(connection, string(setting)) {
			return out, fail(400, fmt.Sprintf("%s is not a supported hygiene setting for %s", setting, ref.Provider))
		}
	}
	out.Repository = ref.Host + "/" + ref.Slug
	if !r.Preview {
		// ponytail: serialize writes in the coordinator process; each apply checks live settings and writes to the observed repository ID.
		unlock, err := forgeHygieneLocks.lockCtx(ctx, strings.ToLower(out.Repository))
		if err != nil {
			return out, err
		}
		defer unlock()
	}
	token, release, err := readTokenFor(ctx, q.app, connection, r.ProjectId)
	if errors.Is(err, errConnUnavailable) {
		return out, hygieneCredentialError(connection, "Connection unavailable or not granted to this project")
	}
	if err != nil {
		return out, err
	}
	defer release()

	path := map[string]any{"project": ref.Slug}
	if ref.Provider == "github" {
		owner, repo, _ := strings.Cut(ref.Slug, "/")
		path = map[string]any{"owner": owner, "repo": repo}
	}
	id, before, err := readHygieneSettings(ctx, token, connection, ref, path, settings)
	if err != nil {
		return out, err
	}
	out.Before, out.Enable = before, []contract.ForgeHygieneSetting{}
	for _, setting := range settings {
		if !before[string(setting)] {
			out.Enable = append(out.Enable, setting)
		}
	}
	preview := hygienePreviewToken(actor(q, ""), r, ref, id, before)
	if r.Preview {
		out.PreviewToken = &preview
		return out, nil
	}
	if preview != *r.PreviewToken {
		return out, fail(409, "The repository, selection, reason or settings changed. Preview again")
	}
	out.After = before
	var applyErr error
	if len(out.Enable) > 0 {
		applyErr = applyHygieneSettings(q, r, ref, id, connection, token, path, settings, &out)
		if applyErr != nil && maps.Equal(before, out.After) {
			return out, applyErr
		}
	}

	out.Applied = applyErr == nil
	q, ctx = keepAfterLeave(q)
	err = q.app.store.Write(ctx, q, []string{DISPATCH}, func(q *Request) error {
		project, err := projectSettingsByID(q, r.ProjectId)
		if err != nil {
			return err
		}
		waits, err := projectReadinessPlacementWaits(q, r.ProjectId, project)
		if err != nil {
			return err
		}
		// Forge readiness uses the host checks. Service access probes can cost money.
		out.ReadinessHosts, err = queueProjectHostChecks(q, r.ProjectId, "", project, waits, map[string]bool{})
		return err
	})
	if err != nil {
		out.ReadinessHosts = nil
	}
	if !slices.ContainsFunc(out.ReadinessHosts, func(h contract.ProjectReadinessHost) bool {
		return deref(h.ExecutionId) != ""
	}) {
		out.ReadinessError = ptr("No fresh readiness check was queued. Run project_readiness again after confirming an eligible host")
	} else {
		q.app.wakeDispatch()
	}
	var refusal *HTTPError
	if errors.As(applyErr, &refusal) {
		refusal.Extra = out
	}
	return out, applyErr
}

func hygienePreviewToken(actor string, r *contract.ProjectForgeHygieneApplyRequest, ref contract.RepoRef, id int64, before map[string]bool) string {
	return sha256Text(js([]any{forgeHygieneOp, actor, r.ProjectId, r.RepoId, ref, id, strings.TrimSpace(r.Reason), before}))
}

func applyHygieneSettings(q *Request, r *contract.ProjectForgeHygieneApplyRequest, ref contract.RepoRef, id int64,
	connection, token string, path map[string]any, settings []contract.ForgeHygieneSetting, out *contract.ProjectForgeHygieneApplyReply) error {
	ctx := q.ctx()
	target := "repository:" + out.Repository
	extra := auditExtra{ProjectID: &r.ProjectId, Reason: strings.TrimSpace(r.Reason)}
	wanted := maps.Clone(out.Before)
	args := map[string]any{"repository_id": id}
	for _, name := range out.Enable {
		wanted[string(name)], args[string(name)] = true, true
	}
	var attempt string
	if err := q.app.store.Write(ctx, q, nil, func(q *Request) error {
		if err := authorizeOp(q, forgeHygieneOp); err != nil {
			return err
		}
		current, err := hygieneRepo(q, r.ProjectId, r.RepoId)
		if err != nil {
			return err
		}
		if current != ref {
			return fail(409, "The repository binding changed. Preview again")
		}
		attempt, err = auditChange(q, target, "forge-hygiene-attempt", out.Before, wanted, extra)
		return err
	}); err != nil {
		return err
	}

	// Once the attempt is recorded, finish the write and confirmation even if the caller disconnects.
	q, ctx = keepAfterLeave(q)
	line := gatewayCall(ctx, token, connection, contract.HygieneEnable, args, false)
	afterID, after, readErr := readHygieneSettings(ctx, token, connection, ref, path, settings)
	if readErr == nil && afterID != id {
		readErr = fail(409, "The provider returned a different repository after the write")
	}
	if readErr != nil {
		if line.Outcome != contract.CallOutcomeOk && line.Outcome != contract.CallOutcomeUnknown {
			return hygieneCallError(connection, line)
		}
		return fail(502, "Repository settings could not be confirmed after the write. Audit attempt "+attempt+". Preview again to verify")
	}
	out.After = after
	if !maps.Equal(out.Before, after) {
		extra.Note = "Confirmed by a separate forge read after audit attempt " + attempt
		var auditID string
		if err := q.app.store.Write(ctx, q, nil, func(q *Request) (err error) {
			auditID, err = auditChange(q, target, "forge-hygiene", out.Before, after, extra)
			return err
		}); err != nil {
			return fail(502, "Repository settings changed but the confirmation audit could not be recorded. Audit attempt "+attempt)
		}
		out.AuditId = &auditID
	}
	if line.Outcome != contract.CallOutcomeOk && line.Outcome != contract.CallOutcomeUnknown {
		return hygieneCallError(connection, line)
	}
	if !maps.Equal(after, wanted) {
		return fail(502, "The forge did not confirm all selected settings. Audit attempt "+attempt+". Preview again to verify")
	}
	return nil
}

func readHygieneSettings(ctx context.Context, token, connection string, ref contract.RepoRef, path map[string]any,
	settings []contract.ForgeHygieneSetting) (int64, map[string]bool, error) {
	line := gatewayCall(ctx, token, connection, contract.HygieneRead, path, true)
	if line.Outcome != contract.CallOutcomeOk {
		return 0, nil, hygieneCallError(connection, line)
	}
	return decodeHygieneSettings(line.Output, ref, settings)
}

func decodeHygieneSettings(raw []byte, ref contract.RepoRef, settings []contract.ForgeHygieneSetting) (int64, map[string]bool, error) {
	var repo struct {
		ID         int64  `json:"id"`
		GitHubPath string `json:"full_name"`
		GitLabPath string `json:"path_with_namespace"`
	}
	if json.Unmarshal(raw, &repo) != nil || repo.ID <= 0 ||
		!(ref.Provider == "github" && strings.EqualFold(repo.GitHubPath, ref.Slug) || ref.Provider == "gitlab" && repo.GitLabPath == ref.Slug) {
		return 0, nil, fail(502, "The forge did not confirm the selected repository identity")
	}
	fields := recOf(raw)
	values := make(map[string]bool, len(settings))
	for _, setting := range settings {
		value, ok := jsonBool(fields[string(setting)])
		if !ok {
			return 0, nil, fail(502, fmt.Sprintf("The forge did not return a boolean for %s", setting))
		}
		values[string(setting)] = value
	}
	return repo.ID, values, nil
}

func hygieneCredentialError(connection, reason string) error {
	return fail(403, fmt.Sprintf("%s for %s. Configure the dedicated repository administrator or maintainer key through System > Access or connections_key_request", reason, connection))
}

func hygieneCallError(connection string, line contract.CallLine) error {
	switch deref(line.ErrorCode) {
	case "no-usable-key", "unknown-tool", "not-granted", "github-app-read-only", "key-disabled-401":
		return hygieneCredentialError(connection, "Dedicated connection is missing a usable key or settings tool")
	}
	switch line.Status {
	case 401, 403, 404:
		return hygieneCredentialError(connection, fmt.Sprintf("Repository settings access unavailable (HTTP %d)", line.Status))
	}
	return fail(502, fmt.Sprintf("Repository settings call failed through %s (HTTP %d)", connection, line.Status))
}
