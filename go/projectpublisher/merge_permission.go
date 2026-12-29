package projectpublisher

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"fleet/contract"
)

// ObserveGitHubMerge uses the publishing credential for every branch read.
// An active ruleset can be readable even when classic protection is withheld.
func ObserveGitHubMerge(repo, branch string, p contract.ForgeMergePermission, graph func(string, map[string]any, any) error, rules func(string, any) error) contract.ForgeMergePermission {
	var active []struct{ Type string }
	rulesKnown := rules("/repos/"+repo+"/rules/branches/"+url.PathEscape(branch), &active) == nil && active != nil
	restrictedUpdate := false
	for _, rule := range active {
		switch strings.ToLower(rule.Type) {
		case "update":
			restrictedUpdate = true
		case "merge_queue":
			p.Rule = "required merge queue and repository write access"
		case "":
			rulesKnown = false
		}
	}
	if restrictedUpdate {
		p.Rule = "ruleset restricts updates"
	}

	owner, name, _ := strings.Cut(repo, "/")
	var view struct {
		Repository *struct {
			NameWithOwner string
			Ref           *struct {
				BranchProtectionRule json.RawMessage
				RefUpdateRule        *struct{ ViewerCanPush *bool }
			}
		}
	}
	const query = `query($owner:String!,$repo:String!,$ref:String!){
	  repository(owner:$owner,name:$repo){nameWithOwner ref(qualifiedName:$ref){
	    branchProtectionRule{lockBranch restrictsPushes} refUpdateRule{viewerCanPush}
	  }}
	}`
	if err := graph(query, map[string]any{"owner": owner, "repo": name, "ref": "refs/heads/" + branch}, &view); err != nil ||
		view.Repository == nil || !strings.EqualFold(view.Repository.NameWithOwner, repo) {
		p.Reason = "GitHub repository or branch protection observation unavailable"
		return p
	}
	p.Repository = true
	ref := view.Repository.Ref
	if ref == nil {
		p.Reason = "GitHub target branch unavailable"
		return p
	}
	var classic *struct {
		LockBranch      *bool
		RestrictsPushes *bool
	}
	if json.Unmarshal(ref.BranchProtectionRule, &classic) != nil || classic == nil && ref.RefUpdateRule != nil {
		p.Reason = "GitHub classic protection settings unavailable"
		return p
	}
	if classic != nil {
		if p.Rule == "" {
			p.Rule = "classic branch protection and repository write access"
		}
		if classic.LockBranch == nil || classic.RestrictsPushes == nil {
			p.Reason = "GitHub classic protection response incomplete"
			return p
		}
		if *classic.LockBranch {
			p.Rule, p.CanMerge = "locked branch", new(false)
			return p
		}
		if *classic.RestrictsPushes {
			p.Rule = "branch update allowlist"
			if ref.RefUpdateRule == nil || ref.RefUpdateRule.ViewerCanPush == nil {
				p.Reason = "GitHub viewer access to the branch update allowlist unavailable"
				return p
			}
			if !*ref.RefUpdateRule.ViewerCanPush {
				p.CanMerge = new(false)
				return p
			}
		}
	}
	switch {
	case !rulesKnown:
		p.Reason = "GitHub active branch rules unavailable"
	case restrictedUpdate:
		p.Reason = "effective ruleset bypass access unavailable"
	default:
		if p.Rule == "" {
			p.Rule = "repository write access"
		}
		p.CanMerge = new(true)
	}
	return p
}

func (g github) mergePermission(ctx context.Context, branch string) contract.ForgeMergePermission {
	p := ObserveGitHubMerge(g.token.repo.Name, branch, contract.ForgeMergePermission{Actor: Actor}, func(query string, vars map[string]any, out any) error {
		return g.graph(ctx, query, vars, out)
	}, func(path string, out any) error {
		return g.rest(ctx, http.MethodGet, path, nil, out)
	})
	var repo struct {
		FullName           string `json:"full_name"`
		DeleteSourceBranch *bool  `json:"delete_branch_on_merge"`
	}
	if err := g.rest(ctx, http.MethodGet, g.repoPath(), nil, &repo); err == nil && strings.EqualFold(repo.FullName, g.token.repo.Name) {
		p.DeleteSourceBranch = repo.DeleteSourceBranch
	}
	if g.token.permissions["contents"] != "write" || g.token.permissions["pull_requests"] != "write" {
		p.Reason, p.CanMerge = "App requires contents and pull requests write", new(false)
	}
	return p
}
