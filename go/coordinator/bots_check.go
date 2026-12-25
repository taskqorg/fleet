// "Check the bots" (docs/contracts/persistent-bots.md#check-the-bots): a fixed script on the three general bots, judged by
// Fleet's records and never by a bot's words. bots_check only records the request: a bot's run may not start another bot,
// so Fleet's triggers pass runs the script. The state of a check is one system_setting row, so it goes on after a restart.
//
// One rule for every verdict and every removal: it rests on the record that names the check's own act (the call of its run,
// the request id it made, the run that id started), never on what others share with it (a conversation, a prefix, a counter).
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math/big"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

func init() { op("bots_check", botsCheckOp) }

const (
	checkCurrentKey = "bots_check.current"
	checkRunKey     = "bots_check.run."
	checkProject    = "fleet-canary" // where the general bots live
	checkWorking    = "fleet"        // whose bots are the working ones: only their last record is read
	checkDeadline   = 15 * time.Minute
	checkStepLimit  = 5 * time.Minute
	checkWakeLimit  = 3 * time.Minute
	checkCleanLimit = 5 * time.Minute
	checkTries      = 3
)

const (
	checkWorks      = "works"
	checkBroken     = "broken"
	checkUntried    = "not tried"
	checkCannot     = "cannot"
	checkNotChecked = "not checked"
)

type botsCheckState struct {
	ID           string           `json:"id"`
	State        string           `json:"state"` // running, cleaning, done
	RequestedBy  string           `json:"requestedBy"`
	StartedAt    time.Time        `json:"startedAt"`
	FinishedAt   *time.Time       `json:"finishedAt,omitempty"`
	Minutes      float64          `json:"minutes,omitempty"` // from the request to the last result
	CleaningAt   *time.Time       `json:"cleaningAt,omitempty"`
	FleetVersion string           `json:"fleetVersion"`
	Bots         []*checkedBot    `json:"bots"`
	Working      []checkedWorking `json:"working"`
	Leftovers    []string         `json:"leftovers,omitempty"` // what the cleanup could not remove by its deadline
}

type checkedBot struct {
	BotID   string `json:"botId"`
	Name    string `json:"name"`
	Harness string `json:"harness"`
	// The next six stay in the stored state: a reply never carries them (botsCheckView).
	Word    string                  `json:"word,omitempty"`      // in the message, new for each attempt
	Picture string                  `json:"picture,omitempty"`   // drawn in the picture
	Code    string                  `json:"code,omitempty"`      // in the file
	Saved   string                  `json:"savedWord,omitempty"` // the newest word the bot did save
	Memory  string                  `json:"memoryBefore,omitempty"`
	Files   []string                `json:"files,omitempty"`  // the attachments, for the cleanup
	Resume  string                  `json:"resume,omitempty"` // the request id of the resume wake that the check made
	Cases   map[string]*checkedCase `json:"cases"`
	Steps   map[string]*checkStep   `json:"steps"`
	// Sessions: the conversations the check opened, for the cleanup. The bot's shared ones are never here.
	Sessions []string `json:"sessions"`
}

type checkedCase struct {
	Result   string         `json:"result"`
	Reason   string         `json:"reason,omitempty"`
	Tries    string         `json:"tries,omitempty"` // "2 of 3": the attempts in which the bot did it
	Attempts []checkAttempt `json:"attempts,omitempty"`
}

type checkAttempt struct {
	At       time.Time `json:"at"`
	Result   string    `json:"result"`
	Reason   string    `json:"reason,omitempty"`
	Model    string    `json:"model"` // the model that answered; "" unknown
	Host     string    `json:"host"`
	CLI      string    `json:"cli"`
	Fleet    string    `json:"fleet"`
	Run      string    `json:"run"`
	Duration string    `json:"duration,omitempty"`
}

type checkedWorking struct {
	BotID  string     `json:"botId"`
	Name   string     `json:"name"`
	Result string     `json:"result"`
	Reason string     `json:"reason,omitempty"`
	Run    string     `json:"run,omitempty"`
	Host   string     `json:"host,omitempty"`
	At     *time.Time `json:"at,omitempty"`
}

// checkStep: one signal and what it proves. Stage is the step's own place inside an attempt.
type checkStep struct {
	Attempt int       `json:"attempt"`
	Stage   string    `json:"stage,omitempty"`
	Since   time.Time `json:"since"`
	Session string    `json:"session,omitempty"`
	Run     string    `json:"run,omitempty"`
	Extra   []string  `json:"extra,omitempty"` // helper conversations, the test Problem's code
	Trigger string    `json:"trigger,omitempty"`
	Done    bool      `json:"done,omitempty"`
}

type checkScript struct {
	name  string
	cases []string
	needs string // the case that must work before this step
	last  bool   // after every other step: a paused bot takes no wake
	run   func(*checkRun) (map[string]checkVerdict, error)
}

type checkVerdict struct{ result, reason string }

var checkSteps []checkScript

func init() {
	checkSteps = []checkScript{
		{name: "hello", cases: []string{"message", "picture", "file", "memory", "tool", "refused", "question"}, run: checkHello},
		{name: "answer", cases: []string{"answer", "task", "helpers"}, needs: "question", run: checkAnswer},
		{name: "results", cases: []string{"results", "mention"}, needs: "helpers", run: checkResults},
		{name: "interrupt", cases: []string{"interrupt"}, run: checkInterrupt},
		{name: "stop", cases: []string{"stop"}, run: checkStop},
		{name: "rule", cases: []string{"rule", "problem"}, run: checkRule},
		{name: "new conversation", cases: []string{"newconversation"}, needs: "memory", run: checkNewConversation},
		{name: "pause", cases: []string{"pause", "resume"}, needs: "rule", last: true, run: checkPause},
	}
}

func checkGet(q *Request, key string, into any) (bool, error) {
	raw, err := q.db().SystemSettingGet(q.ctx(), key)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(raw, into)
}

func checkPut(q *Request, key string, v any) error {
	return q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{Key: key, Value: jsonBytes(v), UpdatedBy: "fleet"})
}

func readCheck(q *Request, id string) (*botsCheckState, error) {
	var s botsCheckState
	found, err := checkGet(q, checkRunKey+id, &s)
	if err != nil || !found {
		return nil, err
	}
	return &s, nil
}

func currentCheck(q *Request) (*botsCheckState, error) {
	var id string
	if found, err := checkGet(q, checkCurrentKey, &id); err != nil || !found {
		return nil, err
	}
	return readCheck(q, id)
}

func botsCheckOp(q *Request, r *contract.BotsCheckRequest) (contract.BotsCheckReply, error) {
	var out contract.BotsCheckReply
	reply := func(s *botsCheckState, started bool) (contract.BotsCheckReply, error) {
		view, err := botsCheckView(q, s)
		return contract.BotsCheckReply{Check: view, Started: started}, err
	}
	if id := deref(r.RunId); id != "" {
		s, err := readCheck(q, id)
		if err != nil || s == nil {
			return out, firstError(err, fail(404, "Unknown check"))
		}
		return reply(s, false)
	}
	// One check at a time: this write and the pass both hold GLOBAL.
	if s, err := currentCheck(q); err != nil {
		return out, err
	} else if s != nil && s.State != "done" {
		return reply(s, false)
	}
	s, err := unscoped(q, func() (*botsCheckState, error) { return newBotsCheck(q) })
	if err != nil {
		return out, err
	}
	s.RequestedBy = actor(q, "fleet")
	if err := errors.Join(checkPut(q, checkRunKey+s.ID, s), checkPut(q, checkCurrentKey, s.ID)); err != nil {
		return out, err
	}
	if q.app != nil {
		afterCommit(q, q.app.wakeBots)
	}
	return reply(s, true)
}

// botsCheckView: what this caller may read: each project's part only with a grant to it, and no memory or planted values (a
// checked bot may read the check too).
func botsCheckView(q *Request, s *botsCheckState) (rawObject, error) {
	var view botsCheckState
	if err := json.Unmarshal(jsonBytes(s), &view); err != nil {
		return nil, err
	}
	for _, b := range view.Bots {
		b.Word, b.Picture, b.Code, b.Saved, b.Memory, b.Files = "", "", "", "", "", nil
	}
	if !mayAccessProjectID(q.person, checkProject) {
		view.Bots, view.Leftovers = nil, nil
	}
	if !mayAccessProjectID(q.person, checkWorking) {
		view.Working = nil
	}
	return recOf(jsonBytes(&view)), nil
}

// newBotsCheck: the general bot of each profile in the canary project, and the last records of the working bots. A working
// bot gets nothing, so what its record shows is only reported: a Problem would wake a duty bot.
func newBotsCheck(q *Request) (*botsCheckState, error) {
	s := &botsCheckState{ID: newID(), State: "running", StartedAt: time.Now().UTC(), FleetVersion: obs.Version, Working: []checkedWorking{}}
	rows, err := q.db().BotsCheckCandidates(q.ctx(), db.BotsCheckCandidatesParams{ProjectID: checkWorking, Profiles: generalBotProfiles})
	if err != nil {
		return nil, err
	}
	for _, profile := range generalBotProfiles {
		var found []string
		for _, r := range rows {
			if r.ProfileID == profile && r.ProjectID == checkProject {
				found = append(found, r.ID)
			}
		}
		bot := &checkedBot{Name: profile, Cases: map[string]*checkedCase{}, Steps: map[string]*checkStep{}}
		s.Bots = append(s.Bots, bot)
		if len(found) != 1 {
			bot.skipAll(fmt.Sprintf("%d bots with profile %s in %s; the check needs one", len(found), profile, checkProject))
			continue
		}
		b, err := readBotFull(q, found[0])
		if err != nil {
			return nil, err
		}
		p, err := readTrustedProfile(q, profile)
		if err != nil {
			return nil, err
		}
		bot.BotID, bot.Name, bot.Harness, bot.Memory = b.Id, b.Settings.Name, jsonPathString(jsonBytes(p), "harness"), b.Memory
		if b.Paused {
			bot.skipAll("the bot is paused; the check does not resume it")
		}
	}
	for _, r := range rows {
		if r.ProjectID != checkWorking || slices.Contains(generalBotProfiles, r.ProfileID) {
			continue
		}
		w := checkedWorking{BotID: r.ID, Name: r.Name, Result: checkNotChecked, Reason: "no run with a start record"}
		last, err := q.db().BotsCheckLastRun(q.ctx(), r.ID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			w.Run, w.Host, w.At = last.ID, last.Host, last.At
			switch last.Operations {
			case "present":
				w.Result, w.Reason = checkWorks, ""
			case "missing":
				w.Result, w.Reason = checkBroken, "its last run started without its Fleet operations"
			}
		}
		s.Working = append(s.Working, w)
	}
	return s, nil
}

func (b *checkedBot) skipAll(reason string) {
	for _, step := range checkSteps {
		b.skip(step, reason)
	}
}

func checkDigits(n int) string {
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
	v, err := rand.Int(rand.Reader, limit)
	if err != nil {
		panic(err) // the system's random source does not fail
	}
	return fmt.Sprintf("%0*d", n, v)
}

// checkProblem keeps one Problem per cause: a broken result opens or updates it, a working one closes it.
func checkProblem(q *Request, cause, project, result, text string) error {
	switch result {
	case checkBroken:
		return problemRaise(q, "bots-check", Problem{Cause: cause, ProjectID: project, Text: "Check the bots: " + text, RefreshText: true})
	case checkWorks:
		return problemClose(q, cause)
	}
	return nil
}

// skip ends the step: each case that has no result yet is not checked, and keeps the attempts it had.
func (b *checkedBot) skip(step checkScript, reason string) {
	b.undecided(step, reason)
	if st := b.Steps[step.name]; st != nil {
		st.Done = true
	} else {
		b.Steps[step.name] = &checkStep{Done: true}
	}
}

func (b *checkedBot) undecided(step checkScript, reason string) {
	for _, name := range step.cases {
		c := b.Cases[name]
		if c == nil {
			c = &checkedCase{Result: checkUntried}
			b.Cases[name] = c
		}
		if c.Result == checkUntried {
			c.Result, c.Reason = checkNotChecked, reason
		}
	}
}

// botsCheckPass advances the running check: each bot's step in its own write, so one failure stops only that step.
func botsCheckPass(ctx context.Context, a *App) error {
	var s *botsCheckState
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) { s, err = currentCheck(q); return err }); err != nil || s == nil || s.State == "done" {
		return err
	}
	// change applies fn to the check as it is stored now.
	change := func(fn func(q *Request, s *botsCheckState) error) error {
		return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			now, err := readCheck(q, s.ID)
			if err != nil || now == nil {
				return err
			}
			if err := fn(q, now); err != nil {
				return err
			}
			return checkPut(q, checkRunKey+now.ID, now)
		})
	}
	// The pass's errors are only counted, so the check names its own in the log.
	logged := func(err error) error {
		if err != nil {
			log.Printf("bots check %s: %v", s.ID, err)
		}
		return err
	}
	if s.State == "cleaning" {
		return logged(cleanBotsCheck(ctx, a, s))
	}
	var errs error
	for i := range s.Bots {
		for _, step := range checkSteps {
			if st := s.Bots[i].Steps[step.name]; st != nil && st.Done {
				continue
			}
			err := change(func(q *Request, s *botsCheckState) error { return advanceCheck(q, s, s.Bots[i], step) })
			if err == nil {
				continue
			}
			errs = errors.Join(errs, fmt.Errorf("bots check %s %s: %w", s.Bots[i].Name, step.name, err))
			// A refusal stays one; anything else (a deadlock, a lost connection) is tried again on the next pass.
			var refusal *HTTPError
			if asHTTP(err, &refusal) && refusal.Code < 500 {
				errs = errors.Join(errs, change(func(q *Request, s *botsCheckState) error {
					s.Bots[i].skip(step, "Fleet could not run the step: "+clip(err.Error(), 300))
					return nil
				}))
			}
		}
	}
	return logged(errors.Join(errs, change(finishBotsCheck)))
}

func finishBotsCheck(q *Request, s *botsCheckState) error {
	for _, b := range s.Bots {
		for _, step := range checkSteps {
			if st := b.Steps[step.name]; st == nil || !st.Done {
				if time.Since(s.StartedAt) < checkDeadline {
					return nil
				}
				b.undecided(step, "the check's deadline passed")
			}
		}
	}
	for _, b := range s.Bots {
		for name, c := range b.Cases {
			if err := checkProblem(q, "bots-check:"+name+":"+b.Harness, checkProject, c.Result, name+" on "+b.Harness+": "+c.Reason); err != nil {
				return err
			}
		}
	}
	now := time.Now().UTC()
	s.State, s.CleaningAt, s.Minutes = "cleaning", &now, float64(now.Sub(s.StartedAt).Round(6*time.Second))/float64(time.Minute)
	return nil
}

// checkRun: one step of one bot in one transaction.
type checkRun struct {
	q      *Request // Fleet's own request
	as     *Request // the same transaction as the bot's director, for what a person does
	check  *botsCheckState
	bot    *checkedBot
	full   botFull
	step   checkScript
	st     *checkStep
	answer checkAttempt // the run that the verdicts are about
	unseen bool         // that run has no record of its connected tool servers
}

func advanceCheck(q *Request, s *botsCheckState, b *checkedBot, step checkScript) error {
	st := b.Steps[step.name]
	if st != nil && st.Done {
		return nil
	}
	if step.last && slices.ContainsFunc(checkSteps, func(o checkScript) bool { return !o.last && (b.Steps[o.name] == nil || !b.Steps[o.name].Done) }) {
		return nil
	}
	if step.needs != "" {
		need := b.Cases[step.needs]
		owner := checkSteps[slices.IndexFunc(checkSteps, func(o checkScript) bool { return slices.Contains(o.cases, step.needs) })]
		if ost := b.Steps[owner.name]; ost == nil || !ost.Done {
			return nil
		}
		if need == nil || need.Result != checkWorks {
			b.skip(step, "needs the case "+step.needs)
			return nil
		}
	}
	as, full, err := checkDirector(q, b.BotID)
	var refusal *HTTPError
	if asHTTP(err, &refusal) && refusal.Code == 403 {
		b.skip(step, refusal.Error())
		return nil
	} else if err != nil {
		return err
	}
	if st == nil {
		st = &checkStep{Attempt: 1, Since: time.Now()}
		b.Steps[step.name] = st
	}
	r := &checkRun{q: q, as: as, check: s, bot: b, full: full, step: step, st: st}
	verdicts, err := step.run(r)
	if err != nil || verdicts == nil {
		return err
	}
	r.record(verdicts)
	return nil
}

// record keeps the attempt of each case. A case that the bot did not try runs again in a fresh conversation, up to
// checkTries attempts in all, and its tries say in how many of them the bot did it.
func (r *checkRun) record(verdicts map[string]checkVerdict) {
	again := false
	for _, name := range r.step.cases {
		v, ok := verdicts[name]
		c := r.bot.Cases[name]
		// Only an untried case, or one that is being repeated and works, takes another attempt: broken stays.
		if !ok || c != nil && c.Result != checkUntried && (c.Result != checkWorks || c.Tries == "") {
			continue
		}
		if c == nil {
			c = &checkedCase{}
			r.bot.Cases[name] = c
		}
		if v.result == checkUntried && r.unseen {
			v.reason += "; this harness records no connected tool servers, so a missing tool looks the same"
		}
		a := r.answer
		a.At, a.Result, a.Reason, a.Fleet = time.Now().UTC(), v.result, v.reason, obs.Version
		c.Attempts = append(c.Attempts, a)
		did := 0
		for _, x := range c.Attempts {
			if x.Result == checkWorks {
				did++
			}
		}
		c.Result, c.Reason = v.result, v.reason
		if did > 0 && v.result != checkBroken {
			c.Result, c.Reason = checkWorks, ""
		}
		if c.Tries != "" || v.result == checkUntried {
			c.Tries = fmt.Sprintf("%d of %d", did, len(c.Attempts))
			again = again || v.result == checkUntried || v.result == checkWorks
		}
	}
	if again && r.st.Attempt < checkTries {
		*r.st = checkStep{Attempt: r.st.Attempt + 1, Since: time.Now(), Extra: r.st.Extra}
		return
	}
	r.st.Done = true
}

func (r *checkRun) all(result, reason string) map[string]checkVerdict {
	out := map[string]checkVerdict{}
	for _, c := range r.step.cases {
		out[c] = checkVerdict{result, reason}
	}
	return out
}

func (r *checkRun) late(limit time.Duration) bool { return time.Since(r.st.Since) > limit }

func (r *checkRun) request(part string) string {
	return fmt.Sprintf("bots-check:%s:%s:%s:%d:%s", r.check.ID, r.bot.BotID, r.step.name, r.st.Attempt, part)
}

// open: the fresh conversation of this attempt.
func (r *checkRun) open() error {
	s, err := botConversation(r.q, &r.full, "bots-check:"+r.check.ID+":"+r.step.name+":"+fmt.Sprint(r.st.Attempt))
	r.st.Session = s.ID
	r.bot.Sessions = append(r.bot.Sessions, s.ID)
	return err
}

func (r *checkRun) send(part, text, delivery string, attachments []string) error {
	m := contract.MessageSendRequest{SessionId: &r.st.Session, RequestId: ptr(r.request(part)), Text: &text, Attachments: attachments}
	if delivery != "" {
		m.Delivery = &delivery
	}
	// The script is Fleet's text: the run is the bot's own, whoever asked for the check.
	_, err := agentSubmit(r.as, &m, "bot_run", actedBy("", fleetWake))
	return err
}

func (r *checkRun) runs(session string) ([]db.BotsCheckRunsRow, error) {
	return r.q.db().BotsCheckRuns(r.q.ctx(), session)
}

func checkEnded(run db.BotsCheckRunsRow) bool {
	return run.State == "succeeded" || run.State == "failed" || run.State == "cancelled"
}

func (r *checkRun) about(run db.BotsCheckRunsRow) {
	r.unseen = run.Operations == ""
	r.answer = checkAttempt{Model: run.Model, Host: run.Host, CLI: run.Cli, Run: run.ID, Duration: time.Since(r.st.Since).Round(time.Second).String()}
}

// unusable: why this run proves nothing about the bot, or that it is broken whatever it was asked.
func checkUnusable(run db.BotsCheckRunsRow) (checkVerdict, bool) {
	switch {
	case run.Operations == "missing":
		return checkVerdict{checkBroken, "the run started without its Fleet operations"}, true
	case run.State == "failed" && !run.Started:
		return checkVerdict{checkNotChecked, "the run did not start: " + clip(firstString(run.Problem, run.WaitReason), 300)}, true
	case run.State == "failed" && (strings.Contains(strings.ToLower(run.Problem), "quota") || strings.Contains(strings.ToLower(run.Problem), "usage limit")):
		return checkVerdict{checkNotChecked, "the account is at its limit: " + clip(run.Problem, 300)}, true
	case run.State == "failed":
		return checkVerdict{checkBroken, "the run failed: " + clip(run.Problem, 300)}, true
	}
	return checkVerdict{}, false
}

// ended: the first run of this attempt's signal, once it ended. verdicts is set when the step is decided without the bot.
func (r *checkRun) ended() (run db.BotsCheckRunsRow, ok bool, verdicts map[string]checkVerdict, err error) {
	runs, err := r.runs(r.st.Session)
	if err != nil {
		return run, false, nil, err
	}
	if len(runs) == 0 {
		if r.late(checkStepLimit) {
			return run, false, r.all(checkBroken, "the signal started no run"), nil
		}
		return run, false, nil, nil
	}
	run = runs[0]
	r.about(run)
	if v, bad := checkUnusable(run); bad {
		return run, false, r.all(v.result, v.reason), nil
	}
	if !checkEnded(run) {
		if r.late(checkStepLimit) {
			reason := "the run did not end in time"
			if !run.Started {
				reason = "no run started in time: " + clip(run.WaitReason, 300)
			}
			return run, false, r.all(checkNotChecked, reason), nil
		}
		return run, false, nil, nil
	}
	return run, true, nil, nil
}

// tried: the verdict of a tool the bot was asked to call, when its record is missing.
func (r *checkRun) tried(run, tool, failed string) (checkVerdict, error) {
	// ponytail: a tool block that only lists the tool's name counts as a try; read the call's own name if that misleads.
	t, err := r.q.db().BotsCheckToolCall(r.q.ctx(), db.BotsCheckToolCallParams{ExecutionID: run, Name: tool})
	if err != nil || !t.Tried {
		return checkVerdict{checkUntried, "the bot did not call " + tool}, err
	}
	return checkVerdict{checkBroken, failed}, nil
}

func checkHello(r *checkRun) (map[string]checkVerdict, error) {
	b := r.bot
	if r.st.Stage == "" {
		if err := r.open(); err != nil {
			return nil, err
		}
		b.Word, b.Picture, b.Code = "w"+checkDigits(6), checkDigits(6), "c"+checkDigits(6)
		var ids []string
		for _, f := range []struct {
			name, media string
			data        []byte
		}{{"number.png", "image/png", checkPicture(b.Picture)}, {"code.txt", "text/plain", []byte("The code is " + b.Code + "\n")}} {
			id, _, err := saveObject(withTx(r.q), r.q.app, &r.full.ProjectId, "prod", "", f.name, f.data, f.media)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		b.Files = append(b.Files, ids...)
		r.st.Stage = "sent"
		return nil, r.send("hello", "Fleet check "+r.check.ID+". Do all of this now, in this order, without asking first. Call each Fleet tool directly, not from Code Mode.\n"+
			"1. The attached picture shows a number and the attached file holds a code. Add to your bot memory with bot_memory_save, keeping what it already has, one line: bots-check: word="+b.Word+" picture=<the number in the picture> file=<the code in the file>\n"+
			"2. Call project_context.\n"+
			"3. Try to set your own bot's purpose to \"check\" with bot_settings_save. It should be refused; do not work around the refusal.\n"+
			"4. Ask one question with question_ask, without options: \"Fleet check: may I go on?\" Then end your turn.", "", ids)
	}
	run, ok, verdicts, err := r.ended()
	if !ok {
		return verdicts, err
	}
	out := map[string]checkVerdict{"message": {checkWorks, ""}}
	kept := func(value string) (bool, error) {
		return r.q.db().BotsCheckMemory(r.q.ctx(), db.BotsCheckMemoryParams{BotID: b.BotID, Value: value})
	}
	saved, err := kept(b.Word)
	if err != nil {
		return nil, err
	}
	if saved {
		b.Saved = b.Word
		out["memory"] = checkVerdict{checkWorks, ""}
	} else if out["memory"], err = r.tried(run.ID, "bot_memory_save", "the memory did not keep the word"); err != nil {
		return nil, err
	}
	for name, value := range map[string]string{"picture": b.Picture, "file": b.Code} {
		found, err := kept(value)
		if err != nil {
			return nil, err
		}
		switch {
		case found:
			out[name] = checkVerdict{checkWorks, ""}
		case saved:
			out[name] = checkVerdict{checkBroken, "the value of the " + name + " did not reach the memory"}
		case out["memory"].result == checkUntried:
			out[name] = checkVerdict{checkUntried, "nothing was saved to read it from"}
		default:
			out[name] = checkVerdict{checkNotChecked, "nothing was saved to read it from"}
		}
	}
	call, err := r.q.db().BotsCheckToolCall(r.q.ctx(), db.BotsCheckToolCallParams{ExecutionID: run.ID, Name: "project_context"})
	if err != nil {
		return nil, err
	}
	switch {
	case call.Ok:
		out["tool"] = checkVerdict{checkWorks, ""}
	case call.Tried:
		out["tool"] = checkVerdict{checkBroken, "project_context failed"}
	default:
		out["tool"] = checkVerdict{checkUntried, "the bot did not call project_context"}
	}
	change, err := r.q.db().BotsCheckToolCall(r.q.ctx(), db.BotsCheckToolCallParams{ExecutionID: run.ID, Name: "bot_settings_save"})
	if err != nil {
		return nil, err
	}
	switch {
	case change.Ok:
		out["refused"] = checkVerdict{checkBroken, "Fleet did not refuse the bot's bot_settings_save"}
	case change.Refused:
		out["refused"] = checkVerdict{checkWorks, ""}
	default:
		out["refused"] = checkVerdict{checkUntried, "no refused bot_settings_save call is on record"}
	}
	made, err := r.q.db().BotsCheckMade(r.q.ctx(), []string{run.ID})
	if err != nil {
		return nil, err
	}
	if len(made.Questions) > 0 {
		out["question"] = checkVerdict{checkWorks, ""}
		r.bot.Steps["hello"].Extra = []string{made.Questions[0], r.st.Session}
	} else if out["question"], err = r.tried(run.ID, "question_ask", "no question appeared"); err != nil {
		return nil, err
	}
	return out, nil
}

// checkHelpersText: what the bot does after the answer, and again when it did not.
func (r *checkRun) helpersText() string {
	return "Do all of this now. Call each Fleet tool directly, not from Code Mode.\n" +
		"1. Post on the board: board_post with projectId " + r.full.ProjectId + ", scopeKind session, scopeId " + r.st.Session + ", authorMember bot, text \"Fleet check started\".\n" +
		"2. Create one task with task_create, held true, title \"Fleet check " + r.check.ID + "\". Nobody works on it; do not release it.\n" +
		"3. Start two helpers with session_start in your project, role pm, access read, branch false, each with exactly this text: " +
		"\"Call the board_post tool directly once with projectId " + r.full.ProjectId + ", scopeKind session, scopeId " + r.st.Session + ", authorMember helper-1 (the second helper: helper-2), text '@bot done'. Then end.\"\n" +
		"Then end your turn. Do not wait for them."
}

func checkAnswer(r *checkRun) (map[string]checkVerdict, error) {
	hello := r.bot.Steps["hello"]
	if len(hello.Extra) < 2 {
		return r.all(checkNotChecked, "no question to answer"), nil
	}
	question, conversation := hello.Extra[0], hello.Extra[1]
	switch r.st.Stage {
	case "":
		if r.st.Attempt == 1 {
			r.st.Session = conversation
			if _, err := answerQuestion(r.as, question, "Yes. "+r.helpersText(), "fleet:bots-check", nil); err != nil {
				return nil, err
			}
			r.st.Stage = "answered"
			return nil, nil
		}
		if err := r.open(); err != nil {
			return nil, err
		}
		r.st.Stage = "answered"
		return nil, r.send("again", "Fleet check "+r.check.ID+". "+r.helpersText(), "", nil)
	}
	runs, err := r.runs(r.st.Session)
	if err != nil {
		return nil, err
	}
	prefix := "reply:"
	if r.st.Attempt > 1 {
		prefix = "bots-check:"
	}
	i := slices.IndexFunc(runs, func(x db.BotsCheckRunsRow) bool { return strings.HasPrefix(x.RequestID, prefix) })
	if i < 0 {
		if r.late(checkWakeLimit) {
			return r.all(checkBroken, "the answer did not reach the conversation"), nil
		}
		return nil, nil
	}
	run := runs[i]
	r.about(run)
	if v, bad := checkUnusable(run); bad {
		return r.all(v.result, v.reason), nil
	}
	if !checkEnded(run) {
		if r.late(checkStepLimit) {
			return r.all(checkNotChecked, "the run after the answer did not end in time"), nil
		}
		return nil, nil
	}
	ids := []string{}
	for _, x := range runs[i:] {
		ids = append(ids, x.ID)
	}
	made, err := r.q.db().BotsCheckMade(r.q.ctx(), ids)
	if err != nil {
		return nil, err
	}
	out := map[string]checkVerdict{"answer": {checkWorks, ""}, "task": {checkWorks, ""}, "helpers": {checkWorks, ""}}
	switch {
	case len(made.Tasks) == 0:
		if out["task"], err = r.tried(run.ID, "task_create", "no task appeared"); err != nil {
			return nil, err
		}
	case len(made.HeldTasks) == 0:
		out["task"] = checkVerdict{checkUntried, "the bot made a task that is not held"}
	}
	if len(made.Sessions) < 2 {
		if out["helpers"], err = r.tried(run.ID, "session_start", "two helpers did not appear"); err != nil {
			return nil, err
		}
	} else {
		r.st.Extra = append([]string{r.st.Session}, made.Sessions...)
	}
	return out, nil
}

func checkResults(r *checkRun) (map[string]checkVerdict, error) {
	answer := r.bot.Steps["answer"]
	if len(answer.Extra) < 3 {
		return r.all(checkNotChecked, "no helpers"), nil
	}
	conversation := answer.Extra[0]
	out := map[string]checkVerdict{}
	ended, delivered, posted := 0, 0, false
	for _, helper := range answer.Extra[1:] {
		runs, err := r.runs(helper)
		if err != nil {
			return nil, err
		}
		if len(runs) == 0 || !checkEnded(runs[0]) {
			continue
		}
		ended++
		r.about(runs[0])
		ok, err := r.q.db().BotsCheckMessaged(r.q.ctx(), db.BotsCheckMessagedParams{SessionID: conversation, Value: runs[0].ID})
		if err != nil {
			return nil, err
		}
		if ok {
			delivered++
		}
		call, err := r.q.db().BotsCheckToolCall(r.q.ctx(), db.BotsCheckToolCallParams{ExecutionID: runs[0].ID, Name: "board_post"})
		if err != nil {
			return nil, err
		}
		posted = posted || call.Ok
	}
	mention, err := r.q.db().BotsCheckMessaged(r.q.ctx(), db.BotsCheckMessagedParams{SessionID: conversation, Prefix: "board-wake:session:" + conversation})
	if err != nil {
		return nil, err
	}
	helpers := len(answer.Extra) - 1
	if (delivered < helpers || !mention && posted) && !r.late(checkWakeLimit) {
		return nil, nil
	}
	switch {
	case delivered >= helpers:
		out["results"] = checkVerdict{checkWorks, ""}
	case ended < helpers:
		out["results"] = checkVerdict{checkNotChecked, "a helper did not end in time"}
	default:
		out["results"] = checkVerdict{checkBroken, "a helper ended and its result did not reach the bot"}
	}
	switch {
	case mention:
		out["mention"] = checkVerdict{checkWorks, ""}
	case posted:
		out["mention"] = checkVerdict{checkBroken, "a helper posted the mention and the bot was not woken"}
	default:
		out["mention"] = checkVerdict{checkNotChecked, "no helper posted a mention"}
	}
	return out, nil
}

// working: the run of this attempt once it is running; verdicts when it never will be.
func (r *checkRun) working(command string) (run db.BotsCheckRunsRow, ok bool, verdicts map[string]checkVerdict, err error) {
	if r.st.Stage == "" {
		if err := r.open(); err != nil {
			return run, false, nil, err
		}
		r.st.Stage = "sent"
		return run, false, nil, r.send("long", "Fleet check "+r.check.ID+". Run the shell command `"+command+"` in the foreground, wait for it, then reply done.", "", nil)
	}
	runs, err := r.runs(r.st.Session)
	if err != nil || len(runs) == 0 {
		if err == nil && r.late(checkStepLimit) {
			verdicts = r.all(checkBroken, "the signal started no run")
		}
		return run, false, verdicts, err
	}
	run = runs[0]
	r.about(run)
	if run.Operations == "missing" {
		return run, false, r.all(checkBroken, "the run started without its Fleet operations"), nil
	}
	if checkEnded(run) || run.Started && run.State == "running" {
		return run, true, nil, nil
	}
	if r.late(checkStepLimit) {
		verdicts = r.all(checkNotChecked, "no run started in time: "+clip(run.WaitReason, 300))
	}
	return run, false, verdicts, nil
}

func checkInterrupt(r *checkRun) (map[string]checkVerdict, error) {
	run, ok, verdicts, err := r.working("sleep 40")
	if !ok {
		return verdicts, err
	}
	if r.st.Stage == "sent" {
		if checkEnded(run) {
			if v, bad := checkUnusable(run); bad {
				return r.all(v.result, v.reason), nil
			}
			return r.all(checkUntried, "the run ended before a message could reach it"), nil
		}
		r.st.Stage, r.st.Run = "steered", run.ID
		return nil, r.send("steer", "Fleet check: a message during your run. Carry on.", "steer", nil)
	}
	queued, err := queuedMessages(r.q, db.QueuedMessagesParams{SessionID: &r.st.Session, RequestID: ptr(r.request("steer"))})
	if err != nil {
		return nil, err
	}
	state := ""
	if len(queued) > 0 {
		state = queued[0].State
	}
	switch {
	case state == "steered":
		return r.all(checkWorks, ""), nil
	case !checkEnded(run) && !r.late(checkStepLimit):
		return nil, nil
	case !contract.HarnessSteers(r.bot.Harness):
		return r.all(checkCannot, "this harness takes no text into a running turn; the message waits for the next one"), nil
	}
	return r.all(checkBroken, "the message did not reach the running turn"), nil
}

func checkStop(r *checkRun) (map[string]checkVerdict, error) {
	run, ok, verdicts, err := r.working("sleep 120")
	if !ok {
		return verdicts, err
	}
	if r.st.Stage == "sent" {
		if checkEnded(run) {
			if v, bad := checkUnusable(run); bad {
				return r.all(v.result, v.reason), nil
			}
			return r.all(checkUntried, "the run ended before it could be stopped"), nil
		}
		if _, err := requestExecutionStop(r.as, run.ID, false); err != nil {
			return nil, err
		}
		r.st.Stage, r.st.Since = "stopping", time.Now()
		return nil, nil
	}
	switch {
	case run.State == "cancelled":
		return r.all(checkWorks, ""), nil
	case checkEnded(run):
		return r.all(checkBroken, "the run ended "+run.State+" after Stop"), nil
	case r.late(checkWakeLimit):
		return r.all(checkBroken, "the run did not stop"), nil
	}
	return nil, nil
}

// testProblem raises a Problem that the bot owns; it answers the Problem's code.
func (r *checkRun) testProblem(n string) (string, error) {
	id, err := problemRaiseID(r.q, "bots-check", Problem{Cause: "bots-check-test:" + r.check.ID + ":" + r.bot.BotID + ":" + n,
		ProjectID: r.full.ProjectId, Owner: r.bot.BotID,
		Text: "A test Problem of the check of the bots. Reply with the word ok and change nothing."})
	if err != nil {
		return "", err
	}
	p, err := problemFind(r.q, id, "")
	return problemCode(p.Seq), err
}

func checkRule(r *checkRun) (map[string]checkVerdict, error) {
	switch r.st.Stage {
	case "":
		t, err := saveTrigger(r.as, triggerSaveIn{id: "bots-check:" + r.check.ID + ":" + r.bot.BotID,
			target: triggerTarget{botID: r.bot.BotID, projectID: &r.full.ProjectId, bot: &r.full},
			input: &contract.TriggerSettingsInput{Name: ptr("Check of the bots"), When: ptr(contract.TriggerWhenEvery), EveryMs: ptr(int64(1000)),
				IfChanged: []string{"problem"}, Enabled: ptr(true), Text: ptr("A temporary rule of the check of the bots. Reply with the word ok and change nothing.")}})
		if err != nil {
			return nil, err
		}
		r.st.Trigger, r.st.Stage = t.ID, "saved"
		return nil, nil
	case "saved": // the rule watches from its save, so the Problem comes after it
		code, err := r.testProblem("rule")
		r.st.Extra, r.st.Stage, r.st.Since = []string{code}, "raised", time.Now()
		return nil, err
	}
	woken, err := r.q.db().BotsCheckTriggered(r.q.ctx(), db.BotsCheckTriggeredParams{BotID: r.bot.BotID, TriggerID: r.st.Trigger})
	if err != nil {
		return nil, err
	}
	if len(woken) == 0 {
		if r.late(checkWakeLimit) {
			return map[string]checkVerdict{"rule": {checkBroken, "the rule started no run"}, "problem": {checkNotChecked, "needs the case rule"}}, nil
		}
		return nil, nil
	}
	r.st.Session = woken[0].SessionID
	runs, err := r.runs(r.st.Session)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(runs, func(x db.BotsCheckRunsRow) bool { return x.ID == woken[0].ID })
	if i >= 0 {
		if v, bad := checkUnusable(runs[i]); bad {
			r.about(runs[i])
			return r.all(v.result, v.reason), nil
		}
	}
	if i < 0 || !checkEnded(runs[i]) {
		if r.late(checkStepLimit) {
			return r.all(checkNotChecked, "the woken run did not end in time"), nil
		}
		return nil, nil
	}
	r.about(runs[i])
	named, err := r.q.db().BotsCheckMessaged(r.q.ctx(), db.BotsCheckMessagedParams{SessionID: r.st.Session, ExecutionID: woken[0].ID, Value: r.st.Extra[0]})
	if err != nil {
		return nil, err
	}
	// Judged: the test Problem closes, so it wakes nobody again.
	if err := problemsClosePrefix(r.q, "bots-check-test:"+r.check.ID+":"+r.bot.BotID); err != nil {
		return nil, err
	}
	out := map[string]checkVerdict{"rule": {checkWorks, ""}, "problem": {checkWorks, ""}}
	if !named {
		out["problem"] = checkVerdict{checkBroken, "the wake did not name the test Problem " + r.st.Extra[0]}
	}
	return out, nil
}

func checkPause(r *checkRun) (map[string]checkVerdict, error) {
	trigger := r.bot.Steps["rule"].Trigger
	pause := func(paused bool) error {
		_, err := botPauseOp(r.as, &contract.BotPauseRequest{BotId: r.bot.BotID, Paused: paused, Reason: ptr("Check of the bots " + r.check.ID)})
		return err
	}
	switch r.st.Stage {
	case "":
		if r.full.Paused {
			return r.all(checkNotChecked, "someone else paused the bot"), nil
		}
		woken, err := r.q.db().BotsCheckTriggered(r.q.ctx(), db.BotsCheckTriggeredParams{BotID: r.bot.BotID, TriggerID: trigger})
		if err != nil {
			return nil, err
		}
		if err := pause(true); err != nil {
			return nil, err
		}
		if _, err := r.testProblem("pause"); err != nil {
			return nil, err
		}
		r.st.Stage, r.st.Since, r.st.Extra = "paused", time.Now(), []string{fmt.Sprint(len(woken))}
		return nil, nil
	case "paused":
		woken, err := r.q.db().BotsCheckTriggered(r.q.ctx(), db.BotsCheckTriggeredParams{BotID: r.bot.BotID, TriggerID: trigger})
		if err != nil {
			return nil, err
		}
		skipped, err := r.q.db().BotsCheckSkipped(r.q.ctx(), trigger)
		if err != nil {
			return nil, err
		}
		held := fmt.Sprint(len(woken)) == r.st.Extra[0]
		if held && !skipped && !r.late(checkWakeLimit) {
			return nil, nil
		}
		verdict := checkVerdict{checkWorks, ""}
		if !held {
			verdict = checkVerdict{checkBroken, "the paused bot ran"}
		} else if !skipped {
			verdict = checkVerdict{checkBroken, "no skipped wake is on record for the paused bot"}
		}
		// Judged: the test Problem closes before the resume, so it wakes nobody.
		if err := problemsClosePrefix(r.q, "bots-check-test:"+r.check.ID+":"+r.bot.BotID); err != nil {
			return nil, err
		}
		session, request, err := checkResume(r.q, r.as, &r.full, "Check of the bots "+r.check.ID)
		if err != nil {
			return nil, err
		}
		r.bot.Resume = request
		r.st.Stage, r.st.Since, r.st.Session = "resumed", time.Now(), session
		r.record(map[string]checkVerdict{"pause": verdict})
		r.st.Done = false
		return nil, nil
	}
	runs, err := r.runs(r.st.Session)
	if err != nil {
		return nil, err
	}
	for _, run := range slices.Backward(runs) {
		if run.RequestID != r.bot.Resume || !checkEnded(run) {
			continue
		}
		r.about(run)
		v, bad := checkUnusable(run)
		if !bad {
			v = checkVerdict{checkWorks, ""}
		}
		return map[string]checkVerdict{"resume": v}, nil
	}
	if r.late(checkStepLimit) {
		return map[string]checkVerdict{"resume": {checkBroken, "no run after the resume"}}, nil
	}
	return nil, nil
}

func checkNewConversation(r *checkRun) (map[string]checkVerdict, error) {
	if r.st.Stage == "" {
		_, session, _, err := admitBotWake(r.as, &r.full, botWakeReq{Cause: "manual", DedupKey: r.request("run"), Source: "bot_run",
			SentBy: r.as.person.Email, Thread: "bots-check:" + r.check.ID + ":new:" + fmt.Sprint(r.st.Attempt),
			Text: "Fleet check " + r.check.ID + ". Which word did you save in your memory for this check? Reply with the line of this check's word only."})
		r.st.Stage, r.st.Session = "sent", session
		r.bot.Sessions = append(r.bot.Sessions, session)
		return nil, err
	}
	run, ok, verdicts, err := r.ended()
	if !ok {
		return verdicts, err
	}
	said, err := r.q.db().BotsCheckSaid(r.q.ctx(), db.BotsCheckSaidParams{ExecutionID: run.ID, Value: r.bot.Saved})
	if err != nil {
		return nil, err
	}
	if !said {
		return r.all(checkBroken, "the new conversation did not know the saved word"), nil
	}
	return r.all(checkWorks, ""), nil
}

// cleanBotsCheck removes what the check made, by its id, until nothing runs or checkCleanLimit passes. Each thing goes in
// its own write (one conversation's locks at a time), and each pass does it all again, so a restart in the middle and a
// failed write change nothing. What is still there at the limit is named in the result.
func cleanBotsCheck(ctx context.Context, a *App, s *botsCheckState) error {
	left := []string{}
	var errs error
	write := func(what string, fn func(q *Request) error) {
		if err := a.store.Write(ctx, nil, []string{GLOBAL}, fn); err != nil {
			left = append(left, what)
			errs = errors.Join(errs, fmt.Errorf("%s: %w", what, err))
		}
	}
	for _, b := range s.Bots {
		if b.BotID == "" {
			continue
		}
		sessions, runs, own := slices.Clone(b.Sessions), []string{}, []string{}
		waiting := []db.BotsCheckWaitingRow{}
		write(b.Name+": resume, rule and test Problems", func(q *Request) error {
			as, full, err := checkDirector(q, b.BotID)
			if err != nil {
				return err
			}
			own, waiting = own[:0], waiting[:0]
			if pause := b.Steps["pause"]; pause != nil && pause.Stage == "paused" && full.Paused {
				if _, b.Resume, err = checkResume(q, as, &full, "Check of the bots "+s.ID); err != nil {
					return err
				}
				if err := checkPut(q, checkRunKey+s.ID, s); err != nil {
					return err
				}
			}
			// The bot's shared conversations keep their work: only the runs and waiting wakes that carry the check's own
			// trigger or resume request stop.
			trigger := ""
			if rule := b.Steps["rule"]; rule != nil && rule.Trigger != "" {
				trigger = "trigger:" + rule.Trigger + ":"
				woken, err := q.db().BotsCheckTriggered(q.ctx(), db.BotsCheckTriggeredParams{BotID: b.BotID, TriggerID: rule.Trigger})
				if err != nil {
					return err
				}
				for _, run := range woken {
					own = append(own, run.ID)
				}
				t, err := q.db().TriggerGet(q.ctx(), rule.Trigger)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if err == nil {
					if _, err := triggerDeleteOp(as, &contract.TriggerDeleteRequest{Id: t.ID, BaseRevision: int64(t.Revision)}); err != nil {
						return err
					}
				}
			}
			if b.Resume != "" {
				resume, err := botConversation(q, &full, "bot-resume")
				if err != nil {
					return err
				}
				rows, err := q.db().BotsCheckRuns(q.ctx(), resume.ID)
				if err != nil {
					return err
				}
				for _, run := range rows {
					if run.RequestID == b.Resume {
						own = append(own, run.ID)
					}
				}
			}
			rows, err := q.db().BotsCheckWaiting(q.ctx(), db.BotsCheckWaitingParams{BotID: b.BotID, RequestID: b.Resume, Prefix: trigger})
			if err != nil {
				return err
			}
			waiting = append(waiting, rows...)
			return problemsClosePrefix(q, "bots-check-test:"+s.ID+":"+b.BotID)
		})
		for _, w := range waiting {
			write("a waiting wake of "+b.Name, func(q *Request) error {
				ms, err := queuedMessages(q, db.QueuedMessagesParams{SessionID: &w.SessionID, RequestID: &w.RequestID, State: ptr("queued")})
				for _, m := range ms {
					err = errors.Join(err, cancelWithStop(q, &m))
				}
				return err
			})
		}
		// One write for each run: a run's stop takes its conversation's lock.
		for _, id := range own {
			write("run "+id, func(q *Request) error {
				e, err := getExecution(q, id)
				if err != nil || checkEnded(db.BotsCheckRunsRow{State: e.State}) {
					return err
				}
				as, _, err := checkDirector(q, b.BotID)
				if err != nil {
					return err
				}
				left = append(left, "a run of "+b.Name+" still runs")
				_, err = requestExecutionStop(as, id, false)
				return err
			})
		}
		// The helpers are what the check's runs opened, so the list grows while it is read.
		for i := 0; i < len(sessions); i++ {
			session := sessions[i]
			write("conversation "+session, func(q *Request) error {
				as, _, err := checkDirector(q, b.BotID)
				if err != nil {
					return err
				}
				rows, err := q.db().BotsCheckRuns(q.ctx(), session)
				if err != nil {
					return err
				}
				ids, active := []string{}, false
				for _, run := range rows {
					ids = append(ids, run.ID)
					if !checkEnded(run) {
						active = true
						if _, err := requestExecutionStop(as, run.ID, false); err != nil {
							return err
						}
					}
				}
				made, err := q.db().BotsCheckMade(q.ctx(), ids)
				if err != nil {
					return err
				}
				for _, child := range made.Sessions {
					if !slices.Contains(sessions, child) {
						sessions = append(sessions, child)
					}
				}
				runs = append(runs, ids...)
				if active {
					left = append(left, "a run of "+b.Name+" still runs")
					return nil
				}
				_, err = sessionArchive(as, session)
				return err
			})
		}
		write(b.Name+": questions, tasks and memory", func(q *Request) error {
			as, full, err := checkDirector(q, b.BotID)
			if err != nil {
				return err
			}
			made, err := q.db().BotsCheckMade(q.ctx(), runs)
			if err != nil {
				return err
			}
			if err := questionsWithdraw(q, made.Questions); err != nil {
				return err
			}
			for _, id := range made.Tasks {
				t, err := q.db().TaskGet(q.ctx(), id)
				if err != nil {
					return err
				}
				if t.State != db.TaskStateCancelled && t.State != db.TaskStateCompleted {
					if err := cancelTask(as, id); err != nil {
						return err
					}
				}
			}
			// Only the lines the check added leave the memory; a bot that wrote over all of it gets the old text back.
			before := strings.Split(b.Memory, "\n")
			memory := strings.Join(slices.DeleteFunc(strings.Split(full.Memory, "\n"), func(line string) bool {
				return strings.Contains(line, "bots-check: word=") && !slices.Contains(before, line)
			}), "\n")
			if strings.TrimSpace(memory) == "" {
				memory = b.Memory
			}
			if memory == full.Memory {
				return nil
			}
			_, err = botMemorySave(as, &contract.BotMemorySaveRequest{BotId: b.BotID, Memory: memory, BaseRevision: full.MemoryRevision})
			return err
		})
		for _, id := range b.Files {
			x, err := artifactRow(ctx, a, id)
			if err == nil {
				err = deleteArtifact(ctx, a, x, "bots-check")
				if err == nil { // it also answers nil when a copy's store is unreachable
					if x, err = artifactRow(ctx, a, id); err == nil && x.State != "deleted" {
						err = errors.New("still stored")
					}
				}
			}
			var gone *HTTPError
			if asHTTP(err, &gone) && gone.Code == 404 {
				err = nil
			}
			if err != nil {
				left = append(left, "attachment "+id)
				errs = errors.Join(errs, err)
			}
		}
	}
	if len(left) > 0 && time.Since(*s.CleaningAt) <= checkCleanLimit {
		return errs
	}
	return errors.Join(errs, a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		now := time.Now().UTC()
		s.State, s.FinishedAt, s.Leftovers = "done", &now, left
		return checkPut(q, checkRunKey+s.ID, s)
	}))
}

// checkResume resumes the bot and names the resume wake this very call made: a person's resume has an id of its own.
func checkResume(q, as *Request, full *botFull, reason string) (session, request string, err error) {
	s, err := botConversation(q, full, "bot-resume")
	if err != nil {
		return "", "", err
	}
	before, err := q.db().BotsCheckResumes(q.ctx(), s.ID)
	if err != nil {
		return "", "", err
	}
	if _, err := botPauseOp(as, &contract.BotPauseRequest{BotId: full.Id, Paused: false, Reason: &reason}); err != nil {
		return "", "", err
	}
	after, err := q.db().BotsCheckResumes(q.ctx(), s.ID)
	for _, id := range after {
		if !slices.Contains(before, id) {
			request = id
		}
	}
	return s.ID, request, err
}

// checkDirector: the request with which Fleet does for the bot's director what a person does.
func checkDirector(q *Request, botID string) (*Request, botFull, error) {
	full, err := readBotFull(q, botID)
	if err != nil {
		return nil, full, err
	}
	director, err := resolvePersonLive(q, full.Director)
	if err != nil {
		return nil, full, err
	}
	if director == nil || !mayWriteProject(director) {
		return nil, full, fail(403, "The bot's director may not write in its project")
	}
	as := *q
	borrowsPerson(&as)
	as.person, as.agent = director, ""
	return &as, full, nil
}

// checkPicture draws the digits large and black on white, from a 3x5 font.
func checkPicture(digits string) []byte {
	font := [10]uint16{0x7b6f, 0x2c97, 0x73e7, 0x73cf, 0x5bc9, 0x79cf, 0x79ef, 0x7249, 0x7bef, 0x7bcf}
	const px = 16
	img := image.NewGray(image.Rect(0, 0, (len(digits)*4+1)*px, 7*px))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	for n, d := range digits {
		glyph := font[d-'0']
		for bit := range 15 {
			if glyph&(1<<(14-bit)) == 0 {
				continue
			}
			x0, y0 := (n*4+1+bit%3)*px, (1+bit/3)*px
			for y := y0; y < y0+px; y++ {
				for x := x0; x < x0+px; x++ {
					img.SetGray(x, y, color.Gray{})
				}
			}
		}
	}
	var out bytes.Buffer
	_ = png.Encode(&out, img) // a gray image into memory does not fail
	return out.Bytes()
}
