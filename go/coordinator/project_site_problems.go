package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

const projectSiteProblemSource = "agent-site-access"
const approveSiteAccess = "Approve site access"

type siteAccessDecisionData struct {
	ProblemID string   `json:"problemId"`
	Keys      []string `json:"siteAccessKeys"`
	// Targets names what Keys stand for, in the same order (project/target).
	Targets []string `json:"siteAccessTargets,omitempty"`
	// Grants names the targets (project/target) that the approval itself opens.
	Grants []string `json:"siteAccessGrants,omitempty"`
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
	var keys, asked, manual, refs, opened, projects []string
	for _, ref := range unique(r.SiteAccessTargets) {
		of, id, named := strings.Cut(ref, "/")
		if !named {
			of, id = project, ref
		}
		// One card can cover several projects, for a caller who works in all of them. A run stays in its own.
		if of != project && (q.agent != "" || q.hubFleet != nil || !mayAccessProjectID(q.person, of)) {
			return out, fail(403, "Only a person with access to project "+of+" asks for its sites here")
		}
		config := agentView[siteAccessProject](projectSettingsOf(q, of))
		target := config.target(id)
		if target == nil {
			return out, fail(400, fmt.Sprintf("Declare site target %q in the settings of project %s before requesting its grant", id, of))
		}
		key, recipe := siteAccessGrantRecipe(of, *target, config.Roles)
		if slices.Contains(keys, key) {
			continue
		}
		keys, asked, projects = append(keys, key), append(asked, of+"/"+id), append(projects, of)
		by, line, err := siteAccessOffer(of, *target)
		switch {
		case err != nil:
			return out, err
		case by == "owner":
			manual = append(manual, line+recipe)
		default:
			refs, opened = append(refs, of+"/"+id), append(opened, line)
		}
	}
	projects = unique(projects)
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
	text := "Approve managed browser access for " + strings.Join(projects, ", ") + " (" + problemCode(p.Seq) + ")?\n\n"
	if len(opened) > 0 {
		text += "Your approval opens these sites, with nothing left to install:\n\n" + strings.Join(opened, "\n") +
			"\n\nThere is no end date. To take a site back, revoke its grant under Access in the project's setup. New passes stop at once; a pass already handed out ends within 24 hours.\n\n"
	}
	if len(manual) > 0 {
		text += "For the grants below, approval records consent only, without installing a grant, changing site permissions, or verifying readiness. " +
			"After approving, on the Fleet coordinator host (PDS18 in Fleet production), save these files with mode 0600 " +
			"in the private $FLEET_SECRET_DIR/project-browser directory (mode 0700).\n\n" + strings.Join(manual, "\n\n") +
			"\n\nKeep credentials in the private store. For managed cutover, follow docs/configuration.md#agent-site-access-configuration. " +
			"Run project_readiness and verify each target on an eligible host.\n\n"
	}
	text += reason
	by := actor(q, "fleet")
	ask := questionAsk{Kind: "operator_decision", Text: text, Options: jsonBytes([]string{approveSiteAccess, declineOwnerAction}),
		AskedBy: &by, TaskID: task.ID, ProjectID: project, SessionID: optStr(session),
		Data: jsonBytes(siteAccessDecisionData{ProblemID: p.ID, Keys: keys, Targets: asked, Grants: refs})}
	return createProblemDecision(q, p, ask, holder)
}

// siteAccessOffer: by is "fleet" when the owner's approval itself opens the target, and line says in plain words what he
// allows. It is "owner" for a target whose grant stays a file he installs. The error names what is missing before anyone
// can approve.
func siteAccessOffer(project string, target contract.AgentSiteTarget) (by, line string, err error) {
	ref := project + "/" + target.Id
	if _, err := os.Lstat(siteGrantPath(secretDir(), project, target.Id)); !errors.Is(err, os.ErrNotExist) {
		return "owner", "A grant file for " + ref + " exists. Fleet does not change it; keep or replace it yourself.\n", nil
	}
	may := "may act there, not only look"
	if target.Scope == contract.AgentSiteAccessScopeVerifyReadOnly {
		may = "are to only look (not enforced by the site)"
	}
	as := "They open it like any visitor, without signing in."
	switch target.AuthKind {
	case contract.AgentSiteAuthKindVerificationHeader:
		return "owner", "", nil
	case contract.AgentSiteAuthKindCloudflareAccess:
		token, missing := siteAccessToken(secretDir(), project, target)
		if missing != "" {
			return "", "", fail(409, "Site access for "+ref+" cannot be approved yet. "+missing+".")
		}
		if missing := siteTokenShared(secretDir(), project, target.Id, token.ClientId); missing != "" {
			return "", "", fail(409, "Site access for "+ref+" cannot be approved yet. "+missing+".")
		}
		if fleetCaptureSite(project, target) {
			as = "They sign in as site-agents using Fleet's existing private grant."
		} else {
			as = fmt.Sprintf("They sign in with this site's own Access token (client ID %s), and the site must answer %s = %q.",
				token.ClientId, deref(target.Probe.IdentityField), deref(target.ExpectedIdentity))
		}
	}
	return "fleet", fmt.Sprintf("- %s (%s): %s runs %s. %s", target.Origin, ref,
		strings.Join(slices.Sorted(slices.Values(target.Roles)), " and "), may, as), nil
}

// grantApprovedSites opens the targets of an approved card in the answer's own transaction: one ready access grant each,
// which replaces the target's earlier one. The owner approved exact settings, so a target that changed since refuses the
// answer.
func grantApprovedSites(q *Request, cur db.Question) error {
	var decision siteAccessDecisionData
	if err := json.Unmarshal(cur.Data, &decision); err != nil {
		return err
	}
	for _, ref := range decision.Grants {
		project, id, _ := strings.Cut(ref, "/")
		config := agentView[siteAccessProject](projectSettingsOf(q, project))
		target := config.target(id)
		changed := fail(409, "The site settings or grant of "+ref+" changed after this question was asked. Decline it; the site can then be asked for again.")
		if target == nil {
			return changed
		}
		by, line, err := siteAccessOffer(project, *target)
		if err != nil {
			return err
		}
		key, _ := siteAccessGrantRecipe(project, *target, config.Roles)
		if by != "fleet" || !slices.Contains(decision.Keys, key) {
			return changed
		}
		old, err := q.db().AccessGrantOfSite(q.ctx(), db.AccessGrantOfSiteParams{ProjectID: project, Target: id})
		if err == nil {
			err = errors.Join(accessGrantTransition(q, old.ID, "revoking"), accessGrantTransition(q, old.ID, "revoked"))
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		level := "write"
		if target.Scope == contract.AgentSiteAccessScopeVerifyReadOnly {
			level = "read"
		}
		grant := "grant:" + newID()
		if err := accessGrantInsert(q, db.AccessGrantInsertParams{ID: grant, ProjectID: project, Kind: "site", Level: level,
			RequestID: "site-access:" + cur.ID + ":" + id, AskedBy: deref(cur.AskedBy), QuestionID: &cur.ID,
			Payload: jsonBytes(accessGrantPayload{Scope: contract.AccessScope{Target: &id}, Reason: strings.TrimPrefix(line, "- "), SiteKey: key})}); err != nil {
			return err
		}
		if err := accessGrantTransition(q, grant, "ready"); err != nil {
			return err
		}
	}
	return nil
}

func siteGrantProfiles(target contract.AgentSiteTarget, roles rawObject) map[string]string {
	profiles := make(map[string]string, len(target.Roles))
	for _, role := range target.Roles {
		profiles[role] = rawText(roles[role])
	}
	return profiles
}

func siteAccessGrantRecipe(project string, target contract.AgentSiteTarget, roles rawObject) (string, string) {
	target = siteCredentialTarget(target)
	target.Roles = slices.Clone(target.Roles)
	slices.Sort(target.Roles)
	profiles := siteGrantProfiles(target, roles)
	key := sha256Text(canonical(struct {
		Project  string
		Target   contract.AgentSiteTarget
		Profiles map[string]string
	}{project, target, profiles}))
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

// problemSiteAccessDecision: the question that already covers keys: an open one, or an approved one while every target it
// is asked for has a grant in force. Access that ended or was never installed is asked for again. Without keys it is the
// approved question of the Problem itself.
func problemSiteAccessDecision(q *Request, p db.Problem, keys []string) (db.Question, error) {
	if keys == nil {
		keys = []string{}
	}
	row, err := q.db().ProblemSiteAccessDecision(q.ctx(), db.ProblemSiteAccessDecisionParams{
		ProjectID: deref(p.ProjectID), ProblemID: p.ID, Keys: keys, Approval: approveSiteAccess,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Question{}, nil
	}
	if err != nil || row.State == db.QuestionStateOpen {
		return row, err
	}
	var decision siteAccessDecisionData
	if err := json.Unmarshal(row.Data, &decision); err != nil {
		return row, err
	}
	stands := len(decision.Targets) == len(decision.Keys)
	for i, key := range decision.Keys {
		if stands && (len(keys) == 0 || slices.Contains(keys, key)) {
			stands = siteGrantInForce(q, decision.Targets[i])
		}
	}
	if !stands {
		return db.Question{}, nil
	}
	return row, nil
}

func siteGrantInForce(q *Request, ref string) bool {
	project, id, _ := strings.Cut(ref, "/")
	config := agentView[siteAccessProject](projectSettingsOf(q, project))
	target := config.target(id)
	return target != nil && siteAccessGrantOf(q, project, *target, config.Roles, nowMs()).reason == ""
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
			project := agentView[siteAccessProject](withResolvedRoles(q, projectHeadSettings(head.id, head.text)))
			if project.Config == nil || project.Config.Mode != contract.AgentSiteAccessModeWeb ||
				len(project.Config.Targets) == 0 && ambientSiteAccess(head.id, project.Config) == nil {
				continue
			}
			if !loadedHosts {
				loadedHosts = true
				hosts, err = projectSetupHosts(q, now)
				if err != nil {
					return err
				}
			}
			access := projectSiteSetup(q, head.id, project, hosts, now)
			if len(access.Targets) == 0 {
				none := contract.ProjectSiteAccessTarget{TargetId: "-", State: contract.ProjectSetupCheckStateUnknown, ReasonCode: "applicability_unknown"}
				switch {
				case project.Config == nil:
				case project.Config.Mode == contract.AgentSiteAccessModeNotAWebApp:
					none.State, none.ReasonCode = contract.ProjectSetupCheckStateNotApplicable, "not_a_web_app"
				default:
					none.State, none.ReasonCode, none.NextAction = contract.ProjectSetupCheckStateMissing, "target_missing", ptr("configure")
				}
				access.Targets = []contract.ProjectSiteAccessTarget{none}
			}
			for _, target := range access.Targets {
				ends := target.ExpiresAt != nil && *target.ExpiresAt <= now+serviceGrantRenewBefore.Milliseconds()
				if target.State == contract.ProjectSetupCheckStateReady && !ends {
					continue
				}
				cause := "problem:agent-site-access:" + head.id + ":" + target.TargetId
				active[cause] = true
				if !ends && target.State != contract.ProjectSetupCheckStateMissing && target.State != contract.ProjectSetupCheckStateBlocked {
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
	case "verified", "target_unverified": // it works, or no host has checked it: the finding is its end
		return fmt.Sprintf("%s ends on %s. The owner renews the credential and writes the new end into its grant file, which only the owner changes.",
			subject, time.UnixMilli(valueOr(target.ExpiresAt)).UTC().Format(time.DateOnly))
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
