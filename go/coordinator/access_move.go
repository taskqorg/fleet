// A moved server (docs/designs/fleet-project-access.md#a-moved-server): the record takes the new address and host key,
// and its grants wait for access_server_check, which gives them again. A person moves it with access_server_add; an
// agent asks the owner on one card. The old server is never touched.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() { op("access_server_move_ask", accessServerMoveAsk) }

// accessSpot: where a server is reached and the host key it presents there.
type accessSpot struct {
	Address string `json:"address"`
	Via     string `json:"via,omitempty"`
	HostKey string `json:"hostKey"`
}

func (s *accessServer) spot() accessSpot {
	return accessSpot{Address: s.Address, Via: deref(s.Via), HostKey: deref(s.HostKey)}
}

// accessMoveCard: question.data.serverMove, what the card showed; only Fleet writes it.
type accessMoveCard struct {
	Server string     `json:"server"`
	From   accessSpot `json:"from"`
	To     accessSpot `json:"to"`
}

func accessMoveOf(data []byte) *accessMoveCard {
	var d struct {
		ServerMove *accessMoveCard `json:"serverMove"`
	}
	_ = json.Unmarshal(data, &d)
	return d.ServerMove
}

// accessServerGrants calls f on every grant of the server, whoever asks.
func accessServerGrants(q *Request, server string, f func(accessGrant) error) error {
	_, err := unscoped(q, func() (struct{}, error) {
		rows, err := q.db().AccessGrantList(q.ctx(), "")
		for _, row := range rows {
			if err == nil && row.ServerID == server {
				err = f(accessGrantOf(db.AccessGrantGetRow(row)))
			}
		}
		return struct{}{}, err
	})
	return err
}

// accessMoveTo moves the record of s. Its approved grants stop serving and wait for the check.
func accessMoveTo(q *Request, s *accessServer, to accessSpot) error {
	p := accessServerPayload{FormerAddress: s.FormerAddress}
	if s.Address != to.Address {
		p.FormerAddress = s.Address
	}
	if err := q.db().AccessServerMove(q.ctx(), db.AccessServerMoveParams{ID: s.ID, Address: to.Address, Via: optStr(to.Via), HostKey: &to.HostKey, Payload: jsonBytes(p)}); err != nil {
		return err
	}
	if err := audit(q, "access-server:"+s.ID, "hostKey", accessKeyFingerprint(deref(s.HostKey)), accessKeyFingerprint(to.HostKey), auditExtra{Note: "moved from " + s.Address + " to " + to.Address}); err != nil {
		return err
	}
	why := accessMovedWhy(s.ID)
	publish(q)
	return accessServerGrants(q, s.ID, func(g accessGrant) error {
		note := map[string]any{"moved": s.Address}
		switch g.State {
		case "asked": // approved before the check, it waits for it like the others
		case "provisioning", "ready", "failed":
			if err := accessGrantTransition(q, g.ID, "failed"); err != nil {
				return err
			}
			note["error"], note["probe"] = why, contract.AccessCheckResult{At: nowMs(), Error: &why}
		default:
			return nil
		}
		for field, v := range note {
			if err := q.db().AccessGrantNote(q.ctx(), db.AccessGrantNoteParams{ID: g.ID, Field: field, Value: jsonBytes(v)}); err != nil {
				return err
			}
		}
		return nil
	})
}

func accessMovedWhy(server string) string {
	return "Server " + server + " has moved: waits for access_server_check of the new server"
}

// accessRegive queues the recipe of every grant a move stopped: same scope, no new approval.
func accessRegive(q *Request, server string) error {
	return accessServerGrants(q, server, func(g accessGrant) error {
		if g.Moved == "" || g.State != "failed" || g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now()) {
			return nil
		}
		return accessQueue(q, g.ID, "provisioning", "provision")
	})
}

// accessServerMoveAsk: the agent's way to a move: one approval card to the owner; nothing changes before Approve.
func accessServerMoveAsk(q *Request, r *contract.AccessServerMoveAskRequest) (contract.AccessServerMoveAskReply, error) {
	no := contract.AccessServerMoveAskReply{}
	reason := strings.TrimSpace(r.Reason)
	switch {
	case reason == "" || len([]rune(reason)) > 1000 || !accessAddress.MatchString(r.Address) || (r.Via != nil && !accessServerID.MatchString(*r.Via)):
		return no, fail(400, "Expected address (host or host:port), an optional via (a server id) and a reason of at most 1000 characters")
	case !fullAccess(q.person): // the card names addresses, which only full access reads
		return no, fail(403, "A server is moved for a person with full access")
	}
	reply := func(state, question string) contract.AccessServerMoveAskReply {
		return contract.AccessServerMoveAskReply{Id: r.Id, State: state, QuestionId: optStr(question)}
	}
	var through string // omitted via: behind the jump server it is behind now
	var via *accessServer
	if err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		if _, err := projectContext(q, r.ProjectId); err != nil {
			return err
		}
		s, err := accessServerGet(q, r.Id)
		if err != nil || s == nil {
			return cmp.Or(err, fail(404, "Unknown access server "+r.Id))
		}
		if through = cmp.Or(deref(r.Via), deref(s.Via)); through != "" {
			if via, err = accessServerGet(q, through); err == nil && (via == nil || via.EnrolledAt == nil) {
				err = fail(409, "Jump server "+through+" is not enrolled: add it, run its enroll command, then access_server_check")
			}
		}
		return err
	}); err != nil {
		return no, err
	}
	signer, err := accessKey("mover/" + r.Id) // reads the key only: sshd takes the first jump rule of a key
	if err != nil {
		return no, err
	}
	ctx, cancel := context.WithTimeout(q.ctx(), accessCallBudget)
	defer cancel()
	key, err := accessLearnKey(ctx, r.Id, r.Address, via, "moving@"+r.Id, signer)
	if via != nil { // a rule left behind lets only that key through, and the next ask replaces it
		_ = accessOnJump(ctx, via.hop(), "jump-deny", "moving@"+r.Id)
	}
	if err != nil {
		return no, fail(409, err.Error())
	}
	var out contract.AccessServerMoveAskReply
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(q *Request) error {
		card, err := unscoped(q, func() ([]db.AccessMoveCardRow, error) { return q.db().AccessMoveCard(q.ctx(), r.Id) })
		if err != nil {
			return err
		}
		if len(card) > 0 { // a repeated ask answers the open card
			if m := accessMoveOf(card[0].Data); m == nil || m.To.Address != r.Address || m.To.Via != through {
				return fail(409, "A card for another address of "+r.Id+" is open: answer or withdraw it first")
			}
			out = reply("asked", card[0].ID)
			return nil
		}
		cur, err := accessServerGet(q, r.Id)
		if err != nil || cur == nil {
			return fail(409, "Server "+r.Id+" changed: ask again")
		}
		m := accessMoveCard{Server: r.Id, From: cur.spot(), To: accessSpot{Address: r.Address, Via: through, HostKey: key}}
		if m.From == m.To {
			out = reply("moved", "")
			return nil
		}
		line := func(s accessSpot) string {
			through := ""
			if s.Via != "" {
				through = " behind jump server " + s.Via
			}
			return s.Address + through + ", host key " + accessKeyFingerprint(s.HostKey)
		}
		scope := approvalScope{RequestID: "move:" + r.Id, Action: "access", Risk: "radical",
			What: "server " + r.Id + " has moved: reach it at the new address and give its approved access again: " + reason, Where: r.Id}
		detail := "Old: " + line(m.From) + "\nNew: " + line(m.To) +
			"\nAfter Approve: access from " + r.Id + " stops until a person runs the enroll command as root on the new server and access_server_check passes. " +
			"Fleet then gives the approved grants again with the same scope. The old server is not touched."
		qid, err := accessSendQuestion(q, scope, detail, r.ProjectId, actor(q, "operator"), "access:move:"+r.Id+":"+newID(), struct {
			Approval   approvalScope  `json:"approval"`
			ServerMove accessMoveCard `json:"serverMove"`
		}{scope, m})
		out = reply("asked", qid)
		return err
	})
	return out, err
}

// accessMoveEnded: Approve on a move card moves the record while it still is what the card showed as old.
func accessMoveEnded(q *Request, questionID string, ev questionEvent) error {
	if ev.To != "answered" || deref(ev.Answer) != approvalYes {
		return nil
	}
	card, err := q.db().TaskQuestion(q.ctx(), questionID)
	if err != nil {
		return err
	}
	m := accessMoveOf(card.Data)
	if m == nil {
		return nil
	}
	s, err := accessServerGet(q, m.Server)
	if err != nil || s == nil || s.spot() != m.From {
		return err
	}
	return accessMoveTo(q, s, m.To)
}
