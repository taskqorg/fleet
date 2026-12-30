package main

import (
	"encoding/json"
	"errors"
	"path"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	prepareProjectCheckoutOp = "project_prepare_checkout"
	checkoutHolderRevoked    = "The host holder lacks access to the project."
)

func init() { op(prepareProjectCheckoutOp, projectPrepareCheckout) }

type checkoutSettings struct {
	Repos        []contract.ProjectRepo `json:"repos"`
	Environments []projectEnvironment   `json:"environments"`
}

func (s checkoutSettings) primaryBinding(host string) *projectEnvironment {
	if len(s.Repos) == 0 {
		return nil
	}
	var unlabelled *projectEnvironment
	for i := range s.Environments {
		env := &s.Environments[i]
		if env.HostID != host || env.CheckoutPath == "" {
			continue
		}
		if env.Repo != nil && s.Repos[0].Id != nil && *env.Repo == *s.Repos[0].Id {
			return env
		}
		if env.Repo == nil && unlabelled == nil {
			unlabelled = env
		}
	}
	return unlabelled
}

func checkoutHostGranted(person *Person, host hostRecord) bool {
	return person != nil && (fullAccess(person) || host.holder() == person.Email)
}

func projectPrepareCheckout(q *Request, r *contract.ProjectPrepareCheckoutRequest) (contract.ProjectPrepareCheckoutReply, error) {
	out := contract.ProjectPrepareCheckoutReply{ProjectId: r.ProjectId, Hosts: []contract.ProjectReadinessHost{}}
	if !mayEditProject(q) {
		return out, fail(403, "Authenticated operator required")
	}
	if !idPattern.MatchString(r.ProjectId) || strings.TrimSpace(r.RequestId) == "" ||
		(r.HostId != nil && !hostID.MatchString(*r.HostId)) {
		return out, fail(400, "Expected projectId, requestId, and a valid hostId if supplied")
	}
	key := db.DefWriteRequestParams{DirectingEmail: q.person.Email, Operation: prepareProjectCheckoutOp, RequestID: r.RequestId}
	hash := sha256Text(js(r))
	prior, err := q.db().DefWriteRequest(q.ctx(), key)
	if err == nil {
		if prior.PayloadSha != hash {
			return out, fail(409, "Request identity conflict")
		}
		err = json.Unmarshal(prior.Result, &out)
		return out, err
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	head, err := headOf(q, "project", r.ProjectId, false)
	if err != nil {
		return out, err
	}
	if head == nil || head.Retired != nil {
		return out, fail(404, "Unknown project")
	}
	if head.state() == contract.DefinitionStateRepositoryChanged {
		return out, fail(409, "Project source changed; reload and review before preparing a checkout")
	}
	normalized, _, err := projectSettings(recOf(json.RawMessage(head.Content))["settings"])
	if err != nil {
		return out, err
	}
	settings := agentView[checkoutSettings](normalized)
	if len(settings.Repos) == 0 || !contract.ValidCheckoutRemote(settings.Repos[0]) {
		return out, fail(409, "Project needs a valid primary Git repository remote")
	}

	hosts, err := hostsLive(q)
	if err != nil {
		return out, err
	}
	observations, err := hostObservations(q)
	if err != nil {
		return out, err
	}
	byHost := make(map[string]hostObservation, len(observations))
	for _, o := range observations {
		byHost[o.ID] = o
	}
	var callerSession string
	if q.agent != "" {
		caller, err := getExecution(q, strings.TrimPrefix(q.agent, "execution:"))
		if err != nil {
			return out, err
		}
		callerSession = caller.SessionID
	}
	defer sendsPersonDecision(q)()
	found := false
	for _, host := range hosts {
		if r.HostId != nil && *r.HostId != host.ID {
			continue
		}
		found = true
		if !checkoutHostGranted(q.person, host) {
			if r.HostId != nil {
				return out, fail(403, "Host binding is not granted")
			}
			continue
		}
		o := byHost[host.ID]
		seen := q.app.effectiveHostSeen(host.ID, valueOr(o.LastSeenAt))
		online := seen > 0 && float64(nowMs())-seen < hostStaleMs
		if r.HostId == nil && (!online || !host.executes()) {
			continue
		}
		trusted, err := holderMayRun(q, host.holder(), r.ProjectId, q.person.Email)
		if err != nil {
			return out, err
		}
		target := contract.ProjectReadinessHost{HostId: host.ID}
		blocked, err := blockedHostProjects(q, r.ProjectId, []string{host.ID})
		if err != nil {
			return out, err
		}
		drain := blocked[host.ID]
		switch {
		case drain != "" && !(drain == "removed" && r.HostId != nil):
			target.Problem = ptr("Project host binding is " + drain)
		case !trusted:
			target.Problem = ptr("Host holder lacks access to the project")
		case !host.executes():
			target.Problem = ptr("Host does not run project executors")
		case !online:
			target.Problem = ptr("Host is offline")
		case !contract.HasCapability(o.Capabilities, string(contract.CapabilityPrepareCheckoutV1)):
			target.Problem = ptr("Host executor does not support checkout preparation")
		default:
			id, err := queueProjectCheckout(q, r.ProjectId, host.ID, callerSession, settings)
			if err != nil {
				return out, err
			}
			target.ExecutionId = &id
		}
		out.Hosts = append(out.Hosts, target)
	}
	if r.HostId != nil && !found {
		return out, fail(404, "Unknown host")
	}
	if len(out.Hosts) == 0 {
		return out, fail(409, "No online project executor hosts in scope")
	}
	err = q.db().DefWriteRequestInsert(q.ctx(), db.DefWriteRequestInsertParams{
		DirectingEmail: key.DirectingEmail, Operation: key.Operation, RequestID: key.RequestID,
		PayloadSha: hash, ProjectID: r.ProjectId, Result: jsonBytes(out),
	})
	return out, err
}

func queueProjectCheckout(q *Request, project, host, callerSession string, settings checkoutSettings) (string, error) {
	id := newID()
	e := agentExecution{ID: id, ExecutionID: id, HostID: &host, State: "preparing", Actor: "program-worker",
		CreatedAt: nowMs(), ProjectID: project, DirectedBy: q.person.Email,
		ReadinessOfSessionID: callerSession, CheckoutPreparation: true}
	if err := executionStart(q, fleetFor(q, fleetHostJob), &e); err != nil {
		return "", err
	}
	payload := contract.PrepareCheckoutPayload{ProjectId: project, Repo: settings.Repos[0]}
	if binding := settings.primaryBinding(host); binding != nil {
		payload.CheckoutPath = &binding.CheckoutPath
	}
	c := agentCommand{ID: newID(), ExecutionID: id, HostID: host, ProjectID: project,
		Kind: string(contract.CommandKindPrepareCheckout), Status: "pending", HandedOut: ptr(false), Payload: jsonBytes(payload)}
	// Originating agent is coordinator metadata. Hooks on a host cannot supply or alter it.
	c.rest = recordRest{"requestedBy": jsonBytes(q.agent)}
	if err := commandPut(q, &c); err != nil {
		return "", err
	}
	return id, audit(q, "project:"+project, "checkoutPreparation", nil, map[string]string{"hostId": host, "executionId": id},
		auditExtra{ProjectID: &project})
}

// Apply the host-owned receipt against the current head, under the same global fence as project edits.
// A domain rejection fails the execution while retaining the successful host receipt for replay.
func settleProjectCheckout(q *Request, e *agentExecution, c agentCommand, checkout string) (string, error) {
	pid := e.ProjectID
	var payload contract.PrepareCheckoutPayload
	if err := json.Unmarshal(c.Payload, &payload); err != nil {
		return "", err
	}
	host, err := liveHost(q, c.HostID)
	if err != nil {
		return "", err
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, e.DirectedBy)
	if err != nil {
		var denied *HTTPError
		if asHTTP(err, &denied) && (denied.Code == 403 || denied.Code == 404) {
			return "Project or host binding authority changed", nil
		}
		return "", err
	}
	sub := *q
	sub.person = person
	json.Unmarshal(c.rest["requestedBy"], &sub.agent)
	if host == nil || !mayEditProject(&sub) || !mayAccessProjectID(person, pid) || !checkoutHostGranted(person, *host) {
		return "Project or host binding authority changed", nil
	}
	trusted, err := holderMayRun(q, host.holder(), pid, person.Email)
	if err != nil {
		return "", err
	}
	if !trusted {
		return "Host holder lacks access to the project", nil
	}
	head, err := headOf(q, "project", pid, true)
	if err != nil {
		return "", err
	}
	if head == nil || head.Retired != nil || head.state() == contract.DefinitionStateRepositoryChanged {
		return "Project source changed after dispatch", nil
	}
	bundle := recOf(json.RawMessage(head.Content))
	settings := rawObject(recOf(bundle["settings"]))
	normalized, _, err := projectSettings(settings)
	if err != nil {
		return "", err
	}
	cfg := agentView[checkoutSettings](normalized)
	if len(cfg.Repos) == 0 || !sameJSON(jsonBytes(cfg.Repos[0]), jsonBytes(payload.Repo)) {
		return "Primary repository changed after dispatch", nil
	}
	if !path.IsAbs(checkout) || path.Clean(checkout) != checkout || checkout == "/" || strings.ContainsRune(checkout, 0) {
		return "Host returned an invalid checkout path", nil
	}
	binding := cfg.primaryBinding(c.HostID)
	if (binding != nil && binding.CheckoutPath != checkout) || (binding == nil && payload.CheckoutPath != nil) {
		return "Host environment changed after dispatch", nil
	}
	if binding == nil {
		if path.Base(checkout) != pid || (path.Base(path.Dir(checkout)) != "projects" && path.Base(path.Dir(checkout)) != "Projects") {
			return "Host returned a checkout outside the standard project path", nil
		}
		var envs []json.RawMessage
		if err := json.Unmarshal(orNull(settings["environments"]), &envs); err != nil {
			return "", err
		}
		env := contract.ProjectEnvironment{HostId: &c.HostID, CheckoutPath: &checkout, Repo: payload.Repo.Id}
		settings["environments"] = jsonBytes(append(envs, jsonBytes(env)))
		normalized["environments"] = settings["environments"]
		bundle["settings"] = jsonBytes(settings)
		text, err := canonicalText(bundle)
		if err != nil {
			return "", err
		}
		if _, err := appendRevisionWithDraft(&sub, "project", pid, head.Head, &text, head.RepoSha, "editor", "Prepare checkout on "+c.HostID, true); err != nil {
			var conflict *HTTPError
			if asHTTP(err, &conflict) && conflict.Code == 409 {
				return conflict.Msg, nil
			}
			return "", err
		}
	}
	drain, err := loadHostProjectDrain(q, pid, c.HostID)
	if err != nil {
		return "", err
	}
	if drain.State == "removed" {
		drain.State = "rebound"
		if err := saveHostProjectDrain(q, drain); err != nil {
			return "", err
		}
	}
	e.ReadinessExecutionID, err = queueProjectReadiness(q, pid, c.HostID, e.ReadinessOfSessionID, normalized, e.DirectedBy, false)
	return "", err
}
