package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"fleet/contract"
)

const repoReadTokenTool = "repo_read_token"

func init() { hostRoute(contract.RouteGitRead, gitReadToken) }

// gitReadToken hands the Git process of a live execution on the asking host (a run, a checkout preparation or a readiness
// check) a token that reads the one repository named, which must be a repository of the execution's project. The issue is
// recorded before the token leaves; neither the record nor an error carries it.
func gitReadToken(q *Request, b *contract.GitReadRequest) (contract.GitReadReply, error) {
	var none, reply contract.GitReadReply
	ref, ok := contract.ParseRepoRemote(b.Remote, "github", "")
	if !ok || ref.Host != "github.com" {
		return none, fail(400, "Expected the remote of a github.com repository")
	}
	var project string
	if err := q.app.store.Read(q.ctx(), q, func(rq *Request) error {
		e, err := getExecution(rq, b.ExecutionId)
		if err != nil {
			return err
		}
		if deref(e.HostID) != q.hostID() || e.ProjectID == "" || !slices.Contains([]string{"preparing", "waiting", "running"}, e.State) {
			return fail(403, "No live execution of a project on this host has this ID")
		}
		project = e.ProjectID
		settings, err := projectSettingsByID(rq, project)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(agentView[checkoutSettings](settings).Repos, func(r contract.ProjectRepo) bool {
			have, ok := contract.ParseRepoRemote(deref(r.Remote), deref(r.Forge), deref(r.Host))
			return ok && deref(r.Connection) == contract.FleetGitConnection && have.Host == ref.Host && strings.EqualFold(have.Slug, ref.Slug)
		}) {
			return fail(403, "Project "+project+" does not read "+ref.Slug+" through Fleet")
		}
		conn, err := apiConnectionMaybe(rq, "connection:"+contract.FleetGitConnection)
		if err == nil && (conn == nil || !connAllowedFor(*conn, mintRun{ProjectID: &project})) {
			err = fail(403, "Project "+project+" may not use Fleet's GitHub connection")
		}
		return err
	}); err != nil {
		return none, err
	}
	owner, name, _ := strings.Cut(ref.Slug, "/")
	body, err := readForgeGateway(q.ctx(), q.app, "github", contract.FleetGitConnection, project, repoReadTokenTool, map[string]string{"owner": owner, "repo": name})
	if err != nil {
		// Asking again changes nothing when the App does not cover the repository or its key is refused. A connection whose
		// intake is closed opens again.
		var refused *HTTPError
		if asHTTP(err, &refused) || errors.Is(err, errNotGranted) || errors.Is(err, errGitHubAppAuth) {
			return none, fail(403, "Fleet got no read token for "+ref.Slug+": "+err.Error())
		}
		return none, fail(503, "Fleet cannot get a read token for "+ref.Slug+" now: "+err.Error())
	}
	if json.Unmarshal(body, &reply) != nil || reply.Token == "" {
		return none, fail(502, "Fleet got no read token for "+ref.Slug)
	}
	err = q.app.store.Write(q.ctx(), q, nil, func(rq *Request) error {
		return audit(rq, "project:"+project, "gitRead", nil, map[string]string{"repository": ref.Slug, "executionId": b.ExecutionId,
			"hostId": q.hostID(), "expiresAt": reply.ExpiresAt}, auditExtra{ProjectID: &project})
	})
	if err != nil {
		return none, err
	}
	return reply, nil
}
