package main

// The signature: who acted, in one short form (docs/contracts/signature.md). signatureOf is the only place that builds it.
// It is a label: no right and no routing reads it, they read the record.

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	unicodenorm "golang.org/x/text/unicode/norm"

	"fleet/contract"
	"fleet/coordinator/db"
)

// signatureOf: a run or a session has all three parts, a bot no whom, a person only whom.
func signatureOf(agent, work, whom string) contract.Signature {
	s := contract.Signature{Agent: optStr(agent), Work: work, Whom: whom}
	if work != "" && whom != "" {
		whom = "for " + whom
	}
	s.Text = strings.Join(slices.DeleteFunc([]string{productCode(agent), work, whom}, func(w string) bool { return w == "" }), " ")
	return s
}

func productCode(harness string) string {
	for _, h := range contract.Vocabulary.Harnesses {
		if h.ID == harness {
			return h.BalanceToken
		}
	}
	return ""
}

// productOf: the product that a client's stated name means ("claude-code 2.1", "codex-mcp-client"); "" for another one.
func productOf(claim string) string {
	for _, h := range contract.Vocabulary.Harnesses {
		if h.BalanceToken != "" && strings.Contains(strings.ToLower(claim), h.ID) {
			return h.ID
		}
	}
	return ""
}

// oneForm: the text in one Unicode form, so a letter with its mark is one letter.
func oneForm(text string) string { return unicodenorm.NFC.String(text) }

var signatureDropped = regexp.MustCompile(`[^\p{L}\p{N}]`)

// signatureWord: a name as one word of letters and digits, cut to letters when it is not 0.
func signatureWord(name string, letters int) string {
	runes := []rune(signatureDropped.ReplaceAllString(oneForm(name), ""))
	if letters > 0 {
		runes = runes[:min(len(runes), letters)]
	}
	return string(runes)
}

const signatureLetters = 6

// whomOf: the person whom an agent works for, or none when the record names nobody. A shared login names no person.
func whomOf(q *Request, email, none string) string {
	if email == "" {
		return none
	}
	name, _, _ := strings.Cut(email, "@")
	if p := q.peopleSnapshot().person(email); p != nil {
		if p.machine() {
			return "unnamed"
		}
		name = firstString(p.Name, name)
	}
	return signatureWord(name, signatureLetters)
}

// questionReceiptDirector freezes the established director label without exposing their email.
func questionReceiptDirector(q *Request) string {
	if byAgent(q) && q.person != nil {
		return whomOf(q, q.person.Email, "")
	}
	return ""
}

// sessionLive: a session counts as live for this long after its last call.
const sessionLive = time.Hour

type signedSession struct {
	text string
	last time.Time
}

// signed says whether the session is live and has its signature, and counts the call.
func (h *agentHubState) signed(session string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.signatures[session]
	if !ok || time.Since(s.last) >= sessionLive {
		return false
	}
	s.last = time.Now()
	h.signatures[session] = s
	return true
}

// sign gives the session the first signature that no other live session has: the one it had, else the plain one, /2, /3...
func (h *agentHubState) sign(session string, had *contract.Signature, agent, work, whom string) contract.Signature {
	h.mu.Lock()
	defer h.mu.Unlock()
	taken := map[string]bool{}
	for other, s := range h.signatures {
		if time.Since(s.last) >= sessionLive {
			delete(h.signatures, other)
		} else if other != session {
			taken[strings.ToLower(s.text)] = true
		}
	}
	s := signatureOf(agent, work, whom)
	if had != nil {
		if base, _, _ := strings.Cut(had.Work, "/"); base == work && deref(had.Agent) == agent && had.Whom == whom {
			s = *had
		}
	}
	for n := 1; taken[strings.ToLower(s.Text)]; n++ {
		s = signatureOf(agent, work, whom)
		if n > 1 {
			s = signatureOf(agent, work+"/"+strconv.Itoa(n), whom)
		}
	}
	h.signatures[session] = signedSession{s.Text, time.Now()}
	return s
}

// recall fills the live signatures of a coordinator that has just started, so no new session takes one of them.
func (h *agentHubState) recall(q *Request) error {
	h.mu.Lock()
	known := h.signatures != nil
	h.mu.Unlock()
	if known {
		return nil
	}
	rows, err := q.db().LiveSignatures(q.ctx())
	h.mu.Lock()
	defer h.mu.Unlock()
	if err == nil && h.signatures == nil {
		h.signatures = map[string]signedSession{}
		for _, r := range rows {
			h.signatures[outsideSessionPrefix+r.Session] = signedSession{r.Text, r.Last.Time}
		}
	}
	return err
}

// nameSession gives the calling session its signature at its first call, at a new title and at a call after a long silence,
// and keeps it as an audit record. An act has the signature of its time (outsideSession.signature). A failure stops no
// call: the next one tries again.
func (a *App) nameSession(ctx context.Context, r *http.Request, call *hubFleetCall, titled bool) {
	session, h := call.session(), a.hub()
	if call.sessionID == "" || !titled && h.signed(session) {
		return
	}
	q := &Request{app: a, r: r.WithContext(ctx), person: call.auth.person, hubFleet: call}
	err := a.store.Write(ctx, q, []string{"agent-conn:" + call.auth.connID}, func(q *Request) error {
		return unscopedNoVal(q, func() error {
			if err := h.recall(q); err != nil {
				return err
			}
			target := sessionTitleTarget(session)
			stated, err := q.db().SessionStated(q.ctx(), []string{target, sessionTitleTarget(call.auth.connID)})
			if err != nil {
				return err
			}
			var title, machine string
			var had *contract.Signature
			for _, s := range stated {
				_ = json.Unmarshal(s.Value, map[string]any{"title": &title, "machine": &machine, "signature": &had}[s.Field])
			}
			host, err := liveHost(q, machine)
			if err != nil {
				return err
			}
			names := []string{signatureWord(title, signatureLetters)}
			if host != nil { // its display name, whole; a stated machine that Fleet does not know names nothing
				names = append(names, signatureWord(deref(host.Name), 0))
			}
			borrowed := []string{"Fleet", "for", "unnamed"} // "Session" is the word without a name
			for _, h := range contract.Vocabulary.Harnesses {
				borrowed = append(borrowed, h.BalanceToken)
			}
			bots, err := q.db().BotNames(q.ctx())
			if err != nil {
				return err
			}
			for _, name := range bots {
				borrowed = append(borrowed, signatureWord(name, 0))
			}
			work := "Session"
			for _, word := range names {
				if word != "" && !slices.ContainsFunc(borrowed, func(b string) bool { return strings.EqualFold(b, word) }) {
					work = word
					break
				}
			}
			s := h.sign(session, had, productOf(call.auth.clientClaim), work, whomOf(q, call.auth.person.Email, "unnamed"))
			if had != nil && had.Text == s.Text {
				return nil
			}
			return audit(q, target, "signature", nil, s, auditExtra{})
		})
	})
	if err != nil {
		h.mu.Lock()
		delete(h.signatures, session)
		h.mu.Unlock()
		log.Printf("signature: the session keeps none until its next call: %v", err)
	}
}

// signedAs: the signature of a stored actor at the time of the act (0: now), nil for "".
func signedAs(q *Request, actor string, at float64) (*contract.Signature, error) {
	e := []contract.HistoryEntry{{Actor: &actor, At: at}}
	err := resolveHistoryActors(q, e)
	return e[0].Signature, err
}

// actingAs: the signature of who makes this request, "" for nobody. Its own run and bot count, whatever the person may see.
func actingAs(q *Request) (string, error) {
	s, err := unscoped(q, func() (*contract.Signature, error) { return signedAs(q, actingNow(q, ""), 0) })
	if err != nil || s == nil {
		return "", err
	}
	return s.Text, nil
}

// signText puts in place of each stored actor the signature of who it names, all by one lookup.
func signText(q *Request, stored ...*string) error {
	names, err := outsideActs(q, nil, nil, stored...)
	for _, s := range stored {
		if name := names[deref(s)]; name != "" {
			*s = name
		}
	}
	return err
}

// senderOf: who sent the message that started a run. sentBy keeps the person whose rights it has; a run or an outside session
// that wrote it, or Fleet for a step of a pipeline and the first start of a task, is in traceActor. What Fleet sends in its
// own name stays Fleet's.
func senderOf(sentBy, traceActor string) string {
	wrote := strings.HasPrefix(traceActor, "execution:") || strings.HasPrefix(traceActor, outsideSessionPrefix) || traceActor == "fleet"
	if wrote && !strings.EqualFold(sentBy, "Fleet") {
		return traceActor
	}
	return sentBy
}

// signSenders names the sender of each message record for agents as the conversation page does, so that no agent takes a
// text of Fleet or of a run for a person's word. rightsOf keeps the stored person, whose rights the message has. by gives
// the record that knows who wrote it: the run that the message started, or the waiting message itself.
func signSenders[M ~map[string]json.RawMessage](q *Request, messages []M, by func(M) M) error {
	senders := make([]contract.HistoryEntry, len(messages))
	for i, m := range messages {
		record := by(m)
		writer := rawText(record["traceActor"])
		var from starter
		if json.Unmarshal(record["startedBy"], &from) == nil && len(from) > 0 && from[0] == "fleet:"+string(fleetTask) {
			writer = "fleet" // as trace_actor in queries/threads.sql
		}
		sender := firstString(rawText(m["writer"]), senderOf(rawText(m["sentBy"]), firstString(rawText(record["actingSession"]), writer)))
		delete(m, "writer")
		senders[i].Actor = &sender
		senders[i].At, _ = jsonNumber(record["createdAt"])
	}
	if err := resolveHistoryActors(q, senders); err != nil {
		return err
	}
	for i, m := range messages {
		if stored := rawText(m["sentBy"]); stored != "" {
			m["sentBy"] = jsonBytes(senders[i].Actor)
			if rights := rightsOf(stored); rights != nil {
				m["rightsOf"] = jsonBytes(rights)
			}
		}
	}
	return nil
}

// rightsOf: the person that a stored actor names, for the field beside the signature; nil when it names no person.
func rightsOf(stored string) *string {
	if !strings.Contains(stored, "@") {
		return nil
	}
	return &stored
}

// signQuestions names who asked and who answered each project question of a reply. rightsOf keeps the stored person of the
// answer. What decides by either of them reads the question's row.
func signQuestions(q *Request, questions ...*contract.ProjectQuestion) error {
	var subjects []string
	var stored []*string
	for _, v := range questions {
		subjects, stored = append(subjects, "question:"+v.Id), append(stored, &v.Actor, v.AnsweredBy)
	}
	names, err := outsideActs(q, nil, subjects, stored...)
	if err != nil {
		return err
	}
	var answered []string
	for _, v := range questions {
		if v.State == "answered" {
			answered = append(answered, v.Id)
		}
	}
	receipts, err := answerReceipts(q, answered)
	if err != nil {
		return err
	}
	for i, v := range questions {
		v.RightsOf = rightsOf(deref(v.AnsweredBy))
		v.Actor = deref(personOr(&v.Actor, names, subjects[i]+" asked"))
		v.AnsweredBy = personOr(v.AnsweredBy, names, subjects[i]+" answered")
		if receipt, ok := receipts[v.Id]; ok {
			v.AnswerReceipt = questionReceiptView(receipt)
		}
	}
	return nil
}

// signedQuestion: an operation whose reply is one project question, signed.
func signedQuestion[R any](f func(*Request, *R) (contract.ProjectQuestion, error)) func(*Request, *R) (contract.ProjectQuestion, error) {
	return func(q *Request, r *R) (contract.ProjectQuestion, error) {
		v, err := f(q, r)
		if err == nil {
			err = signQuestions(q, &v)
		}
		return v, err
	}
}

// answererOf: the signature of who answered the question whose row names by; "" for nobody.
func answererOf(q *Request, question, by string) (string, error) {
	names, err := outsideActs(q, nil, []string{"question:" + question}, &by)
	return deref(personOr(&by, names, "question:"+question+" answered")), err
}

// signature: the one the session had at the time of the act (0: now). An act older than the session's first signature reads
// the title of its time.
func (s outsideSession) signature(q *Request, stated []db.SessionStatedRow, at float64) contract.Signature {
	work := "Session"
	var given *contract.Signature
	for _, row := range stated {
		if row.Target != s.titleTarget() || at > 0 && float64(row.At.UnixMilli()) > at {
			continue
		}
		var title string
		switch row.Field {
		case "signature":
			given = &contract.Signature{}
			_ = json.Unmarshal(row.Value, given)
		case "title":
			_ = json.Unmarshal(row.Value, &title)
			work = firstString(signatureWord(title, signatureLetters), work)
		}
	}
	if given != nil {
		return *given
	}
	return signatureOf(productOf(s.claim), work, whomOf(q, s.email, "unnamed"))
}
