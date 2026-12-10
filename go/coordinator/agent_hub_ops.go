// Agent access hub operations (S4): list, disconnect one, and revoke all agent connections of a person.
package main

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("agent_connections_list", agentConnectionsList)
	op("agent_connection_disconnect", agentConnectionDisconnect)
	op("agent_connections_revoke_person", agentConnectionsRevokePerson)
}

func agentConnectionsList(q *Request, r *contract.AgentConnectionsListRequest) (contract.AgentConnectionsListReply, error) {
	out := contract.AgentConnectionsListReply{Connections: []contract.AgentConnection{}}
	if q.person == nil {
		return out, fail(403, "Person required")
	}
	var target *string
	if r.Email != nil && strings.TrimSpace(*r.Email) != "" {
		e := strings.ToLower(strings.TrimSpace(*r.Email))
		if e != q.person.Email && !fullAccess(q.person) {
			return out, fail(403, "Only the owner or full access may view another person's agent connections")
		}
		target = &e
	} else if !fullAccess(q.person) {
		e := q.person.Email
		target = &e
	}
	rows, err := q.db().AgentConnectionsList(q.ctx(), db.AgentConnectionsListParams{
		PersonEmail:    target,
		IncludeRevoked: valueOr(r.IncludeRevoked),
	})
	if err != nil {
		return out, err
	}
	for _, row := range rows {
		c := contract.AgentConnection{
			Id:          row.ID,
			PersonEmail: row.PersonEmail,
			Label:       row.Label,
			ClientId:    row.ClientID,
			ClientClaim: row.ClientClaim,
			CreatedAt:   row.CreatedAt.UnixMilli(),
		}
		if row.LastUsedAt != nil {
			c.LastUsedAt = new(row.LastUsedAt.UnixMilli())
		}
		if row.RevokedAt != nil {
			c.RevokedAt = new(row.RevokedAt.UnixMilli())
		}
		out.Connections = append(out.Connections, c)
	}
	if valueOr(r.IncludeRecentCalls) {
		calls, err := q.db().AgentConnectionRecentCalls(q.ctx(), db.AgentConnectionRecentCallsParams{
			PersonEmail: target,
			RowLimit:    50,
		})
		if err != nil {
			return out, err
		}
		out.RecentCalls = make([]contract.AgentConnectionCall, 0, len(calls))
		for _, c := range calls {
			var d callData
			_ = json.Unmarshal(c.Data, &d)
			startedAt := d.StartedAt
			if startedAt == 0 && c.StartedAt != nil {
				startedAt = c.StartedAt.UnixMilli()
			}
			out.RecentCalls = append(out.RecentCalls, contract.AgentConnectionCall{
				Id:                c.ID,
				AgentConnectionId: deref(d.AgentConnectionID),
				McpSessionId:      d.McpSessionID,
				ClientClaim:       d.ClientClaim,
				PersonEmail:       c.DirectedBy,
				ProjectId:         c.ProjectID,
				Tool:              d.Tool,
				Connection:        d.Connection,
				Outcome:           string(d.Outcome),
				StartedAt:         startedAt,
				Ms:                d.Ms,
			})
		}
	}
	return out, nil
}

func agentConnectionDisconnect(q *Request, r *contract.AgentConnectionDisconnectRequest) (contract.AgentConnectionDisconnectReply, error) {
	var no contract.AgentConnectionDisconnectReply
	if q.person == nil {
		return no, fail(403, "Person required")
	}
	id := strings.TrimSpace(r.Id)
	if id == "" {
		return no, fail(400, "id is required")
	}
	conn, err := q.db().AgentConnectionGet(q.ctx(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return no, fail(404, "Unknown agent connection")
	}
	if err != nil {
		return no, err
	}
	if conn.PersonEmail != q.person.Email && !fullAccess(q.person) {
		return no, fail(404, "Unknown agent connection")
	}
	if conn.RevokedAt == nil {
		if _, err := q.db().AgentConnectionRevoke(q.ctx(), id); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return no, err
		}
	}
	if err := q.db().OAuthTokensRevokeConnection(q.ctx(), id); err != nil {
		return no, err
	}
	if _, err := unscoped(q, func() (struct{}, error) { return struct{}{}, revokeRunTokenByID(q, conn.RunTokenID) }); err != nil {
		return no, err
	}
	if err := audit(q, "agent-connection:"+id, "revoked", conn.Label, true, auditExtra{Holder: conn.PersonEmail}); err != nil {
		return no, err
	}
	publish(q)
	afterCommit(q, func() { q.app.hub().deleteRunToken(id) })
	return contract.AgentConnectionDisconnectReply{Id: id, Revoked: true}, nil
}

func agentConnectionsRevokePerson(q *Request, r *contract.AgentConnectionsRevokePersonRequest) (contract.AgentConnectionsRevokePersonReply, error) {
	var no contract.AgentConnectionsRevokePersonReply
	if q.person == nil {
		return no, fail(403, "Person required")
	}
	email := strings.ToLower(strings.TrimSpace(r.Email))
	if email == "" {
		return no, fail(400, "email is required")
	}
	if email != q.person.Email && !fullAccess(q.person) {
		return no, fail(403, "Only the owner or full access may revoke another person's agent connections")
	}
	revoked, err := q.db().AgentConnectionsRevokePerson(q.ctx(), email)
	if err != nil {
		return no, err
	}
	if err := q.db().OAuthTokensRevokePerson(q.ctx(), email); err != nil {
		return no, err
	}
	ids := make([]string, 0, len(revoked))
	if _, err := unscoped(q, func() (struct{}, error) {
		for _, row := range revoked {
			ids = append(ids, row.ID)
			if err := revokeRunTokenByID(q, row.RunTokenID); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	}); err != nil {
		return no, err
	}
	if len(ids) > 0 {
		if err := audit(q, "person:"+email, "agentConnectionsRevoked", nil, len(ids), auditExtra{Holder: email}); err != nil {
			return no, err
		}
		publish(q)
		afterCommit(q, func() {
			for _, id := range ids {
				q.app.hub().deleteRunToken(id)
			}
		})
	}
	return contract.AgentConnectionsRevokePersonReply{Email: email, Revoked: int64(len(ids))}, nil
}
