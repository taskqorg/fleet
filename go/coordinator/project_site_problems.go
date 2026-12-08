package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const projectSiteProblemSource = "agent-site-access"
const approveSiteAccess = "Approve site access"

type siteAccessDecisionData struct {
	ProblemID string   `json:"problemId"`
	HumanOnly bool     `json:"humanOnly"`
	Blocker   string   `json:"blocker"`
	Keys      []string `json:"siteAccessKeys"`
}

func askProblemSiteAccess(q *Request, p db.Problem, r *contract.ProblemEscalateRequest, session string) (contract.ProblemEscalateReply, error) {
	var out contract.ProblemEscalateReply
	project := deref(p.ProjectID)
	reason := strings.TrimSpace(r.Text)
	if project == "" || p.Source == publishingBlockerSource || p.StallStage != nil || string(r.Kind) != "authority" ||
		len(r.SiteAccessTargets) == 0 || len(r.Options) > 0 || r.DeliveryAuthority != nil || reason == "" {
		return out, fail(400, "Site access needs a project Problem, authority, a reason and declared siteAccessTargets. Omit options and deliveryAuthority.")
	}
	holder := ownerEmail(q)
	if holder == "" {
		return out, fail(409, "Fleet owner unavailable")
	}
	config := agentView[siteAccessProject](projectSettingsOf(q, project))
	var keys, grants []string
	for _, id := range unique(r.SiteAccessTargets) {
		target := config.target(id)
		if target == nil {
			return out, fail(400, fmt.Sprintf("Declare site target %q in project settings before requesting its grant", id))
		}
		key, grant := siteAccessGrantRecipe(project, *target, config.Roles)
		keys, grants = append(keys, key), append(grants, grant)
	}
	// The problem_escalate write holds GLOBAL across the lookup and insertion.
	covered, err := problemSiteAccessDecision(q, p, keys)
	if err != nil {
		return out, err
	}
	if covered.ID != "" {
		var decision siteAccessDecisionData
		if err := json.Unmarshal(covered.Data, &decision); err != nil {
			return out, err
		}
		for _, key := range keys {
			if !slices.Contains(decision.Keys, key) {
				return out, fail(409, "An existing question covers part of this scope. Submit only newly requested targets.")
			}
		}
		return reusedSiteAccessDecision(q, p, covered), nil
	}
	if p.QuestionID != nil {
		open, err := q.db().ProblemQuestionOpen(q.ctx(), *p.QuestionID)
		if err != nil {
			return out, err
		}
		if open {
			return out, fail(409, "The problem already has an open escalation")
		}
	}
	task, err := q.db().ProblemLinkedTask(q.ctx(), p.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	text := "Approve managed browser access for " + project + " (" + problemCode(p.Seq) + ")?\n\n" +
		"Approval records consent only, without installing a grant, changing site permissions, or verifying readiness. " +
		"After approving, on the Fleet coordinator host (PDS18 in Fleet production), save these files with mode 0600 " +
		"in the private $FLEET_SECRET_DIR/project-browser directory (mode 0700).\n\n" + strings.Join(grants, "\n\n") +
		"\n\nKeep credentials in the private store. For managed cutover, follow docs/configuration.md#agent-site-access-configuration. " +
		"Run project_readiness for " + project + " and verify each target on an eligible host.\n\n" + reason
	by := actor(q, "fleet")
	ask := questionAsk{Kind: "operator_decision", Text: text, Options: jsonBytes([]string{approveSiteAccess, declineOwnerAction}),
		AskedBy: &by, TaskID: task.ID, ProjectID: project, SessionID: optStr(session), DirectToOwner: true,
		Data: jsonBytes(siteAccessDecisionData{ProblemID: p.ID, HumanOnly: true, Blocker: "access", Keys: keys})}
	return createProblemDecision(q, p, ask, holder)
}

func siteAccessGrantRecipe(project string, target contract.AgentSiteTarget, roles rawObject) (string, string) {
	target.Roles = slices.Clone(target.Roles)
	slices.Sort(target.Roles)
	profiles := make(map[string]string, len(target.Roles))
	for _, role := range target.Roles {
		profiles[role] = rawText(roles[role])
	}
	key := sha256Text(canonical(struct {
		Target   contract.AgentSiteTarget
		Profiles map[string]string
	}{target, profiles}))
	recipe := fmt.Sprintf("%s.%s.grant.json\ntarget = %s\nprofiles = %s\nSet generation to a fresh random value of at least 32 characters.",
		project, target.Id, canonical(target), canonical(profiles))
	if target.Scope == contract.AgentSiteAccessScopeVerifyReadOnly {
		recipe += " Set siteReadOnly to true only after a site-side principal or policy enforces read-only access."
	}
	switch target.AuthKind {
	case contract.AgentSiteAuthKindCloudflareAccess:
		recipe += " Set accessFile to the private credential filename in the same directory. In headers, map CF-Access-Client-Id and CF-Access-Client-Secret to the variable names in that mode-0600 file."
	case contract.AgentSiteAuthKindVerificationHeader:
		recipe += " Set accessFile to the private credential filename in the same directory. In headers, map the site's single verification header to its variable name in that mode-0600 file."
	case contract.AgentSiteAuthKindNone:
		recipe += " Omit accessFile and headers."
	}
	return key, recipe
}

func problemSiteAccessDecision(q *Request, p db.Problem, keys []string) (db.Question, error) {
	if keys == nil {
		keys = []string{}
	}
	row, err := q.db().ProblemSiteAccessDecision(q.ctx(), db.ProblemSiteAccessDecisionParams{
		ProjectID: deref(p.ProjectID), ProblemID: p.ID, Keys: keys, Approval: approveSiteAccess,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return row, err
}

func reusedSiteAccessDecision(q *Request, p db.Problem, row db.Question) contract.ProblemEscalateReply {
	return contract.ProblemEscalateReply{Problem: problemOut(q, p), QuestionId: row.ID, Reused: ptr(true)}
}

func (a *App) reconcileProjectSiteProblems(ctx context.Context) error {
	return a.store.Write(ctx, nil, []string{"problems:" + projectSiteProblemSource}, func(q *Request) error {
		heads, err := headTexts(q, "project")
		if err != nil {
			return err
		}
		held, err := q.db().ProblemsOpenOfSource(q.ctx(), projectSiteProblemSource)
		if err != nil {
			return err
		}
		active := map[string]bool{}
		loadedHosts := false
		var hosts []projectSetupHost
		now := nowMs()
		for _, head := range heads {
			project := agentView[siteAccessProject](projectHeadSettings(head.id, head.text))
			if project.Config == nil || project.Config.Mode != contract.AgentSiteAccessModeWeb {
				continue
			}
			if !loadedHosts {
				loadedHosts = true
				hosts, err = projectSetupHosts(q, now)
				if err != nil {
					return err
				}
			}
			check, access := projectSiteSetup(q, head.id, project, hosts, now)
			if len(access.Targets) == 0 {
				access.Targets = []contract.ProjectSiteAccessTarget{{TargetId: "-", State: check.State, ReasonCode: check.ReasonCode, NextAction: check.NextAction}}
			}
			for _, target := range access.Targets {
				if target.State == contract.ProjectSetupCheckStateReady {
					continue
				}
				cause := "problem:agent-site-access:" + head.id + ":" + target.TargetId
				active[cause] = true
				if target.State != contract.ProjectSetupCheckStateMissing && target.State != contract.ProjectSetupCheckStateBlocked {
					continue // An unresolved check does not open or clear a finding.
				}
				text := projectSiteProblemText(target)
				open, err := q.db().ProblemOpenGet(q.ctx(), cause)
				if errors.Is(err, pgx.ErrNoRows) {
					p := Problem{Cause: cause, ProjectID: head.id, Rule: "R-PROJECT-SITE-ACCESS", Text: text}
					err = problemRaise(q, projectSiteProblemSource, p)
				} else if err == nil && open.Text != text {
					err = q.db().ProblemObserve(q.ctx(), db.ProblemObserveParams{ID: open.ID, Text: &text})
				}
				if err != nil {
					return err
				}
			}
		}
		var closed []string
		for _, p := range held {
			if !active[p.Cause] {
				closed = append(closed, p.ID)
			}
		}
		return problemsCloseIDs(q, closed, "cleared")
	})
}

func projectSiteProblemText(target contract.ProjectSiteAccessTarget) string {
	if target.TargetId == "-" {
		return "Agent Site Access needs a live site target."
	}
	subject := fmt.Sprintf("Agent Site Access for %s", target.Origin)
	switch target.ReasonCode {
	case "credential_expired":
		return subject + " needs credential rotation. The credential has expired."
	case "credential_unavailable":
		return subject + " needs a credential in the private store."
	case "grant_missing", "grant_invalid", "grant_does_not_match":
		return subject + " needs an owner-approved grant for this target."
	case "browser_environment_missing":
		return subject + " needs a browser-enabled environment."
	case "auth_rejected":
		return subject + " was refused by the site."
	case "identity_mismatch":
		return subject + " returned a different application identity."
	default:
		return subject + " needs another readiness check."
	}
}
