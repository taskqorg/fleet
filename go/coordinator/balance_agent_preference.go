package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	agentPreferenceGet      = "balance_agent_preference_get"
	agentPreferenceSet      = "balance_agent_preference_set"
	agentPreferenceApproval = "installation-agent-preference"
)

func init() {
	op(agentPreferenceGet, balanceAgentPreferenceGet)
	op(agentPreferenceSet, balanceAgentPreferenceSet)
}

func balanceAgentPreferenceGet(q *Request, r *contract.BalanceAgentPreferenceGetRequest) (contract.BalanceAgentPreferenceGetReply, error) {
	_, state, err := loadAgentPreference(q, r.Harness, nowMs())
	return state, err
}

func loadAgentPreference(q *Request, harness contract.ProfileHarness, now int64) (balancePreferenceTarget, contract.BalanceAgentPreferenceGetReply, error) {
	var state contract.BalanceAgentPreferenceGetReply
	target, err := loadBalancePreference(q, contract.BalancePreferenceItem{Kind: "harness", Id: string(harness)}, "installation", false)
	if err != nil {
		return target, state, err
	}
	latest, err := balanceLatestChange(q, target.target, target.field)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return target, state, err
	}
	return target, agentPreferenceState(harness, target.previous, firstString(latest.ID, "0"), now), nil
}

func agentPreferenceState(harness contract.ProfileHarness, p *contract.BalancePreferenceSetting, revision string, now int64) contract.BalanceAgentPreferenceGetReply {
	value := func(v contract.BalancePreference) contract.BalanceAgentPreferenceValue {
		if v == contract.BalancePreferenceDefault {
			return contract.BalanceAgentPreferenceValueNormal
		}
		return contract.BalanceAgentPreferenceValue(v)
	}
	out := contract.BalanceAgentPreferenceGetReply{
		Harness: harness, Revision: revision,
		Effective: value(effectivePreference(balancePreferenceValue(p), now)),
	}
	if p != nil {
		out.Stored, out.Until = ptr(value(p.Value)), p.Until
	}
	return out
}

func balanceAgentPreferenceSet(q *Request, r *contract.BalanceAgentPreferenceSetRequest) (contract.BalanceAgentPreferenceSetReply, error) {
	var out contract.BalanceAgentPreferenceSetReply
	if q.person == nil || !fullAccess(q.person) || !byAgent(q) {
		return out, fail(403, "An agent acting with full installation access is required")
	}
	body := recOf(q.body)
	if !r.Value.Valid() || r.ExpectedRevision == "" || string(body["until"]) == "null" || string(body["dryRun"]) == "null" {
		return out, fail(400, "Supply a valid value and expectedRevision, and omit unused optional fields")
	}
	dry := isTrue(r.DryRun)
	if !dry {
		if q.botHome != "" {
			return out, fail(403, "This bot changes nothing outside project "+q.botHome)
		}
		if strings.TrimSpace(deref(r.RequestId)) == "" {
			return out, fail(400, "Supply a stable requestId for the approval")
		}
		if err := acquireTxLock(q, DISPATCH); err != nil {
			return out, err
		}
	}
	now := nowMs()
	target, current, err := loadAgentPreference(q, r.Harness, now)
	if err != nil {
		return out, err
	}
	out.Current = current
	if dry {
		if err := checkAgentPreferenceBase(r, current, now); err != nil {
			return out, err
		}
		proposed := agentPreferenceState(r.Harness, proposedAgentPreference(r, target, actor(q, "fleet"), now), current.Revision, now)
		out.State, out.Proposed = "preview", &proposed
		return out, nil
	}

	ask, scope, err := agentPreferenceRequest(q, r)
	if err != nil {
		return out, err
	}
	rows, err := q.db().AgentQuestions(q.ctx(), db.AgentQuestionsParams{ProjectID: optStr(ask.ProjectID), RequestID: ask.RequestID})
	if err != nil {
		return out, err
	}
	if len(rows) == 0 {
		if err := checkAgentPreferenceBase(r, current, now); err != nil {
			return out, err
		}
		owners := approvers(q, ask.ProjectID, scope.Action)
		if len(owners) == 0 {
			return out, fail(409, "No Fleet owner is available to approve this preference")
		}
		ask.AddressedTo = &owners[0].Email
		id, err := openApproval(q, ask, scope, approverNames(owners))
		out.State, out.QuestionId = "open", &id
		return out, err
	}
	if len(rows) != 1 {
		return out, fail(409, "The preference request does not identify a single approval")
	}
	row := rows[0]
	data := rawObject(recOf(row.Data))
	var recorded approvalScope
	if err := json.Unmarshal(data["approval"], &recorded); err != nil || !recorded.same(scope) || recorded.RequestID != scope.RequestID {
		return out, fail(409, "This requestId already names another proposal")
	}
	out.QuestionId = &row.ID
	if applied := data.text("appliedRevision"); applied != "" {
		if applied != current.Revision {
			return out, fail(409, "The installation preference changed after this request applied")
		}
		out.State, out.ChangeId = "applied", optStr(data.text("changeId"))
		return out, nil
	}
	if err := checkAgentPreferenceBase(r, current, now); err != nil {
		if row.State == db.QuestionStateOpen && row.TombstonedAt == nil {
			if err := withdrawLifecycleDecision(q, row.ID, row.ProjectID, err.Error()); err != nil {
				return out, err
			}
			return out, &committedRefusal{reason: err.Error()}
		}
		return out, err
	}
	switch {
	case row.TombstonedAt != nil || row.State == db.QuestionStateWithdrawn:
		out.State = "withdrawn"
	case row.State == db.QuestionStateOpen:
		out.State = "open"
	case row.State == db.QuestionStateAnswered && deref(row.Answer) != approvalYes:
		out.State = "declined"
	case row.State == db.QuestionStateAnswered && deref(row.AnsweredBy) != "":
		return applyAgentPreference(q, r, target, out, row, data, now)
	default:
		return out, fail(409, "The owner approval is unavailable")
	}
	return out, nil
}

func checkAgentPreferenceBase(r *contract.BalanceAgentPreferenceSetRequest, current contract.BalanceAgentPreferenceGetReply, now int64) error {
	if r.ExpectedRevision != current.Revision {
		return fail(409, "The installation preference changed. Read its current revision and preview a new request")
	}
	if r.Until != nil && *r.Until <= now {
		return fail(400, "until must be a future Unix timestamp in milliseconds")
	}
	return nil
}

func agentPreferenceRequest(q *Request, r *contract.BalanceAgentPreferenceSetRequest) (questionAsk, approvalScope, error) {
	ask := questionAsk{AskedBy: optStr(actor(q, "fleet"))}
	var scope approvalScope
	var caller string
	if q.hubFleet != nil {
		ask.ProjectID, caller = q.hubProject, "agent-connection:"+q.hubFleet.auth.connID
		ask.AskedBy = &caller
	} else {
		execution, ok := strings.CutPrefix(q.agent, "execution:")
		if !ok || execution == "" {
			return ask, scope, fail(403, "A Fleet execution or a Hub connection is required")
		}
		run, err := getExecution(q, execution)
		if err != nil {
			return ask, scope, err
		}
		if run.SessionID == "" {
			return ask, scope, fail(403, "A Fleet conversation is required")
		}
		ask.ProjectID, ask.SessionID = run.ProjectID, &run.SessionID
		caller = "session:" + run.SessionID
	}
	// Scope request IDs to the authenticated principal and its connection or conversation.
	digest := sha256.Sum256(jsonBytes([]string{q.person.Email, caller, ask.ProjectID, deref(r.RequestId)}))
	key := fmt.Sprintf("%s:%x", agentPreferenceApproval, digest)
	ask.RequestID = &key
	until := "indefinitely"
	if r.Until != nil {
		until = "until " + time.UnixMilli(*r.Until).UTC().Format(time.RFC3339Nano)
	}
	scope = approvalScope{
		RequestID: key, Action: agentPreferenceApproval, Risk: "radical",
		What:    fmt.Sprintf("Set the %s agent type to %s %s, requested by an agent acting for %s", r.Harness, r.Value, until, q.person.Email),
		Where:   "Fleet installation",
		Version: r.ExpectedRevision,
		Harness: r.Harness,
		Until:   r.Until,
	}
	return ask, scope, nil
}

func staleAgentPreferenceApproval(q *Request, row db.Question) (string, error) {
	var scope approvalScope
	data := recOf(row.Data)
	if !jsonGiven(data["approval"]) {
		return "", nil
	}
	if err := json.Unmarshal(data["approval"], &scope); err != nil || scope.Action != agentPreferenceApproval {
		return "", nil
	}
	now := nowMs()
	_, current, err := loadAgentPreference(q, scope.Harness, now)
	if err != nil {
		return "", err
	}
	if err := checkAgentPreferenceBase(&contract.BalanceAgentPreferenceSetRequest{ExpectedRevision: scope.Version, Until: scope.Until}, current, now); err != nil {
		return err.Error(), nil
	}
	return "", nil
}

func proposedAgentPreference(r *contract.BalanceAgentPreferenceSetRequest, target balancePreferenceTarget, by string, now int64) *contract.BalancePreferenceSetting {
	value := contract.BalancePreference(r.Value)
	if r.Value == contract.BalanceAgentPreferenceValueNormal {
		value = contract.BalancePreferenceDefault
	}
	return nextBalancePreference(target.previous, value, r.Until, by, now, nil)
}

func applyAgentPreference(q *Request, r *contract.BalanceAgentPreferenceSetRequest, target balancePreferenceTarget, out contract.BalanceAgentPreferenceSetReply, row db.Question, data rawObject, now int64) (contract.BalanceAgentPreferenceSetReply, error) {
	// Attribute the setting audit to the connection itself. The Hub also records its ordinary tool-run row.
	if q.hubFleet != nil {
		before := q.agent
		q.agent = "agent-connection:" + q.hubFleet.auth.connID
		defer func() { q.agent = before }()
	}
	next := proposedAgentPreference(r, target, actor(q, "fleet"), now)
	if target.previous != nil || next != nil {
		if err := acquireTxLock(q, "person-setting:"+installationBalanceKey); err != nil {
			return out, err
		}
		target.extra.AskedBy, target.extra.AnsweredBy = row.AskedBy, row.AnsweredBy
		target.extra.Note = "Owner approval " + row.ID
		id, err := saveBalancePreference(q, target, next)
		if err != nil {
			return out, err
		}
		out.Current = agentPreferenceState(r.Harness, next, id, now)
		out.ChangeId = &id
		data["changeId"] = jsonBytes(id)
	}
	out.State = "applied"
	data["appliedRevision"] = jsonBytes(out.Current.Revision)
	return out, q.db().QuestionRestPut(q.ctx(), db.QuestionRestPutParams{ID: row.ID, Data: jsonBytes(data)})
}
