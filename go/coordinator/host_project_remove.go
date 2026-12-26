package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("host_project_remove", hostProjectRemove)
}

type hostProjectDrain struct {
	contract.HostProjectRemoveReply
	Bindings []json.RawMessage `json:"bindings"`
	Actor    string            `json:"actor"`
}

func hostProjectDrainKey(project, host string) string {
	return "host_project_drain:" + project + ":" + host
}

func loadHostProjectDrain(q *Request, project, host string) (hostProjectDrain, error) {
	var state hostProjectDrain
	value, err := q.db().SystemSettingGet(q.ctx(), hostProjectDrainKey(project, host))
	if errors.Is(err, pgx.ErrNoRows) {
		return state, nil
	}
	if err == nil {
		err = json.Unmarshal(value, &state)
	}
	return state, err
}

func saveHostProjectDrain(q *Request, state hostProjectDrain) error {
	return q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{
		Key: hostProjectDrainKey(state.ProjectId, state.HostId), Value: jsonBytes(state), UpdatedBy: state.Actor,
	})
}

func blockedHostProjects(q *Request, project string, hosts []string) (map[string]string, error) {
	keys := make([]string, 0, len(hosts))
	byKey := make(map[string]string, len(hosts))
	out := make(map[string]string)
	if project == "" || len(hosts) == 0 {
		return out, nil
	}
	for _, host := range hosts {
		key := hostProjectDrainKey(project, host)
		keys = append(keys, key)
		byKey[key] = host
	}
	rows, err := q.db().SystemSettingsByKeys(q.ctx(), keys)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var state hostProjectDrain
		if err := json.Unmarshal(row.Value, &state); err != nil {
			return nil, err
		}
		switch state.State {
		case "draining", "cleaning", "unconfirmed", "failed", "removed":
			out[byKey[row.Key]] = state.State
		}
	}
	return out, nil
}

func projectHostEnvironments(settings rawObject, host string) (bound, other []json.RawMessage, err error) {
	var all []json.RawMessage
	if err = json.Unmarshal(orNull(settings["environments"]), &all); err != nil {
		return
	}
	other = []json.RawMessage{}
	for _, env := range all {
		if rawObject(recOf(env)).text("hostId") == host {
			bound = append(bound, env)
		} else {
			other = append(other, env)
		}
	}
	return
}

func refreshHostProjectDrain(q *Request, state *hostProjectDrain) error {
	counts, err := q.db().HostProjectDrainCounts(q.ctx(), db.HostProjectDrainCountsParams{
		ProjectID: state.ProjectId, HostID: state.HostId, CleanupExecution: deref(state.ExecutionId),
	})
	state.ActiveRuns, state.ActiveCommands = counts.ActiveRuns, counts.ActiveCommands
	return err
}

func hostProjectRemove(q *Request, r *contract.HostProjectRemoveRequest) (contract.HostProjectRemoveReply, error) {
	var out contract.HostProjectRemoveReply
	if q.person == nil || q.agent != "" || !fullAccess(q.person) {
		return out, fail(403, "Removing a host binding requires a Fleet operator with full access")
	}
	if !idPattern.MatchString(r.ProjectId) || !hostID.MatchString(r.HostId) || strings.TrimSpace(r.RequestId) == "" ||
		isTrue(r.Preview) && isTrue(r.Cancel) {
		return out, fail(400, "Expected project, host, requestId and one mode")
	}
	err := q.app.store.Write(q.ctx(), q, []string{GLOBAL, DISPATCH, "host:" + r.HostId}, func(q *Request) error {
		state, err := loadHostProjectDrain(q, r.ProjectId, r.HostId)
		if err != nil {
			return err
		}
		if isTrue(r.Preview) && (state.State == "" || state.State == "cancelled" || state.State == "rebound" || state.State == "preview" && state.RequestId != r.RequestId) {
			ready, err := capable(q, r.HostId, string(contract.CapabilityHostProjectCleanupV1))
			if err != nil {
				return err
			}
			if !ready {
				return fail(409, "Host has not reported host-project-cleanup-v1")
			}
			head, err := headOf(q, "project", r.ProjectId, false)
			if err != nil {
				return err
			}
			if head == nil || head.Retired != nil {
				return fail(404, "Unknown project")
			}
			bound, _, err := projectHostEnvironments(rawObject(recOf(recOf(json.RawMessage(head.Content))["settings"])), r.HostId)
			if err != nil {
				return err
			}
			if len(bound) == 0 {
				return fail(404, "Project has no binding on this host")
			}
			state = hostProjectDrain{HostProjectRemoveReply: contract.HostProjectRemoveReply{
				ProjectId: r.ProjectId, HostId: r.HostId, RequestId: r.RequestId, State: "preview", CheckoutPaths: []string{},
			}, Bindings: bound, Actor: q.person.Email}
			for _, binding := range bound {
				checkout := rawObject(recOf(binding)).text("checkoutPath")
				if checkout != "" {
					state.CheckoutPaths = appendUnique(state.CheckoutPaths, checkout)
				}
			}
			if err := saveHostProjectDrain(q, state); err != nil {
				return err
			}
		}
		if state.RequestId != r.RequestId || state.Actor != q.person.Email {
			return fail(409, "Use the request ID and operator from the host project removal preview")
		}
		if err := refreshHostProjectDrain(q, &state); err != nil {
			return err
		}
		if state.State == "cleaning" {
			cleanup, err := getExecution(q, deref(state.ExecutionId))
			if err != nil {
				return err
			}
			if cleanup.terminal() {
				state.Reason = ptr("Executor cleanup outcome is unconfirmed; placement remains fenced")
			}
		}
		if isTrue(r.Cancel) {
			switch state.State {
			case "preview", "draining", "failed":
				state.State = "cancelled"
				err = saveHostProjectDrain(q, state)
				wakeDispatchAfter(q)
			case "cancelled":
			default:
				return fail(409, "Host cleanup has already been dispatched")
			}
		} else if !isTrue(r.Preview) && (state.State == "preview" || state.State == "unconfirmed") {
			if _, _, err := checkHostProjectDrainBinding(q, state); err != nil {
				return err
			}
			state.State, state.Reason = "draining", nil
			err = saveHostProjectDrain(q, state)
			if err == nil {
				err = audit(q, "project:"+state.ProjectId, "hostProjectDraining", nil, state, auditExtra{ProjectID: &state.ProjectId})
			}
		}
		out = state.HostProjectRemoveReply
		return err
	})
	return out, err
}

func checkHostProjectDrainBinding(q *Request, state hostProjectDrain) (*definitionRow, rawObject, error) {
	head, err := headOf(q, "project", state.ProjectId, false)
	if err != nil {
		return nil, nil, err
	}
	if head == nil || head.Retired != nil || head.state() == contract.DefinitionStateRepositoryChanged {
		return nil, nil, fail(409, "Project source changed during host removal")
	}
	bundle := rawObject(recOf(json.RawMessage(head.Content)))
	bound, _, err := projectHostEnvironments(rawObject(recOf(bundle["settings"])), state.HostId)
	if err != nil {
		return nil, nil, err
	}
	if !slices.EqualFunc(bound, state.Bindings, func(a, b json.RawMessage) bool { return sameJSON(a, b) }) {
		return nil, nil, fail(409, "Project host binding changed after preview")
	}
	return head, bundle, nil
}

func (a *App) reconcileHostProjectDrains(ctx context.Context) error {
	var rows [][]byte
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		rows, err = q.db().HostProjectDrainWork(q.ctx())
		return err
	}); err != nil {
		return err
	}
	var failures error
	for _, raw := range rows {
		var state hostProjectDrain
		if err := json.Unmarshal(raw, &state); err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		err := a.store.Write(ctx, nil, []string{GLOBAL, DISPATCH, "host:" + state.HostId}, func(q *Request) error {
			current, err := loadHostProjectDrain(q, state.ProjectId, state.HostId)
			if err != nil || state.RequestId != current.RequestId {
				return err
			}
			switch current.State {
			case "draining":
				return startHostProjectCleanup(q, current)
			}
			return nil
		})
		failures = errors.Join(failures, err)
	}
	return failures
}

// Definition saves and cleanup dispatch share GLOBAL. Keep the host's binding
// paths stable once the executor has authority to remove a checkout.
func checkHostProjectCleanupBindings(q *Request, next, previous rawObject) error {
	hosts, err := q.db().HostProjectCleanupHosts(q.ctx())
	if err != nil {
		return err
	}
	for _, host := range hosts {
		now, _, err := projectHostEnvironments(next, host)
		if err != nil {
			return err
		}
		if len(now) == 0 {
			continue
		}
		was, _, err := projectHostEnvironments(previous, host)
		if err != nil {
			return err
		}
		for _, binding := range now {
			if !slices.ContainsFunc(was, func(prior json.RawMessage) bool { return sameJSON(prior, binding) }) {
				return fail(409, "Host "+host+" has project cleanup in progress; retry the binding after cleanup settles")
			}
		}
	}
	return nil
}

func otherHostCheckoutPaths(q *Request, state hostProjectDrain) ([]string, error) {
	var shared = make(map[string]bool)
	err := unscopedNoVal(q, func() error {
		heads, err := headTexts(q, "project")
		if err != nil {
			return err
		}
		for _, head := range heads {
			if head.id == state.ProjectId {
				continue
			}
			settings := rawObject(recOf(recOf(json.RawMessage(head.text))["settings"]))
			envs, _, err := projectHostEnvironments(settings, state.HostId)
			if err != nil {
				return err
			}
			for _, binding := range envs {
				if path := rawObject(recOf(binding)).text("checkoutPath"); path != "" {
					shared[path] = true
				}
			}
		}
		return nil
	})
	out := []string{}
	for checkout := range shared {
		out = append(out, checkout)
	}
	slices.Sort(out)
	return out, err
}

func startHostProjectCleanup(q *Request, state hostProjectDrain) error {
	if err := refreshHostProjectDrain(q, &state); err != nil {
		return err
	}
	if state.ActiveRuns != 0 || state.ActiveCommands != 0 {
		return nil
	}
	ready, err := capable(q, state.HostId, string(contract.CapabilityHostProjectCleanupV1))
	if err != nil || !ready {
		return err
	}
	if _, _, err := checkHostProjectDrainBinding(q, state); err != nil {
		var status *HTTPError
		if !asHTTP(err, &status) || status.Code != 409 {
			return err
		}
		state.State, state.Reason = "failed", ptr(err.Error())
		return saveHostProjectDrain(q, state)
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, state.Actor)
	if err != nil || person == nil || !fullAccess(person) {
		return err
	}
	protectedPaths, err := otherHostCheckoutPaths(q, state)
	if err != nil {
		return err
	}
	id := newID()
	run := agentExecution{ID: id, ExecutionID: id, HostID: &state.HostId, State: "preparing", Actor: "program-worker",
		ProjectID: state.ProjectId, CreatedAt: nowMs(), DirectedBy: state.Actor}
	if err := executionStart(q, fleetFor(q, fleetHostJob), &run); err != nil {
		return err
	}
	cmd := agentCommand{ID: newID(), ExecutionID: id, HostID: state.HostId, ProjectID: state.ProjectId,
		Kind: string(contract.CommandKindHostProjectCleanup), Status: "pending", HandedOut: ptr(false),
		Payload: jsonBytes(contract.HostProjectCleanupPayload{
			ProjectId: state.ProjectId, CheckoutPaths: state.CheckoutPaths, ProtectedCheckoutPaths: protectedPaths,
		})}
	if err := commandPut(q, &cmd); err != nil {
		return err
	}
	state.State, state.ExecutionId = "cleaning", &id
	afterCommit(q, func() { q.app.wakeHost(state.HostId) })
	return saveHostProjectDrain(q, state)
}

func settleHostProjectCleanup(q *Request, run agentExecution, cmd agentCommand, unconfirmed, baseline bool, reason string) (string, error) {
	state, err := loadHostProjectDrain(q, run.ProjectID, cmd.HostID)
	if err != nil {
		return "", err
	}
	if state.State != "cleaning" || deref(state.ExecutionId) != run.ID {
		return "Host project cleanup is not current", nil
	}
	if unconfirmed {
		reason = "Executor cleanup outcome is unconfirmed. Confirm again to retry while placement stays fenced."
		state.State, state.Reason = "unconfirmed", &reason
		return reason, saveHostProjectDrain(q, state)
	}
	failDrain := func(reason string) (string, error) {
		state.State, state.Reason = "failed", ptr(reason)
		return reason, saveHostProjectDrain(q, state)
	}
	if !baseline {
		return failDrain(firstString(reason, "Executor did not confirm a clean baseline"))
	}
	person, err := resolveAccessTx(q.ctx(), q.tx, state.Actor)
	if err != nil {
		return "", err
	}
	if person == nil || !fullAccess(person) {
		return failDrain("Host project removal authority changed")
	}
	if err := refreshHostProjectDrain(q, &state); err != nil {
		return "", err
	}
	if state.ActiveRuns != 0 || state.ActiveCommands != 0 {
		return failDrain("Project gained active runs or commands on this host before clean baseline confirmation")
	}
	head, bundle, err := checkHostProjectDrainBinding(q, state)
	if err != nil {
		var status *HTTPError
		if !asHTTP(err, &status) || status.Code != 409 {
			return "", err
		}
		return failDrain(err.Error())
	}
	settings := rawObject(recOf(bundle["settings"]))
	_, rest, err := projectHostEnvironments(settings, state.HostId)
	if err != nil {
		return "", err
	}
	settings["environments"] = jsonBytes(rest)
	bundle["settings"] = jsonBytes(settings)
	doc, err := canonicalText(bundle)
	if err != nil {
		return "", err
	}
	sub := *q
	sub.person = person
	if _, err := appendRevisionWithDraft(&sub, "project", state.ProjectId, head.Head, &doc, head.RepoSha, "editor",
		"Remove project from "+state.HostId, true); err != nil {
		return "", err
	}
	state.State = "removed"
	if err := saveHostProjectDrain(q, state); err != nil {
		return "", err
	}
	return "", audit(&sub, "project:"+state.ProjectId, "hostProjectRemoved", nil, state, auditExtra{ProjectID: &state.ProjectId})
}
