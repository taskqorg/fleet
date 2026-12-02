package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"fleet/coordinator/db"
)

const machineGrantProviderTag = "fleet_machine_enrollment"

type machineGrantWork struct {
	account, application, token, policy, client, problem string
	observation                                          serviceGrantObservation
	next, submitted                                      string
	refused, cleaned, credentialsRemoved, cleanupOnly    bool
}

func readMachineGrantToken(file string) (cfServiceToken, error) {
	var token cfServiceToken
	data, err := os.ReadFile(file)
	if err != nil {
		return token, err
	}
	err = json.Unmarshal(data, &token)
	return token, err
}

func machineGrantWorkCall(ctx context.Context, app *App, g db.ServiceGrant, create string) machineGrantWork {
	out := machineGrantWork{account: deref(g.AccountID), application: deref(g.ApplicationID),
		token: deref(g.TokenID), policy: deref(g.PolicyID), client: deref(g.ClientID), submitted: create}
	file, err := serviceGrantSecretFile(g)
	if err != nil {
		out.problem, out.refused = err.Error(), create != ""
		return out
	}
	if g.CredentialsRemovedAt == nil && (g.RevokedAt != nil || g.CredentialsTakenAt != nil) && create == "" {
		out.cleanupOnly = g.RevokedAt == nil
		if err := removeMachineCredentials(file); err != nil {
			out.problem = "Fleet could not remove the pending machine credential from its protected store"
			return out
		}
		out.credentialsRemoved = true
		if out.cleanupOnly {
			return out
		}
	}
	cf, err := cloudflareAccountFromEnv()
	if err != nil || cf == nil || (out.account != "" && out.account != cf.account) {
		out.problem, out.refused = "Fleet's protected Cloudflare account authority is unavailable or changed", create != ""
		return out
	}
	out.account = cf.account
	switch {
	case g.RevokedAt != nil:
		out.problem = machineGrantClean(ctx, cf, g, &out)
		out.cleaned = out.problem == ""
	case create == "token":
		machineGrantCreateToken(ctx, app, cf, g, file, &out)
	case create == "policy":
		machineGrantCreatePolicy(ctx, app, cf, g, &out)
	default:
		out.problem = machineGrantProvision(ctx, cf, g, file, &out)
	}
	return out
}

func removeMachineCredentials(file string) error {
	for _, path := range []string{file, file + ".tmp"} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func machineGrantProvision(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant, file string, out *machineGrantWork) string {
	if problem := machineGrantApplication(ctx, cf, out); problem != "" {
		return problem
	}
	if problem := machineGrantToken(ctx, cf, g, file, out); problem != "" || out.next != "" {
		return problem
	}
	if problem := machineGrantPolicy(ctx, cf, g, out, true); problem != "" || out.next != "" {
		return problem
	}
	return machineGrantObserve(ctx, cf, g, out)
}

func machineGrantObserve(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant, out *machineGrantWork) string {
	g.AccountID, g.ApplicationID, g.TokenID, g.PolicyID, g.ClientID =
		&out.account, &out.application, &out.token, &out.policy, &out.client
	out.observation = serviceGrantObserveProvider(ctx, cf, g)
	return out.observation.provider
}

func machineGrantApplication(ctx context.Context, cf *cloudflareAccountAPI, out *machineGrantWork) string {
	apps, err := serviceGrantList[serviceGrantApp](ctx, cf, "/apps", cfPermApps, nil)
	if err != nil {
		return serviceGrantCFProblem(err, "applications")
	}
	appID := ""
	for _, app := range apps {
		if serviceGrantUUID.MatchString(app.ID) && serviceGrantExactApp(app, app.ID) {
			if appID != "" {
				return "Cloudflare returned multiple applications for Fleet's Access audience"
			}
			appID = app.ID
		}
	}
	if appID == "" || (out.application != "" && out.application != appID) {
		return "Cloudflare did not return the exact Fleet Access application"
	}
	out.application = appID
	return ""
}

func machineGrantToken(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant, file string, out *machineGrantWork) string {
	token, err := readMachineGrantToken(file)
	if err == nil {
		if token.Name != g.Name || !serviceGrantUUID.MatchString(token.ID) || !serviceGrantClientID.MatchString(token.ClientID) ||
			token.ClientSecret == "" || (out.token != "" && out.token != token.ID) || (out.client != "" && out.client != token.ClientID) {
			return "Fleet's pending machine credential does not match the grant"
		}
		out.token, out.client = token.ID, token.ClientID
		return ""
	}
	if !errors.Is(err, os.ErrNotExist) || out.token != "" {
		return "Fleet cannot recover the pending machine credential. Revoke and re-enroll the grant."
	}
	tokenRow, problem := machineGrantFindToken(ctx, cf, g)
	if problem != "" {
		return problem
	}
	if tokenRow.ID != "" {
		out.token, out.client = tokenRow.ID, tokenRow.ClientID
		return "Fleet cannot recover the pending machine credential. Revoke and re-enroll the grant."
	}
	if g.TokenCreateDispatchedAt != nil {
		return "Cloudflare token creation is unconfirmed. Fleet is waiting for the exact token to appear."
	}
	out.next = "token"
	return ""
}

func machineGrantFindToken(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant) (serviceGrantToken, string) {
	var matched serviceGrantToken
	tokens, err := serviceGrantList[serviceGrantToken](ctx, cf, "/service_tokens", cfPermServiceTokens, url.Values{"name": {g.Name}})
	if err != nil {
		return matched, serviceGrantCFProblem(err, "named tokens")
	}
	for _, token := range tokens {
		if token.Name != g.Name {
			continue
		}
		if matched.ID != "" || !machineGrantOwnsToken(g, token) || !serviceGrantUUID.MatchString(token.ID) {
			return serviceGrantToken{}, "Cloudflare already has a token of this name without an exact Fleet ownership receipt"
		}
		matched = token
	}
	return matched, ""
}

func machineGrantOwnsToken(g db.ServiceGrant, token serviceGrantToken) bool {
	return g.TokenCreateDispatchedAt != nil && deref(g.QuestionID) != "" &&
		token.Tags[machineGrantProviderTag] == deref(g.QuestionID)
}

func machineGrantCreateToken(ctx context.Context, app *App, cf *cloudflareAccountAPI, g db.ServiceGrant, file string, out *machineGrantWork) {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		out.problem, out.refused = "Fleet could not prepare the protected machine credential store", true
		return
	}
	var token cfServiceToken
	body := cfTokenCreate{Name: g.Name, Duration: "8760h", Tags: map[string]string{machineGrantProviderTag: deref(g.QuestionID)}}
	if _, err := machineGrantBeginCreate(ctx, app, g, "token"); err != nil {
		out.problem = "Fleet could not confirm authorization to send the Cloudflare token creation"
		return
	}
	if err := cf.call(ctx, http.MethodPost, "/service_tokens", body, cfPermServiceTokens, &token); err != nil {
		out.problem, out.refused = serviceGrantCFProblem(err, "service token creation"), machineGrantCreateRefused(err)
		return
	}
	if token.Name != g.Name || !serviceGrantUUID.MatchString(token.ID) || !serviceGrantClientID.MatchString(token.ClientID) || token.ClientSecret == "" {
		out.problem = "Cloudflare did not confirm the new machine credential"
		return
	}
	out.token, out.client = token.ID, token.ClientID
	if err := writeFileAtomic(file, jsonBytes(token)); err != nil {
		out.problem = "Fleet could not save the pending machine credential"
	}
}

func machineGrantCreateRefused(err error) bool {
	var denied *cfDenied
	var reply *cfHTTPError
	return errors.As(err, &denied) || (errors.As(err, &reply) &&
		(reply.Status == 400 || reply.Status == 404 || reply.Status == 422 || reply.Status == 429))
}

func machineGrantPolicyName(g db.ServiceGrant) string {
	if g.PolicyCreateDispatchedAt == nil || !serviceGrantUUID.MatchString(deref(g.EnrollmentReference)) {
		return ""
	}
	return "fleet-machine-policy-" + *g.EnrollmentReference
}

func machineGrantPolicy(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant, out *machineGrantWork, create bool) string {
	if out.policy == "" && g.PolicyCreateDispatchedAt == nil {
		if create {
			out.next = "policy"
		}
		return ""
	}
	path := "/apps/" + out.application + "/policies"
	policies, err := serviceGrantList[serviceGrantPolicy](ctx, cf, path, cfPermApps, nil)
	if err != nil {
		return serviceGrantCFProblem(err, "application policies")
	}
	wantName := machineGrantPolicyName(g)
	match := ""
	for _, candidate := range policies {
		if (wantName == "" || candidate.Name != wantName) && candidate.ID != out.policy {
			continue
		}
		expect := g
		expect.PolicyID, expect.TokenID, expect.AccountID = &candidate.ID, &out.token, &out.account
		if match != "" || !serviceGrantUUID.MatchString(candidate.ID) || !serviceGrantExactPolicy(candidate, expect) ||
			(out.policy != "" && candidate.ID != out.policy) {
			return "A Cloudflare policy conflicts with the exact machine binding"
		}
		match = candidate.ID
	}
	if match != "" {
		out.policy = match
		return ""
	}
	if out.policy == "" {
		return "Cloudflare policy creation is unconfirmed. Fleet is waiting for the exact policy to appear."
	}
	return "The pinned Cloudflare policy is missing"
}

func machineGrantCreatePolicy(ctx context.Context, app *App, cf *cloudflareAccountAPI, g db.ServiceGrant, out *machineGrantWork) {
	path := "/apps/" + out.application + "/policies"
	policies, err := serviceGrantList[serviceGrantPolicy](ctx, cf, path, cfPermApps, nil)
	if err != nil {
		out.problem, out.refused = serviceGrantCFProblem(err, "application policies"), true
		return
	}
	g, err = machineGrantBeginCreate(ctx, app, g, "policy")
	if err != nil {
		out.problem = "Fleet could not confirm authorization to send the Cloudflare policy creation"
		return
	}
	name := machineGrantPolicyName(g)
	top := 0
	for _, p := range policies {
		if p.Name == name {
			out.problem = "Cloudflare already returned the reserved policy. Fleet will verify it by readback."
			return
		}
		top = max(top, p.Precedence)
	}
	body := cfPolicyCreate{Name: name, Decision: "non_identity", Precedence: top + 1,
		Include: []cfInclude{{ServiceToken: cfTokenRef{TokenID: out.token}}}}
	var policy serviceGrantPolicy
	if err := cf.call(ctx, http.MethodPost, path, body, cfPermApps, &policy); err != nil {
		out.problem, out.refused = serviceGrantCFProblem(err, "Service Auth policy creation"), machineGrantCreateRefused(err)
		return
	}
	if !serviceGrantUUID.MatchString(policy.ID) {
		out.problem = "Cloudflare did not confirm the new Service Auth policy"
		return
	}
	out.policy = policy.ID
	out.problem = machineGrantObserve(ctx, cf, g, out)
}

func machineGrantClean(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant, out *machineGrantWork) string {
	if out.token == "" {
		token, problem := machineGrantFindToken(ctx, cf, g)
		if problem != "" {
			return problem
		}
		if token.ID == "" {
			if g.TokenCreateDispatchedAt != nil {
				return "Cloudflare token creation is unconfirmed. Fleet cannot yet confirm cleanup."
			}
			return ""
		}
		out.token, out.client = token.ID, token.ClientID
	}
	if problem := machineGrantApplication(ctx, cf, out); problem != "" {
		return problem
	}
	tokenPath := "/service_tokens/" + out.token
	var token serviceGrantToken
	if err := cf.call(ctx, http.MethodGet, tokenPath, nil, cfPermServiceTokens, &token); cloudflareNotFound(err) {
		token = serviceGrantToken{}
	} else if err != nil {
		return serviceGrantCFProblem(err, "service token ownership")
	} else if token.ID != out.token || token.Name != g.Name || token.ClientID != out.client || !machineGrantOwnsToken(g, token) {
		return "Fleet could not prove ownership of the Cloudflare token for removal"
	}
	if out.policy == "" {
		if problem := machineGrantPolicy(ctx, cf, g, out, false); problem != "" {
			return problem
		}
	}
	if out.policy != "" {
		path := "/apps/" + out.application + "/policies/" + out.policy
		var policy serviceGrantPolicy
		err := cf.call(ctx, http.MethodGet, path, nil, cfPermApps, &policy)
		if !cloudflareNotFound(err) {
			if err != nil {
				return serviceGrantCFProblem(err, "Service Auth policy ownership")
			}
			g.PolicyID, g.TokenID, g.AccountID = &out.policy, &out.token, &out.account
			if !serviceGrantExactPolicy(policy, g) {
				return "Fleet could not prove ownership of the Cloudflare policy for removal"
			}
			if err := machineGrantDelete(ctx, cf, path, cfPermApps); err != nil {
				return serviceGrantCFProblem(err, "Service Auth policy removal")
			}
		}
	}
	if token.ID != "" {
		if err := machineGrantDelete(ctx, cf, tokenPath, cfPermServiceTokens); err != nil {
			return serviceGrantCFProblem(err, "service token removal")
		}
	}
	return ""
}

func machineGrantDelete(ctx context.Context, cf *cloudflareAccountAPI, path, permission string) error {
	deleted := cf.call(ctx, http.MethodDelete, path, nil, permission, nil)
	if deleted != nil && !cloudflareNotFound(deleted) {
		return deleted
	}
	err := cf.call(ctx, http.MethodGet, path, nil, permission, nil)
	if cloudflareNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("Cloudflare still returns the deleted object")
}

func cloudflareNotFound(err error) bool {
	var httpErr *cfHTTPError
	return errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound
}

func machineGrantRecord(q *Request, g db.ServiceGrant, result machineGrantWork, now time.Time, c *kitClaim) error {
	d := q.db()
	if result.credentialsRemoved {
		if err := d.ServiceGrantCredentialsRemoved(q.ctx(), g.Name); err != nil {
			return err
		}
	}
	if err := d.ServiceGrantProvisioned(q.ctx(), db.ServiceGrantProvisionedParams{Name: g.Name,
		AccountID: optStr(result.account), ApplicationID: optStr(result.application), TokenID: optStr(result.token),
		PolicyID: optStr(result.policy), ClientID: optStr(result.client), ProvisionError: optStr(result.problem)}); err != nil {
		return err
	}
	if result.refused {
		if err := d.ServiceGrantCreateRefused(q.ctx(), db.ServiceGrantCreateRefusedParams{Name: g.Name, Kind: result.submitted}); err != nil {
			return err
		}
	}
	if err := d.ServiceGrantChange(q.ctx(), g.Name); err != nil {
		return err
	}
	if g.RevokedAt != nil {
		// A revoke can commit while a provider call runs. Retain the dispatch and any receipt for cleanup.
		if result.cleaned {
			if err := d.ServiceGrantCleaned(q.ctx(), g.Name); err != nil {
				return err
			}
		} else if result.submitted != "" || result.next != "" || result.cleanupOnly {
			return serviceGrantFinishCheck(q, g.Name, now)
		}
	} else if result.problem == "" {
		switch {
		case result.cleanupOnly:
			return serviceGrantFinishCheck(q, g.Name, now)
		case result.next != "":
			g, err := d.ServiceGrantLock(q.ctx(), g.Name)
			if err != nil {
				return err
			}
			return machineGrantCall(q, g, now, c, result.next)
		case result.submitted == "token":
			g, err := d.ServiceGrantLock(q.ctx(), g.Name)
			if err != nil {
				return err
			}
			return machineGrantCall(q, g, now, c, "")
		default:
			g.ClientID = &result.client
			if err := machineGrantRegister(q, g, result.observation, now); err != nil {
				return err
			}
		}
	}
	return serviceGrantFinishCheck(q, g.Name, now.Add(serviceGrantInterval))
}

func machineGrantCall(q *Request, g db.ServiceGrant, now time.Time, c *kitClaim, create string) error {
	if err := kitSchedule(q, serviceGrantQueue, g.Name, now.Add(serviceGrantLease)); err != nil {
		return err
	}
	app := q.app
	c.Call = func(parent context.Context) any {
		ctx, cancel := context.WithDeadline(parent, now.Add(serviceGrantLease/2))
		defer cancel()
		result := machineGrantWorkCall(ctx, app, g, create)
		return serviceGrantWorkResult{sequence: g.CheckSequence, machine: &result}
	}
	return nil
}

// Persist the dispatch fence at the provider boundary. A reserved job that
// never entered this call leaves no ambiguous mutation to reconcile.
func machineGrantBeginCreate(ctx context.Context, app *App, g db.ServiceGrant, kind string) (db.ServiceGrant, error) {
	var sending db.ServiceGrant
	err := app.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		current, err := q.db().ServiceGrantLock(q.ctx(), g.Name)
		if err != nil {
			return err
		}
		if current.CheckSequence != g.CheckSequence || deref(current.QuestionID) != deref(g.QuestionID) ||
			current.CheckStartedAt == nil || !current.NextAttemptAt.After(time.Now()) || current.RevokedAt != nil ||
			(kind == "token" && current.TokenCreateDispatchedAt != nil) || (kind == "policy" && current.PolicyCreateDispatchedAt != nil) {
			return errKitSkip
		}
		var reference *string
		if kind == "policy" {
			reference = ptr(newID())
		}
		if err := q.db().ServiceGrantDispatchCreate(q.ctx(), db.ServiceGrantDispatchCreateParams{
			Name: g.Name, Kind: kind, Reference: reference,
		}); err != nil {
			return err
		}
		sending, err = q.db().ServiceGrantLock(q.ctx(), g.Name)
		return err
	})
	return sending, err
}

func machineGrantRegister(q *Request, g db.ServiceGrant, obs serviceGrantObservation, now time.Time) error {
	d := q.db()
	if q.app.peopleSnapshot().byEmail[g.Name] != nil {
		problem := "Fleet's roster conflicts with the approved machine name"
		return d.ServiceGrantObserve(q.ctx(), db.ServiceGrantObserveParams{Name: g.Name, CheckedAt: &now, BindingCheck: &problem})
	}
	if err := d.PersonUpsert(q.ctx(), db.PersonUpsertParams{Email: g.Name, Name: g.Name, Roles: []string{g.Role}}); err != nil {
		return err
	}
	for _, grant := range machineProjectGrants(g) {
		if err := d.PersonGrantInsert(q.ctx(), db.PersonGrantInsertParams{Email: g.Name, ObjectKind: grant.Kind, ObjectID: grant.ID}); err != nil {
			return err
		}
	}
	problem, err := serviceGrantManagedBinding(q, g, obs.token.ClientID)
	if err != nil {
		return err
	}
	if problem != "" {
		if err := d.ServiceGrantDropPerson(q.ctx(), g.Name); err != nil {
			return err
		}
	} else {
		afterCommit(q, func() { q.app.setMachinePerson(g, true) })
	}
	return d.ServiceGrantObserve(q.ctx(), db.ServiceGrantObserveParams{Name: g.Name, CheckedAt: &now,
		ProviderCheck: &obs.provider, BindingCheck: &problem, Adopted: problem == "",
		ClientID: g.ClientID, ExpiresAt: tstz(obs.token.ExpiresAt), ProviderLastSeenAt: tsOf(obs.token.LastSeenAt)})
}
