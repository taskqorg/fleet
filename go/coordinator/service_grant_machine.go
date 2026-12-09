package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func serviceGrantRequestedScope(q *Request, r *contract.ServiceGrantAskRequest) (string, []string, bool, error) {
	role := firstString(deref(r.Role), "viewer")
	managed := r.Role != nil || r.ProjectIds != nil || r.AllProjects != nil
	if !managed {
		return role, nil, false, nil
	}
	if role != "viewer" && role != "operator" {
		return "", nil, false, fail(400, "Machine role must be viewer or operator")
	}
	all := isTrue(r.AllProjects)
	ids := append([]string{}, r.ProjectIds...)
	if all && len(ids) != 0 {
		return "", nil, false, fail(400, "Choose named projects or all projects")
	}
	if !all && len(ids) == 0 {
		ids = append(ids, r.ProjectId)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if all && !fullAccess(q.person) && !hasAllProjects(q.person) {
		return "", nil, false, fail(403, "Requesting all projects requires access to all projects")
	}
	for _, id := range ids {
		if !idPattern.MatchString(id) {
			return "", nil, false, fail(400, "Expected named project IDs")
		}
		if !mayAccessProjectID(q.person, id) {
			return "", nil, false, fail(404, "Unknown project")
		}
		if _, err := projectSettingsByID(q, id); err != nil {
			return "", nil, false, err
		}
	}
	return role, ids, all, nil
}

type machineEnrollmentDecision struct {
	MachineEnrollment *contract.MachineEnrollmentCard `json:"machineEnrollment"`
	Choices           []string                        `json:"choices"`
}

func machineEnrollmentOf(options []byte) machineEnrollmentDecision {
	var decision machineEnrollmentDecision
	_ = json.Unmarshal(options, &decision)
	return decision
}

func machineGrantApproval(name, role string, ids []string, all bool, reason string) contract.MachineEnrollmentCard {
	scope := strings.Join(ids, ", ")
	if all {
		scope = "All projects, including Fleet and future projects"
	}
	authority := "Read work in the approved projects."
	label := "Viewer"
	if role == "operator" {
		label = "Operator"
		authority = "Manage scoped tasks, message task conversations, answer technical questions and accept eligible results. Human-only answers, design and product decisions, people, settings, connections, credentials and other identities’ triggers remain restricted."
	}
	return contract.MachineEnrollmentCard{Title: fmt.Sprintf("Enroll %s as %s?", name, label), Scope: scope, Authority: authority, Reason: reason}
}

func machineEnrollmentOptions(card contract.MachineEnrollmentCard) []byte {
	return jsonBytes(machineEnrollmentDecision{&card, []string{"Approve enrollment", "Decline", designRework}})
}

func machineGrantConversation(q *Request, project string) (*string, error) {
	role := "pm"
	profile := firstString(presetSettingsOf(projectSettingsOf(q, project)).Roles[role], role)
	id, err := q.db().ServiceGrantPMConversation(q.ctx(), db.ServiceGrantPMConversationParams{ProjectID: &project, Profile: profile})
	if err == nil {
		return &id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	// A project without a configured PM can still put an addressed enrollment in the owner's inbox.
	if q.person == nil || !q.person.Owner || roleProfile(q, profile) == nil {
		return nil, nil
	}
	req := contract.SessionStartRequest{ProjectId: &project, Role: &role, ProfileId: &profile, RequestId: ptr("machine-access-approval")}
	sub := *q
	sub.body = jsonBytes(req)
	session, err := sessionStart(&sub, &req)
	if err != nil {
		return nil, err
	}
	return &session.SessionId, nil
}

func serviceGrantSecretFile(g db.ServiceGrant) (string, error) {
	root := os.Getenv("FLEET_SECRET_DIR")
	if root == "" || !serviceGrantName.MatchString(g.Name) || !serviceGrantUUID.MatchString(deref(g.QuestionID)) {
		return "", errors.New("Fleet's protected machine credential store is unavailable")
	}
	return filepath.Join(root, "machine-access", *g.QuestionID), nil
}

func serviceGrantTake(q *Request, r *contract.ServiceGrantTakeRequest) (contract.ServiceGrantTakeReply, error) {
	var out contract.ServiceGrantTakeReply
	if err := serviceGrantOwner(q); err != nil {
		return out, err
	}
	if q.agent != "" {
		return out, fail(403, "Service credential values cannot enter model context")
	}
	g, err := serviceGrantManagedLock(q, r.Name)
	if err != nil {
		return out, err
	}
	if g.CredentialsTakenAt != nil {
		return out, fail(409, "The credentials were already taken")
	}
	if !serviceGrantAdmits(g, time.Now()) {
		return out, fail(409, "The machine must have a verified, active enrollment")
	}
	file, err := serviceGrantSecretFile(g)
	if err != nil {
		return out, fail(409, err.Error())
	}
	token, err := readMachineGrantToken(file)
	if err != nil || token.ID != deref(g.TokenID) || token.ClientID != deref(g.ClientID) || token.ClientSecret == "" {
		return out, fail(409, "The credential is unavailable. Revoke and re-enroll the machine to obtain a new credential.")
	}
	if err := q.db().ServiceGrantTaken(q.ctx(), g.Name); err != nil {
		return out, err
	}
	if err := audit(q, "service-grant:"+g.Name, "credentialsTaken", false, true, auditExtra{ProjectID: &g.ProjectID}); err != nil {
		return out, err
	}
	if err := q.db().ServiceGrantChange(q.ctx(), g.Name); err != nil {
		return out, err
	}
	if g.CheckStartedAt == nil || !g.NextAttemptAt.After(time.Now()) {
		if err := serviceGrantQueueNow(q, g.Name); err != nil {
			return out, err
		}
	}
	afterCommit(q, func() { _ = removeMachineCredentials(file) })
	return contract.ServiceGrantTakeReply{ClientId: token.ClientID, ClientSecret: token.ClientSecret}, nil
}

func serviceGrantManagedLock(q *Request, name string) (db.ServiceGrant, error) {
	if !serviceGrantName.MatchString(name) {
		return db.ServiceGrant{}, fail(400, "Expected a fleet-machine- name")
	}
	g, err := q.db().ServiceGrantLock(q.ctx(), name)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && g.ProjectIds == nil) {
		return g, fail(404, "Unknown managed machine grant")
	}
	return g, err
}

func serviceGrantRevoke(q *Request, r *contract.ServiceGrantRevokeRequest) (contract.ServiceGrantRevokeReply, error) {
	var out contract.ServiceGrantRevokeReply
	if err := serviceGrantOwner(q); err != nil {
		return out, err
	}
	g, err := serviceGrantManagedLock(q, r.Name)
	if err != nil {
		return out, err
	}
	if g.RevokedAt != nil {
		return serviceGrantView(q, g, nil)
	}
	if g.ApprovedAt == nil {
		return out, fail(409, "Only approved machine grants can be revoked")
	}
	d := q.db()
	if err := d.ServiceGrantRevoke(q.ctx(), g.Name); err != nil {
		return out, err
	}
	if g.AdoptedAt != nil {
		if err := d.ServiceGrantDropPerson(q.ctx(), g.Name); err != nil {
			return out, err
		}
		if err := d.ServiceGrantRevokeRunTokens(q.ctx(), &g.Name); err != nil {
			return out, err
		}
		afterCommit(q, func() {
			q.app.setMachinePerson(g, false)
			schedulePublish(q.ctx(), "machine-grant-revoked")
		})
	}
	if a, active, err := serviceGrantActive(q, g.Name); err != nil {
		return out, err
	} else if active {
		if err := serviceGrantFinishRenewal(q, g, a, "revoked", "The owner revoked this identity", nil); err != nil {
			return out, err
		}
	}
	if err := audit(q, "service-grant:"+g.Name, "revoked", false, true, auditExtra{ProjectID: &g.ProjectID}); err != nil {
		return out, err
	}
	if g.CheckStartedAt == nil || !g.NextAttemptAt.After(time.Now()) {
		if err := serviceGrantQueueNow(q, g.Name); err != nil {
			return out, err
		}
	}
	if err := d.ServiceGrantChange(q.ctx(), g.Name); err != nil {
		return out, err
	}
	g, err = d.ServiceGrantLock(q.ctx(), g.Name)
	if err != nil {
		return out, err
	}
	return serviceGrantView(q, g, nil)
}

func serviceGrantRestore(q *Request, g db.ServiceGrant, previousQuestionID, requestID string) (contract.ServiceGrantStatusReply, error) {
	var none contract.ServiceGrantStatusReply
	if !serviceGrantUUID.MatchString(previousQuestionID) || !serviceGrantReceipt.MatchString(requestID) {
		return none, fail(400, "Restore needs the previous enrollment question and a stable request ID")
	}
	if g.ProjectIds == nil {
		return none, fail(409, "Only a managed machine grant can be restored")
	}
	if g.RequestID == requestID && g.QuestionID != nil && g.ApprovedAt != nil {
		decision, err := q.db().TaskQuestion(q.ctx(), *g.QuestionID)
		if err != nil {
			return none, err
		}
		if jsonPathString(decision.Data, "restoredFrom") == previousQuestionID {
			return serviceGrantView(q, g, nil)
		}
		return none, fail(409, "That request ID belongs to another enrollment decision")
	}
	if deref(g.QuestionID) != previousQuestionID || g.CleanedAt == nil || g.RevokedAt == nil || g.RequestID == requestID {
		return none, fail(409, "Restore needs the matching revoked machine after Cloudflare cleanup")
	}
	asked, err := serviceGrantAskFrom(q, &contract.ServiceGrantAskRequest{
		ProjectId: g.ProjectID, Name: g.Name, RequestId: requestID, Role: &g.Role,
		ProjectIds: g.ProjectIds, AllProjects: &g.AllProjects, Reason: "The Fleet owner approved restoration in System › Access.",
	}, previousQuestionID)
	if err != nil {
		return none, err
	}
	if _, err := answerQuestion(q, deref(asked.QuestionId), "Approve enrollment", q.person.Email, nil); err != nil {
		return none, err
	}
	fresh, err := q.db().ServiceGrantLock(q.ctx(), g.Name)
	if err != nil {
		return none, err
	}
	return serviceGrantView(q, fresh, nil)
}

func serviceGrantAdmits(g db.ServiceGrant, now time.Time) bool {
	return g.ProjectIds != nil && g.ApprovedAt != nil && g.AdoptedAt != nil && g.RevokedAt == nil &&
		g.ExpiresAt != nil && g.ExpiresAt.After(now) && g.ProviderCheck != nil && *g.ProviderCheck == "" &&
		g.BindingCheck != nil && *g.BindingCheck == ""
}

func machineProjectGrants(g db.ServiceGrant) []personGrant {
	if g.AllProjects {
		return []personGrant{{Kind: "project", ID: "*"}}
	}
	out := make([]personGrant, 0, len(g.ProjectIds))
	for _, id := range g.ProjectIds {
		out = append(out, personGrant{Kind: "project", ID: id})
	}
	return out
}

func serviceGrantManagedBinding(q *Request, g db.ServiceGrant, clientID string) (string, error) {
	if clientID == "" || clientID != deref(g.ClientID) || q.app.peopleSnapshot().byEmail[g.Name] != nil {
		return "Fleet's roster conflicts with the approved machine identity", nil
	}
	p, err := resolveRosterAccess(q.ctx(), q.tx, g.Name, false)
	if err != nil {
		var e *HTTPError
		if errors.As(err, &e) && e.Code == 403 {
			return "The machine is absent from Fleet's roster", nil
		}
		return "", err
	}
	expected := machineProjectGrants(g)
	if p.Owner || !slices.Equal(p.Roles, []string{g.Role}) || len(p.Grants) != len(expected) {
		return "Fleet's effective machine access differs from the approved role and scope", nil
	}
	for _, grant := range expected {
		if !slices.Contains(p.Grants, grant) {
			return "Fleet's effective machine access differs from the approved role and scope", nil
		}
	}
	return "", nil
}

// Managed grants join the immutable roster snapshot for dispatch and agent binding. Request authorization still
// resolves the exact grant and effective roster in its transaction.
func (a *App) setMachinePerson(g db.ServiceGrant, active bool) {
	for {
		prior := a.machinePeople.Load()
		next := &peopleSnapshot{byEmail: map[string]*Person{}}
		if prior != nil {
			for k, p := range prior.byEmail {
				next.byEmail[k] = p
			}
		}
		if active {
			next.byEmail[g.Name] = &Person{Email: g.Name, Name: g.Name, Roles: []string{g.Role},
				AccessCommonName: deref(g.ClientID), Grants: machineProjectGrants(g), MachineProjects: g.ProjectIds}
		} else {
			delete(next.byEmail, g.Name)
		}
		if a.machinePeople.CompareAndSwap(prior, next) {
			return
		}
	}
}

func (a *App) loadMachinePeople(ctx context.Context) error {
	return a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().ServiceGrantList(ctx)
		if err != nil {
			return err
		}
		for _, grant := range rows {
			if serviceGrantAdmits(grant, time.Now()) {
				a.setMachinePerson(grant, true)
			}
		}
		return nil
	})
}
