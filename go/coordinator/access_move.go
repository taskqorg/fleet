// A moved server (docs/designs/fleet-project-access.md#a-moved-server): the record takes the new address, jump server
// and host key, is not enrolled, and its approved grants wait for access_server_check, which gives them again. A person
// moves it with access_server_add; an agent asks the owner for it on one card. The old server is never touched.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() { op("access_server_move_ask", accessServerMoveAsk) }

// accessMove: access_server.payload.move, the latest move asked of the owner. From is what the card showed as old.
type accessMove struct {
	RequestID  string     `json:"requestId"`
	QuestionID string     `json:"questionId"`
	State      string     `json:"state"`
	To         accessSpot `json:"to"`
	From       accessSpot `json:"from"`
}

// accessSpot: where a server is reached and the host key it presents there.
type accessSpot struct {
	Address string `json:"address"`
	Via     string `json:"via,omitempty"`
	HostKey string `json:"hostKey"`
}

func (s *accessServer) spot() accessSpot {
	return accessSpot{Address: s.Address, Via: deref(s.Via), HostKey: deref(s.HostKey)}
}

// accessJump runs one recipe for the provisioner's forwarding rule on the jump server.
func accessJump(ctx context.Context, via *accessServer, signer ssh.Signer, args ...string) error {
	c, err := accessDial(ctx, []accessHop{via.hop()}, "root", signer, nil)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := accessRun(c, args, ""); err != nil {
		return fmt.Errorf("on %s: %w", via.ID, err)
	}
	return nil
}

func accessJumpAllow(ctx context.Context, via *accessServer, signer ssh.Signer, id, address string) error {
	body, _ := accessPublic(signer)
	return accessJump(ctx, via, signer, "jump-allow", "provisioner@"+id, body, accessHostPort(address))
}

// accessMoveTo moves the record of s to the spot. Every grant of the server stops serving and waits for the check.
func accessMoveTo(q *Request, s *accessServer, to accessSpot) error {
	p := accessServerPayload{Move: s.Move, FormerAddresses: s.FormerAddresses}
	if s.Address != to.Address {
		p.FormerAddresses = appendUnique(p.FormerAddresses, s.Address)
		p.FormerAddresses = slices.DeleteFunc(p.FormerAddresses, func(a string) bool { return a == to.Address })
	}
	if err := q.db().AccessServerMove(q.ctx(), db.AccessServerMoveParams{ID: s.ID, Address: to.Address, Via: optStr(to.Via), HostKey: &to.HostKey, Payload: jsonBytes(p)}); err != nil {
		return err
	}
	if err := audit(q, "access-server:"+s.ID, "hostKey", accessKeyFingerprint(deref(s.HostKey)), accessKeyFingerprint(to.HostKey), auditExtra{Note: "moved from " + s.Address + " to " + to.Address}); err != nil {
		return err
	}
	why := "Server " + s.ID + " has moved: waits for access_server_check of the new server"
	_, err := unscoped(q, func() (struct{}, error) {
		var none struct{}
		rows, err := q.db().AccessGrantList(q.ctx(), "")
		if err != nil {
			return none, err
		}
		for _, row := range rows {
			g := accessGrantOf(db.AccessGrantGetRow(row))
			// An asked line is marked too: approved before the check, it fails and the check gives it.
			if g.ServerID != s.ID || !slices.Contains([]string{"asked", "provisioning", "ready", "failed"}, g.State) {
				continue
			}
			note := map[string]any{"moved": s.Address}
			if g.State != "asked" {
				if err := accessGrantTransition(q, g.ID, "failed"); err != nil {
					return none, err
				}
				// The result of a run still on its way to the old server is dropped with its work row.
				for _, work := range []string{"provision", "probe"} {
					if err := q.db().AccessWorkDelete(q.ctx(), db.AccessWorkDeleteParams{GrantID: g.ID, Op: work}); err != nil {
						return none, err
					}
				}
				note["error"], note["probe"] = why, contract.AccessCheckResult{At: nowMs(), Error: &why}
			}
			for field, v := range note {
				if err := q.db().AccessGrantNote(q.ctx(), db.AccessGrantNoteParams{ID: g.ID, Field: field, Value: jsonBytes(v)}); err != nil {
					return none, err
				}
			}
		}
		return none, nil
	})
	publish(q)
	return err
}

// accessRegive queues the recipe of every grant of the checked server that a move stopped: same scope, no new approval.
func accessRegive(q *Request, server string) error {
	_, err := unscoped(q, func() (struct{}, error) {
		var none struct{}
		rows, err := q.db().AccessGrantList(q.ctx(), "")
		if err != nil {
			return none, err
		}
		for _, row := range rows {
			g := accessGrantOf(db.AccessGrantGetRow(row))
			if g.ServerID != server || g.Moved == "" || g.State != "failed" || g.ExpiresAt != nil && !g.ExpiresAt.After(time.Now()) {
				continue
			}
			if err := accessQueue(q, g.ID, "provisioning", "provision"); err != nil {
				return none, err
			}
		}
		return none, nil
	})
	return err
}

// accessServerMoveAsk: the agent's way to a move: one approval card to the owner; nothing changes before Approve.
func accessServerMoveAsk(q *Request, r *contract.AccessServerMoveAskRequest) (contract.AccessServerMoveAskReply, error) {
	no := contract.AccessServerMoveAskReply{}
	reason, via := strings.TrimSpace(r.Reason), deref(r.Via)
	if r.RequestId == "" || len(r.RequestId) > 200 || reason == "" || len([]rune(reason)) > 1000 || !accessAddress.MatchString(r.Address) || via == r.Id {
		return no, fail(400, "Expected requestId, address (host or host:port), an optional via (another server's id) and a reason of at most 1000 characters")
	}
	if !fullAccess(q.person) { // the card names addresses, which only full access reads
		return no, fail(403, "A server is moved for a person with full access")
	}
	var old, jump *accessServer
	if err := q.app.store.Read(q.ctx(), q, func(q *Request) (err error) {
		if _, err = projectContext(q, r.ProjectId); err != nil {
			return err
		}
		if old, err = accessServerGet(q, r.Id); err == nil && via != "" {
			jump, err = accessServerGet(q, via)
		}
		return err
	}); err != nil {
		return no, err
	}
	reply := func(state, question string) contract.AccessServerMoveAskReply {
		return contract.AccessServerMoveAskReply{Id: r.Id, State: state, QuestionId: optStr(question)}
	}
	switch {
	case old == nil:
		return no, fail(404, "Unknown access server "+r.Id)
	case via != "" && (jump == nil || jump.EnrolledAt == nil):
		return no, fail(409, "Jump server "+via+" is not enrolled")
	case old.Move != nil && old.Move.RequestID == r.RequestId:
		if old.Move.To.Address != r.Address || old.Move.To.Via != via {
			return no, fail(409, "Request "+r.RequestId+" already names another address: use a new requestId")
		}
		return reply(old.Move.State, old.Move.QuestionID), nil
	}
	signer, err := accessKey("provisioner")
	if err != nil {
		return no, err
	}
	ctx, cancel := context.WithTimeout(q.ctx(), accessCallBudget)
	defer cancel()
	key, err := accessLearnKey(ctx, r.Id, r.Address, jump, signer)
	// Before the approval the jump server goes back to the rule it had.
	var back error
	switch {
	case jump == nil:
	case deref(old.Via) != via:
		back = accessJump(ctx, jump, signer, "jump-deny", "provisioner@"+r.Id)
	case old.Address != r.Address:
		back = accessJumpAllow(ctx, jump, signer, r.Id, old.Address)
	}
	if err == nil {
		err = back
	}
	if err != nil {
		return no, fail(409, err.Error())
	}
	var out contract.AccessServerMoveAskReply
	err = q.app.store.Write(q.ctx(), q, []string{GLOBAL}, func(q *Request) error {
		cur, err := accessServerGet(q, r.Id)
		if err != nil || cur == nil {
			return fail(409, "Server "+r.Id+" changed: ask again")
		}
		to := accessSpot{Address: r.Address, Via: via, HostKey: key}
		if cur.spot() == to {
			out = reply("moved", "")
			return nil
		}
		if cur.Move != nil && cur.Move.State == "asked" {
			if err := questionsWithdraw(q, []string{cur.Move.QuestionID}); err != nil {
				return err
			}
		}
		from := cur.spot()
		line := func(s accessSpot) string {
			through := ""
			if s.Via != "" {
				through = " behind jump server " + s.Via
			}
			return s.Address + through + ", host key " + accessKeyFingerprint(s.HostKey)
		}
		scope := approvalScope{RequestID: "move:" + r.Id, Action: "access", Risk: "radical",
			What: "server " + r.Id + " has moved: reach it at the new address and give its approved access again: " + reason, Where: r.Id}
		detail := "Old: " + line(from) + "\nNew: " + line(to) +
			"\nAfter Approve: access from " + r.Id + " stops until a person runs the enroll command as root on the new server and access_server_check passes. " +
			"Fleet then gives the approved grants again with the same scope. The old server is not touched."
		qid, err := accessSendQuestion(q, scope, detail, r.ProjectId, actor(q, "operator"), "access:move:"+r.Id+":"+newID(), struct {
			Approval approvalScope `json:"approval"`
		}{scope})
		if err != nil {
			return err
		}
		out = reply("asked", qid)
		return q.db().AccessServerNote(q.ctx(), db.AccessServerNoteParams{ID: r.Id, Move: jsonBytes(accessMove{RequestID: r.RequestId, QuestionID: qid, State: "asked", To: to, From: from})})
	})
	return out, err
}

// accessMoveEnded: the answer of a move card. Approve moves the record when it still is what the card showed as old.
func accessMoveEnded(q *Request, questionID string, ev questionEvent) error {
	rows, err := q.db().AccessServerList(q.ctx())
	if err != nil {
		return err
	}
	for _, row := range rows {
		s := &accessServer{AccessServerGetRow: db.AccessServerGetRow(row)}
		_ = json.Unmarshal(row.Payload, &s.accessServerPayload)
		m := s.Move
		if m == nil || m.QuestionID != questionID || m.State != "asked" {
			continue
		}
		approved := false
		switch {
		case ev.To == "withdrawn":
			m.State = "withdrawn"
		case deref(ev.Answer) != approvalYes:
			m.State = "declined"
		case s.spot() != m.From:
			m.State = "stale"
		default:
			m.State, approved = "moved", true
		}
		if err := q.db().AccessServerNote(q.ctx(), db.AccessServerNoteParams{ID: s.ID, Move: jsonBytes(m)}); err != nil {
			return err
		}
		if approved {
			return accessMoveTo(q, s, m.To)
		}
	}
	return nil
}
