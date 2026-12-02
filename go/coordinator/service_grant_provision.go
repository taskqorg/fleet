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
	cleaned                                              bool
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

func machineGrantWorkCall(ctx context.Context, g db.ServiceGrant) machineGrantWork {
	out := machineGrantWork{account: deref(g.AccountID), application: deref(g.ApplicationID),
		token: deref(g.TokenID), policy: deref(g.PolicyID), client: deref(g.ClientID)}
	cf, err := cloudflareAccountFromEnv()
	if err != nil || cf == nil || (out.account != "" && out.account != cf.account) {
		out.problem = "Fleet's protected Cloudflare account authority is unavailable or changed"
		return out
	}
	out.account = cf.account
	file, err := serviceGrantSecretFile(g)
	if err != nil {
		out.problem = err.Error()
		return out
	}
	if g.RevokedAt != nil {
		out.problem = machineGrantClean(ctx, cf, g, file, &out)
		out.cleaned = out.problem == ""
		return out
	}
	out.problem = machineGrantProvision(ctx, cf, g, file, &out)
	return out
}

func machineGrantProvision(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant, file string, out *machineGrantWork) string {
	if problem := machineGrantApplication(ctx, cf, out); problem != "" {
		return problem
	}
	if problem := machineGrantToken(ctx, cf, g, file, out); problem != "" {
		return problem
	}
	if problem := machineGrantPolicy(ctx, cf, g.Name, out, true); problem != "" {
		return problem
	}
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
	name := g.Name
	token, err := readMachineGrantToken(file)
	if err == nil {
		if token.Name != name || !serviceGrantUUID.MatchString(token.ID) || !serviceGrantClientID.MatchString(token.ClientID) ||
			token.ClientSecret == "" || (out.token != "" && out.token != token.ID) || (out.client != "" && out.client != token.ClientID) {
			return "Fleet's pending machine credential does not match the grant"
		}
		out.token, out.client = token.ID, token.ClientID
		return ""
	}
	if !errors.Is(err, os.ErrNotExist) || out.token != "" {
		return "Fleet cannot recover the pending machine credential. Revoke and re-enroll the grant."
	}
	tokens, err := serviceGrantList[serviceGrantToken](ctx, cf, "/service_tokens", cfPermServiceTokens, url.Values{"name": {name}})
	if err != nil {
		return serviceGrantCFProblem(err, "named tokens")
	}
	for _, existing := range tokens {
		if existing.Name == name {
			if existing.Tags[machineGrantProviderTag] == deref(g.QuestionID) && serviceGrantUUID.MatchString(existing.ID) {
				out.token, out.client = existing.ID, existing.ClientID
				return "Fleet cannot recover the pending machine credential. Revoke and re-enroll the grant."
			}
			return "Cloudflare already has a token of this name but Fleet has no ownership receipt"
		}
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "Fleet could not prepare the protected machine credential store"
	}
	if err := cf.call(ctx, http.MethodPost, "/service_tokens", cfTokenCreate{Name: name, Duration: "8760h", Tags: map[string]string{machineGrantProviderTag: deref(g.QuestionID)}}, cfPermServiceTokens, &token); err != nil {
		return serviceGrantCFProblem(err, "service token creation")
	}
	if token.Name != name || !serviceGrantUUID.MatchString(token.ID) || !serviceGrantClientID.MatchString(token.ClientID) || token.ClientSecret == "" {
		return "Cloudflare did not confirm the new machine credential"
	}
	out.token, out.client = token.ID, token.ClientID
	if err := writeFileAtomic(file, jsonBytes(token)); err != nil {
		return "Fleet could not save the pending machine credential"
	}
	return ""
}

func machineGrantPolicy(ctx context.Context, cf *cloudflareAccountAPI, name string, out *machineGrantWork, create bool) string {
	path := "/apps/" + out.application + "/policies"
	policies, err := serviceGrantList[serviceGrantPolicy](ctx, cf, path, cfPermApps, nil)
	if err != nil {
		return serviceGrantCFProblem(err, "application policies")
	}
	top := 0
	match := ""
	for _, candidate := range policies {
		top = max(top, candidate.Precedence)
		if candidate.Name != name && candidate.ID != out.policy {
			continue
		}
		expect := db.ServiceGrant{PolicyID: &candidate.ID, TokenID: &out.token, AccountID: &out.account}
		if match != "" || !serviceGrantUUID.MatchString(candidate.ID) || !serviceGrantExactPolicy(candidate, expect) ||
			(out.policy != "" && candidate.ID != out.policy) {
			return "A Cloudflare policy conflicts with the exact machine binding"
		}
		match = candidate.ID
	}
	if match != "" || !create {
		out.policy = match
		return ""
	}
	if out.policy != "" {
		return "The pinned Cloudflare policy is missing"
	}
	body := cfPolicyCreate{Name: name, Decision: "non_identity", Precedence: top + 1,
		Include: []cfInclude{{ServiceToken: cfTokenRef{TokenID: out.token}}}}
	var policy serviceGrantPolicy
	if err := cf.call(ctx, http.MethodPost, path, body, cfPermApps, &policy); err != nil {
		return serviceGrantCFProblem(err, "Service Auth policy creation")
	}
	if !serviceGrantUUID.MatchString(policy.ID) {
		return "Cloudflare did not confirm the new Service Auth policy"
	}
	out.policy = policy.ID
	return ""
}

func machineGrantClean(ctx context.Context, cf *cloudflareAccountAPI, g db.ServiceGrant, file string, out *machineGrantWork) string {
	if out.token == "" {
		if tok, err := readMachineGrantToken(file); err == nil && tok.Name == g.Name && serviceGrantUUID.MatchString(tok.ID) {
			out.token = tok.ID
		} else {
			tokens, err := serviceGrantList[serviceGrantToken](ctx, cf, "/service_tokens", cfPermServiceTokens, url.Values{"name": {g.Name}})
			if err != nil {
				return serviceGrantCFProblem(err, "named tokens")
			}
			for _, token := range tokens {
				if token.Name != g.Name {
					continue
				}
				if out.token != "" || token.Tags[machineGrantProviderTag] != deref(g.QuestionID) || !serviceGrantUUID.MatchString(token.ID) {
					return "Cloudflare cleanup cannot identify the owner of the named token"
				}
				out.token = token.ID
			}
			if out.token == "" {
				return ""
			}
		}
	}
	if problem := machineGrantApplication(ctx, cf, out); problem != "" {
		return problem
	}
	if problem := machineGrantPolicy(ctx, cf, g.Name, out, false); problem != "" {
		return problem
	}
	if out.policy != "" {
		path := "/apps/" + out.application + "/policies/" + out.policy
		if err := machineGrantDelete(ctx, cf, path, cfPermApps); err != nil {
			return serviceGrantCFProblem(err, "Service Auth policy removal")
		}
	}
	if err := machineGrantDelete(ctx, cf, "/service_tokens/"+out.token, cfPermServiceTokens); err != nil {
		return serviceGrantCFProblem(err, "service token removal")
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

func machineGrantRecord(q *Request, g db.ServiceGrant, result machineGrantWork, now time.Time) error {
	d := q.db()
	if err := d.ServiceGrantProvisioned(q.ctx(), db.ServiceGrantProvisionedParams{Name: g.Name,
		AccountID: optStr(result.account), ApplicationID: optStr(result.application), TokenID: optStr(result.token),
		PolicyID: optStr(result.policy), ClientID: optStr(result.client), ProvisionError: optStr(result.problem)}); err != nil {
		return err
	}
	// A revoke can commit while a provider call is running. Keep the receipt for cleanup without admitting the machine.
	if g.RevokedAt != nil {
		if result.cleaned {
			if err := d.ServiceGrantCleaned(q.ctx(), g.Name); err != nil {
				return err
			}
			if file, err := serviceGrantSecretFile(g); err == nil {
				afterCommit(q, func() { _ = os.Remove(file) })
			}
		}
	} else if result.problem == "" {
		g.ClientID = &result.client
		if err := machineGrantRegister(q, g, result.observation, now); err != nil {
			return err
		}
	}
	if err := d.ServiceGrantChange(q.ctx(), g.Name); err != nil {
		return err
	}
	next := now.Add(serviceGrantInterval)
	if g.RevokedAt != nil && !result.cleaned && result.problem == "" {
		next = now
	}
	return serviceGrantFinishCheck(q, g.Name, next)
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
