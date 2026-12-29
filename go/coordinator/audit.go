// The audit (docs/designs/fleet-standard.md S4, migration 82): every changed setting or object writes one audit_log
// row through audit(), the only writer. The actor is the outside session of a hub call or else actor(q): the calling agent
// execution (both act for a person, onBehalfOf), the request person, or 'fleet' (Fleet's own background pass). setting_changes and the
// account and connection histories read the rows as records (queries/audit.sql).
package main

import (
	"encoding/json"
	"strings"

	"fleet/coordinator/db"
)

// auditExtra: what a change says beyond its target, field and values. ProjectID scopes the row (none: it outlives every
// project); Holder is the person whose object it is, who sees the row without the project; the rest is payload.
type auditExtra struct {
	ProjectID  *string
	Holder     string
	Reason     string
	Until      *int64
	Fallback   json.RawMessage
	Note       string
	AskedBy    *string // a budget raise: who asked and who answered
	AnsweredBy *string
	Transition string // a typed transition supplementing a retained field change
	TaskID     string // the task and the change (repo#number) of a target that names neither
	Change     string
}

// actingNow: who makes this request, as the audit names it: the run, the outside session, else the login or fallback.
func actingNow(q *Request, fallback string) string {
	if q.hubFleet != nil && !strings.HasPrefix(q.agent, "execution:") { // a text that a run wrote stays that run's
		return q.hubFleet.session()
	}
	return actor(q, fallback)
}

// actingSession: the outside session that acts, "" for anybody else. It is kept beside traceActor for the signature
// (senderOf); rights read traceActor, which stays the person.
func actingSession(q *Request) string {
	if by := actingNow(q, ""); strings.HasPrefix(by, outsideSessionPrefix) {
		return by
	}
	return ""
}

// audit records that target's field changed from prev to next.
func audit(q *Request, target, field string, prev, next any, extra auditExtra) error {
	_, err := auditChange(q, target, field, prev, next, extra)
	return err
}

func auditChange(q *Request, target, field string, prev, next any, extra auditExtra) (string, error) {
	by := actingNow(q, "fleet")
	var onBehalfOf *string
	if byAgent(q) && q.person != nil { // an agent's change: the execution or session acts for its director (fleet-pm-agent.md §1)
		onBehalfOf = &q.person.Email
	}
	payload, _ := json.Marshal(struct {
		Reason     string          `json:"reason,omitempty"`
		Until      *int64          `json:"until,omitempty"`
		Fallback   json.RawMessage `json:"fallback,omitempty"`
		Note       string          `json:"note,omitempty"`
		AskedBy    *string         `json:"askedBy,omitempty"`
		AnsweredBy *string         `json:"answeredBy,omitempty"`
		Transition string          `json:"transition,omitempty"`
		TaskID     string          `json:"taskId,omitempty"`
		Change     string          `json:"change,omitempty"`
	}{extra.Reason, extra.Until, extra.Fallback, extra.Note, extra.AskedBy, extra.AnsweredBy, extra.Transition, extra.TaskID, extra.Change})
	id := newID()
	err := q.db().AuditInsert(q.ctx(), db.AuditInsertParams{ID: id, Target: target, Field: field, Previous: auditValue(prev), Value: auditValue(next),
		Actor: by, OnBehalfOf: onBehalfOf, Holder: optStr(extra.Holder), ProjectID: extra.ProjectID, Payload: payload})
	return id, err
}

// auditValue: v as stored; an absent value (nil, JSON null) is NULL.
func auditValue(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return nil
	}
	return b
}
