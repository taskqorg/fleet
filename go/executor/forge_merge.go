package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/projectpublisher"
)

// The CLIs format a provider response code as "HTTP 403", "(HTTP 403)",
// or "glab: 403 Forbidden". Never classify a bare number in a response body.
var forgeHTTPStatus = regexp.MustCompile(`(?m)(?:^HTTP(?:/[0-9.]+)? |\(HTTP |^glab: )([1-5][0-9]{2})(?:[ ):\r\n]|$)`)
var forgeLogin = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.\[\]-]{0,127}$`)

func forgeStatus(stderr string) int {
	if m := forgeHTTPStatus.FindStringSubmatch(stderr); m != nil {
		status, _ := strconv.Atoi(m[1])
		return status
	}
	return 0
}

// One window for all reads of a merge probe, made one after another. A working
// but slow provider needs seconds per read (GitLab: about 1.35 s from owner-mac,
// up to five reads). It stays below probeWait, the budget of one forge probe.
const mergeProbeWait = 20 * time.Second

func (ctx forgeContext) forgeProbeWait() time.Duration {
	if ctx.mergeProbeDeadline.IsZero() {
		return probeWait
	}
	return time.Until(ctx.mergeProbeDeadline)
}

func forgeResponse(raw []byte) (http.Header, []byte) {
	if !bytes.HasPrefix(raw, []byte("HTTP/")) {
		return nil, raw
	}
	buf := bufio.NewReader(bytes.NewReader(raw))
	reader := textproto.NewReader(buf)
	if _, err := reader.ReadLine(); err != nil {
		return nil, nil
	}
	headers, err := reader.ReadMIMEHeader()
	if err != nil {
		return nil, nil
	}
	body, _ := io.ReadAll(buf)
	return http.Header(headers), body
}

var errGitHubRulesPlanUnavailable = errors.New("HTTP 403")

func forgeRead(ctx forgeContext, cli, host, path string, out any, extra ...string) error {
	args := append([]string{"api", "--hostname", host, path}, extra...)
	raw, stderr, err := forgeRunContext(ctx.observationContext(), forgeCommand(ctx, cli, args...), ctx.forgeProbeWait())
	if err != nil {
		if status := forgeStatus(stderr); status != 0 {
			if cli == "gh" && projectpublisher.GitHubRulesPlanUnavailable(status, string(raw)+" "+stderr) {
				return errGitHubRulesPlanUnavailable
			}
			return fmt.Errorf("HTTP %d", status)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("API read timed out")
		}
		return errors.New("API read failed")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("invalid API response")
	}
	return nil
}

func (a githubAdapter) mergePermission(ctx forgeContext, base string) contract.ForgeMergePermission {
	ctx.mergeProbeDeadline = time.Now().Add(mergeProbeWait)
	var p contract.ForgeMergePermission
	var user struct{ Login string }
	raw, _, userErr := forgeRunContext(ctx.observationContext(), forgeCommand(ctx, "gh", "api", "--hostname", a.ghHost(), "--include", "user"), ctx.forgeProbeWait())
	headers, body := forgeResponse(raw)
	if userErr == nil && json.Unmarshal(body, &user) == nil && forgeLogin.MatchString(user.Login) {
		p.Actor = user.Login
	}
	var repo struct {
		FullName           string `json:"full_name"`
		DeleteSourceBranch *bool  `json:"delete_branch_on_merge"`
		Private            *bool
		Permissions        struct{ Push *bool }
	}
	if err := forgeRead(ctx, "gh", a.ghHost(), "repos/"+ctx.Repo, &repo); err != nil {
		p.Reason = "repository visibility unavailable: " + err.Error()
		return p
	}
	if !strings.EqualFold(repo.FullName, ctx.Repo) {
		p.Reason = "repository identity unverified"
		return p
	}
	p.Repository = true
	p.DeleteSourceBranch = repo.DeleteSourceBranch
	smena := base == "main" && contract.SmenaPublishingRepo(ctx.ProjectId, contract.RepoRef{Provider: "github", Host: a.ghHost(), Slug: ctx.Repo})
	p = projectpublisher.ObserveGitHubMerge(ctx.Repo, base, p, func(query string, vars map[string]any, out any) error {
		var reply struct {
			Data   json.RawMessage
			Errors []json.RawMessage
		}
		err := forgeRead(ctx, "gh", a.ghHost(), "graphql", &reply, "-f", "query="+query,
			"-f", "owner="+vars["owner"].(string), "-f", "repo="+vars["repo"].(string), "-f", "ref="+vars["ref"].(string))
		if err != nil || len(reply.Errors) != 0 || json.Unmarshal(reply.Data, out) != nil {
			return errors.New("GitHub branch query unavailable")
		}
		return nil
	}, func(path string, out any) error {
		err := forgeRead(ctx, "gh", a.ghHost(), strings.TrimPrefix(path, "/"), out)
		if smena && errors.Is(err, errGitHubRulesPlanUnavailable) {
			return json.Unmarshal([]byte("[]"), out)
		}
		return err
	})
	if p.Actor == "" {
		p.CanMerge, p.Reason = nil, "authenticated GitHub actor unavailable"
	} else if repo.Permissions.Push == nil {
		p.CanMerge, p.Reason = nil, "repository write permission unavailable"
	} else if !*repo.Permissions.Push {
		p.CanMerge, p.Reason = new(false), "actor lacks repository write access"
		if p.Rule == "" {
			p.Rule = "repository write access"
		}
	} else if p.CanMerge != nil && *p.CanMerge {
		scopes := strings.FieldsFunc(headers.Get("X-OAuth-Scopes"), func(r rune) bool { return r == ',' || r == ' ' })
		public := repo.Private != nil && !*repo.Private
		switch {
		case slices.Contains(scopes, "repo") || public && slices.Contains(scopes, "public_repo"):
		case len(scopes) == 0 || repo.Private == nil && slices.Contains(scopes, "public_repo"):
			p.CanMerge, p.Reason = nil, "publishing credential write scope unavailable"
		default:
			p.CanMerge, p.Reason = new(false), "publishing credential lacks repository write scope"
		}
	}
	return p
}

type gitLabAccess struct {
	Level      *int `json:"access_level"`
	User       int  `json:"user_id"`
	Group      int  `json:"group_id"`
	MemberRole int  `json:"member_role_id"`
	DeployKey  int  `json:"deploy_key_id"`
}

type gitLabProtection struct {
	Name  string
	Merge []gitLabAccess `json:"merge_access_levels"`
	Push  []gitLabAccess `json:"push_access_levels"`
}

// gitLabFlag is a setting that GitLab answers as null while nobody has set it, which means false. value stays nil when
// the reply lacks the field.
type gitLabFlag struct{ value *bool }

func (f *gitLabFlag) UnmarshalJSON(raw []byte) error {
	f.value = new(bool)
	return json.Unmarshal(raw, f.value) // null leaves false
}

func (a gitlabAdapter) mergePermission(ctx forgeContext, base string) contract.ForgeMergePermission {
	ctx.mergeProbeDeadline = time.Now().Add(mergeProbeWait)
	var p contract.ForgeMergePermission
	path := "projects/" + a.projPath(ctx)
	var user struct {
		ID       int
		Username string
	}
	if err := forgeRead(ctx, "glab", a.glHost(), "user", &user); err == nil && forgeLogin.MatchString(user.Username) {
		p.Actor = user.Username
	}
	var repo struct {
		PathWithNamespace    string     `json:"path_with_namespace"`
		DeleteSourceBranch   *bool      `json:"remove_source_branch_after_merge"`
		RequireGreenPipeline *bool      `json:"only_allow_merge_if_pipeline_succeeds"`
		AllowSkippedPipeline gitLabFlag `json:"allow_merge_on_skipped_pipeline"`
		Permissions          *struct {
			Project *gitLabAccess `json:"project_access"`
			Group   *gitLabAccess `json:"group_access"`
		}
	}
	if err := forgeRead(ctx, "glab", a.glHost(), path, &repo); err != nil {
		p.Reason = "repository visibility unavailable: " + err.Error()
		return p
	}
	if !strings.EqualFold(repo.PathWithNamespace, ctx.Repo) {
		p.Reason = "repository identity unverified"
		return p
	}
	p.Repository = true
	p.RequireGreenPipeline, p.AllowSkippedPipeline = repo.RequireGreenPipeline, repo.AllowSkippedPipeline.value
	p.DeleteSourceBranch = repo.DeleteSourceBranch
	var level *int
	if repo.Permissions != nil {
		access := 0
		for _, role := range []*gitLabAccess{repo.Permissions.Project, repo.Permissions.Group} {
			if role != nil && role.Level != nil {
				access = max(access, *role.Level)
			}
		}
		level = &access
	}
	var branch struct {
		Name      string
		Protected *bool
		CanPush   *bool `json:"can_push"`
	}
	err := forgeRead(ctx, "glab", a.glHost(), path+"/repository/branches/"+url.PathEscape(base), &branch)
	if err != nil || branch.Name != base || branch.Protected == nil {
		p.Reason = "GitLab target branch unavailable"
		if err != nil {
			p.Reason += ": " + err.Error()
		}
		return p
	}
	if !*branch.Protected {
		p.Rule = "unprotected branch requires Developer (30)"
		if level == nil || p.Actor == "" {
			p.Reason = "GitLab actor or role unavailable"
		} else {
			p.CanMerge = new(*level >= 30)
		}
		return a.checkTokenMergeScope(ctx, p)
	}
	p.Rule = "protected branch"
	raw, stderr, err := forgeRunContext(ctx.observationContext(), forgeCommand(ctx, "glab", "api", "--hostname", a.glHost(), "--paginate", path+"/protected_branches?per_page=100"), ctx.forgeProbeWait())
	if err != nil {
		p.Reason = "GitLab protected branch rules unavailable"
		if status := forgeStatus(stderr); status != 0 {
			p.Reason += fmt.Sprintf(": HTTP %d", status)
		} else if errors.Is(err, context.DeadlineExceeded) {
			p.Reason += ": API read timed out"
		}
		// GitLab also grants merge authority to users allowed to push to a protected branch.
		if branch.CanPush != nil && *branch.CanPush && p.Actor != "" && level != nil && *level >= 30 {
			p.Rule, p.Reason, p.CanMerge = "protected branch permits this actor to push and merge", "", new(true)
		}
		return a.checkTokenMergeScope(ctx, p)
	}
	var protections []gitLabProtection
	decoder := json.NewDecoder(bytes.NewReader(raw))
	for {
		var page []gitLabProtection
		err := decoder.Decode(&page)
		if err == io.EOF {
			break
		}
		if err != nil || page == nil {
			p.Reason = "invalid GitLab protected branches response"
			return p
		}
		protections = append(protections, page...)
	}
	return a.checkTokenMergeScope(ctx, observeGitLabProtection(p, base, user.ID, level, protections))
}

func (a gitlabAdapter) checkTokenMergeScope(ctx forgeContext, p contract.ForgeMergePermission) contract.ForgeMergePermission {
	if p.CanMerge == nil || !*p.CanMerge {
		return p
	}
	var token struct {
		Scopes         []string
		GranularScopes []json.RawMessage `json:"granular_scopes"`
	}
	err := forgeRead(ctx, "glab", a.glHost(), "personal_access_tokens/self", &token)
	switch {
	case err != nil || len(token.Scopes) == 0 || len(token.GranularScopes) > 0:
		p.CanMerge, p.Reason = nil, "publishing credential API write scope unavailable"
		if err != nil {
			p.Reason += ": " + err.Error()
		}
	case !slices.Contains(token.Scopes, "api"):
		p.CanMerge, p.Reason = new(false), "publishing credential lacks api write scope"
	}
	return p
}

func observeGitLabProtection(p contract.ForgeMergePermission, base string, user int, level *int, protections []gitLabProtection) contract.ForgeMergePermission {
	minimum, matched, unresolved, namedUser := 0, false, false, false
	for _, rule := range protections {
		// GitLab uses a case-sensitive * wildcard, including across slashes.
		pattern := "^" + strings.ReplaceAll(regexp.QuoteMeta(rule.Name), `\*`, ".*") + "$"
		if ok, _ := regexp.MatchString(pattern, base); !ok {
			continue
		}
		matched = true
		if rule.Merge == nil || rule.Push == nil {
			unresolved = true
		}
		for _, entry := range append(append([]gitLabAccess(nil), rule.Merge...), rule.Push...) {
			switch {
			case entry.DeployKey != 0:
				// The publishing API authenticates as an actor, not a deploy key.
			case entry.User != 0:
				namedUser = namedUser || entry.User == user
				unresolved = unresolved || user == 0
			case entry.Group != 0 || entry.MemberRole != 0 || entry.Level == nil:
				unresolved = true
			case *entry.Level == 0:
			case minimum == 0 || *entry.Level < minimum:
				minimum = *entry.Level
			}
		}
	}
	if !matched {
		p.Reason = "no matching GitLab protected branch rule readable"
		return p
	}
	p.Rule = "protected branch lists no eligible role"
	if minimum != 0 {
		p.Rule = "protected branch requires " + gitLabRole(minimum)
	}
	if p.Actor == "" || level == nil {
		p.Reason = "GitLab actor or role unavailable"
		return p
	}
	p.Reason = "actor has " + gitLabRole(*level)
	switch {
	case namedUser || minimum != 0 && *level >= minimum:
		p.CanMerge = new(true)
	case unresolved:
		p.Reason += ", eligibility under all protected branch rules is unknown"
	default:
		p.CanMerge = new(false)
	}
	return p
}

func gitLabRole(level int) string {
	name := map[int]string{0: "No access", 10: "Guest", 15: "Planner", 20: "Reporter", 30: "Developer", 40: "Maintainer", 50: "Owner", 60: "Administrator"}[level]
	if name == "" {
		name = "access level"
	}
	return fmt.Sprintf("%s (%d)", name, level)
}

func observeForgeMergeContext(parent context.Context, project string, repo contract.ProjectRepo, host string) contract.ForgeMergePermission {
	remote := str0(repo.Remote)
	ref, ok := contract.ParseRepoRemote(remote, str0(repo.Forge), str0(repo.Host))
	if !ok || !forgeRepoGrantedRef(ref) {
		return contract.ForgeMergePermission{Reason: "forge repository not granted to this host"}
	}
	base := firstStr(str0(repo.DefaultBranch), "main")
	if projectpublisher.Required(ref) {
		if host != projectpublisher.Executor || base != "main" {
			return contract.ForgeMergePermission{Actor: projectpublisher.Actor, Reason: "observe the App publisher on its configured host and base branch"}
		}
		ctx, cancel := context.WithTimeout(parent, mergeProbeWait)
		defer cancel()
		v := projectpublisher.ProbeMerge(ctx, ref.Slug)
		if v.MergePermission == nil {
			return contract.ForgeMergePermission{Actor: v.Actor, Reason: firstStr(v.Reason, "App merge permission observation unavailable")}
		}
		return *v.MergePermission
	}
	store := os.Getenv("FLEET_FORGE_CONFIG_DIR")
	ctx := forgeContext{ProjectId: project, Provider: ref.Provider, Host: ref.Host, Repo: ref.Slug, Remote: remote,
		Store: store, GlabStore: resolveGlabStore(store), CredentialHome: os.Getenv("HOME"),
		Home: os.TempDir(), Workdir: os.TempDir(), observation: parent}
	if !ctx.hasCredentialStore(ref.Provider) {
		return contract.ForgeMergePermission{Reason: "forge credential store missing"}
	}
	return adapterFor(ref).mergePermission(ctx, base)
}

func forgeReadinessChecksContext(ctx context.Context, project string, repo contract.ProjectRepo, host string) []contract.ReadinessCheck {
	ref, ok := contract.ParseRepoRemote(str0(repo.Remote), str0(repo.Forge), str0(repo.Host))
	// Only the publisher host can observe the App repository's merge rule, and dispatch reads it from that host
	// (mergeReadinessRoute). Any other host has nothing to report, so its readiness has no gap here.
	if ok && projectpublisher.Required(ref) && host != projectpublisher.Executor {
		return nil
	}
	p := observeForgeMergeContext(ctx, project, repo, host)
	merge := forgeMergeReadinessCheck(repo, p)
	hygiene := check(contract.CheckForgeHygiene, merge.Target, "")
	switch {
	case p.DeleteSourceBranch == nil:
		hygiene.Status = contract.CheckStatusUnknown
	case !*p.DeleteSourceBranch:
		hygiene = check(contract.CheckForgeHygiene, merge.Target, "source-branch-removal-disabled")
	}
	checks := []contract.ReadinessCheck{merge, hygiene}
	if ok && ref.Provider == "gitlab" {
		checks = append(checks, forgePipelineReadinessCheck(merge.Target, p))
	}
	return checks
}

func forgePipelineReadinessCheck(target string, p contract.ForgeMergePermission) contract.ReadinessCheck {
	if p.RequireGreenPipeline != nil && !*p.RequireGreenPipeline {
		return check(contract.CheckForgePipeline, target, "GitLab allows merging without a successful pipeline")
	}
	if p.AllowSkippedPipeline != nil && *p.AllowSkippedPipeline {
		return check(contract.CheckForgePipeline, target, "GitLab allows merging with a skipped pipeline")
	}
	if p.RequireGreenPipeline != nil && p.AllowSkippedPipeline != nil {
		return check(contract.CheckForgePipeline, target, "")
	}
	reason := p.Reason
	if p.Repository {
		var missing []string
		if p.RequireGreenPipeline == nil {
			missing = append(missing, "only_allow_merge_if_pipeline_succeeds")
		}
		if p.AllowSkippedPipeline == nil {
			missing = append(missing, "allow_merge_on_skipped_pipeline")
		}
		reason = "GitLab did not report " + strings.Join(missing, ", ")
	}
	return contract.ReadinessCheck{Check: contract.CheckForgePipeline, Target: target, Status: contract.CheckStatusUnknown,
		Reason: optStr(firstStr(reason, "GitLab pipeline merge policy unavailable"))}
}

func forgeMergeReadinessCheck(repo contract.ProjectRepo, p contract.ForgeMergePermission) contract.ReadinessCheck {
	target := contract.ForgeMergeTarget(str0(repo.Remote), firstStr(str0(repo.DefaultBranch), "main"))
	observation := "unknown"
	detail := p.Detail()
	if p.Repository {
		detail += contract.ForgeRepositoryVisible
	}
	if p.CanMerge != nil {
		if !*p.CanMerge {
			return check("forge-merge", target, contract.ForgePermissionDenied+": "+detail)
		}
		observation = "allowed"
	}
	detail = observation + ": " + detail
	if p.CanMerge == nil {
		return contract.ReadinessCheck{Check: "forge-merge", Target: target, Status: contract.CheckStatusUnknown, Reason: &detail}
	}
	status := check("forge-merge", target, "")
	status.Reason = &detail
	return status
}
