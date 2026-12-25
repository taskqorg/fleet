package main

// Model lines (docs/contracts/persistent-bots.md#model-lines): a profile names a line such as Codex Sol, and Fleet moves
// its model to a newer one of that line. A login's report of the models it offers drives every step; no store or timer
// of its own: the trial is a Lab experiment (the host qualification of pins_qualify.go), the move is a definition
// revision, the cost question is a question and a lost model is a Problem.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	modelLineGroup = "model-line:" // and <profile>:<model>: the Lab group of a trial, the request of its question
	modelLineTake  = "Take the new model"
	modelLineKeep  = "Keep the current model"
	modelLineStale = "Fleet can no longer make this move" // the reason of Fleet's own withdrawal
)

// modelOffersChanged runs the line pass after a login's model report; before is what it offered until now.
func modelOffersChanged(q *Request, harness contract.ProfileHarness, before, now []string) {
	app := q.app
	if app == nil {
		return
	}
	var removed []string
	for _, m := range before {
		if !slices.Contains(now, m) {
			removed = append(removed, m)
		}
	}
	afterCommit(q, func() {
		if err := app.modelLines(context.Background(), harness, removed); err != nil {
			log.Printf("model lines %s: %v", harness, err)
		}
	})
}

func (a *App) modelLines(ctx context.Context, harness contract.ProfileHarness, removed []string) error {
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		profiles, err := listProfiles(q)
		if err != nil {
			return err
		}
		profiles = slices.DeleteFunc(profiles, func(p rawObject) bool {
			return contract.ModelLines[contract.ModelLine(p.text("modelLine"))].Harness != harness
		})
		if len(profiles) == 0 {
			return nil
		}
		if err := pinsAsOwner(q); err != nil {
			return err
		}
		accounts, err := accountRecs(q)
		if err != nil {
			return err
		}
		for _, p := range profiles {
			if err := modelLineStep(q, p, harness, accounts, removed); err != nil {
				return fmt.Errorf("%s: %w", p.text("id"), err)
			}
		}
		return nil
	})
}

// modelVersion: the version numbers of a model of the line; nil when the line has none or the model is not of it.
func modelVersion(line contract.ModelLineInfo, model string) []int {
	var out []int
	if m := line.Match.FindStringSubmatch(model); len(m) > 1 {
		for _, part := range m[1:] {
			n, _ := strconv.Atoi(part)
			out = append(out, n)
		}
	}
	return out
}

// lineCandidates: the offered models of the line the profile never had; a numbered line takes only those above current,
// the highest first. A line without numbers cannot order its models.
func lineCandidates(line contract.ModelLineInfo, current string, offered []string, had map[string]bool) []string {
	var out []string
	top := modelVersion(line, current)
	numbered := line.Match.NumSubexp() > 0
	for _, m := range offered {
		if m == current || had[m] || !line.Match.MatchString(m) || slices.Contains(out, m) {
			continue
		}
		if !numbered || top != nil && slices.Compare(modelVersion(line, m), top) > 0 {
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b string) int {
		return cmp.Or(slices.Compare(modelVersion(line, b), modelVersion(line, a)), strings.Compare(a, b))
	})
	return out
}

func modelLineStep(q *Request, p rawObject, harness contract.ProfileHarness, accounts []accountRec, removed []string) error {
	id, current := p.text("id"), p.text("model")
	line := contract.ModelLines[contract.ModelLine(p.text("modelLine"))]
	offered := []string{}
	for _, a := range accounts {
		for _, b := range a.bindings() {
			if a.Harness == string(harness) && deref(b.Readiness) == "ready" {
				offered = append(offered, b.Models...)
			}
		}
	}
	gone := "problem:model-line-gone:" + id
	if slices.Contains(offered, current) {
		if err := problemClose(q, gone); err != nil {
			return err
		}
	} else if slices.Contains(removed, current) {
		if err := modelLineProblem(q, gone, fmt.Sprintf("%s: no ready login offers %s any more. Profile %s still names it; its next runs can fail.", line.Name, current, id)); err != nil {
			return err
		}
	}
	// A model the profile once had is not taken again: a person stepped back from it.
	past, err := q.db().DefHistory(q.ctx(), db.DefHistoryParams{Kind: "agent", ID: id, Before: 1 << 30, Lim: 500})
	if err != nil {
		return err
	}
	had := map[string]bool{}
	for _, r := range past {
		if old, err := openObject([]byte(r.Content)); err == nil {
			had[old.text("model")] = true
		}
	}
	candidates := lineCandidates(line, current, offered, had)
	waits, decided, err := modelLineCards(q, id, current, candidates)
	if err != nil || waits {
		return err
	}
	// One candidate at a time: a trial is finished before another starts.
	next := ""
	for _, candidate := range candidates {
		group := modelLineGroup + id + ":" + candidate
		state, started, err := pinsExperimentProgress(q, group)
		switch {
		case err != nil:
			return err
		case !started:
			if next == "" {
				next = candidate
			}
			continue
		case !state.Done:
			return nil
		}
		failed := ""
		if !state.Passed {
			failed = state.text()
		} else if failed, err = modelLineOtherAnswered(q, group, candidate); err != nil {
			return err
		}
		if failed != "" {
			if err := modelLineProblem(q, "problem:"+group, fmt.Sprintf("%s: %s did not pass its trial (%s). Profile %s stays on %s.", line.Name, candidate, failed, id, current)); err != nil {
				return err
			}
			continue
		}
		switch answer, said := decided[candidate]; {
		case said && answer != modelLineTake:
			continue
		case !said:
			why, err := modelCostsMore(q, current, candidate)
			if err != nil {
				return err
			}
			if why != "" {
				return modelLineAsk(q, group+" from "+current, id, line, current, candidate, why)
			}
		}
		return modelLineMove(q, id, line, candidate)
	}
	if next == "" {
		return nil
	}
	return modelLineTrial(q, modelLineGroup+id+":"+next, line, harness, next, accounts)
}

// modelLineCards: the one reading of a profile's cost cards, known by Fleet's marker in their data and never by a request
// id. A card is about one move. An open one stands while Fleet can make that move (from the current model to a candidate)
// and is otherwise withdrawn, which decides nothing. decided holds, per candidate from current, what a person said:
// modelLineTake, or anything else to keep the model (a dismissed card too).
func modelLineCards(q *Request, id, current string, candidates []string) (waits bool, decided map[string]string, err error) {
	cards, err := q.db().ModelLineQuestions(q.ctx(), id)
	if err != nil {
		return false, nil, err
	}
	decided = map[string]string{}
	var stale []string
	for _, c := range cards {
		var card struct {
			From       string `json:"from"`
			To         string `json:"to"`
			Withdrawal struct {
				Reason string `json:"reason"`
			} `json:"withdrawal"`
		}
		if err := lenientDecode(c.Data, &card); err != nil {
			return false, nil, err
		}
		switch {
		case string(c.State) == "open" && card.From == current && slices.Contains(candidates, card.To):
			waits = true
		case string(c.State) == "open":
			stale = append(stale, c.ID)
		case card.From != current:
		case string(c.State) == "answered":
			decided[card.To] = deref(c.Answer)
		case card.Withdrawal.Reason != modelLineStale:
			decided[card.To] = modelLineKeep
		}
	}
	return waits, decided, questionsWithdrawReason(q, stale, modelLineStale)
}

// modelLineOtherAnswered: why a passed trial does not count: a run of it was answered by another model.
func modelLineOtherAnswered(q *Request, group, model string) (string, error) {
	answered, err := q.db().ModelLineAnswered(q.ctx(), group)
	for _, a := range answered {
		if !sameModel(model, a) {
			return a + " answered instead", err
		}
	}
	return "", err
}

// modelLineTrial starts the qualification of model: one trial on every live host whose ready login offers it. Without
// such a host it waits for the next report.
func modelLineTrial(q *Request, group string, line contract.ModelLineInfo, harness contract.ProfileHarness, model string, accounts []accountRec) error {
	seen, err := deliveryHostsSeen(q)
	if err != nil {
		return err
	}
	hosts := pinsHostsOf(seen, time.Now())
	type variant struct {
		Label     string            `json:"label"`
		Overrides map[string]string `json:"overrides"`
	}
	variants, done := []variant{}, map[string]bool{}
	for _, a := range accounts {
		for _, b := range a.bindings() {
			host := deref(b.HostID)
			if a.Harness != string(harness) || host == "" || done[host] || !hosts[host].live || deref(b.Readiness) != "ready" || !slices.Contains(b.Models, model) {
				continue
			}
			why, err := pinsNotAllowed(q, host, a.Harness)
			if err != nil {
				return err
			}
			if why != "" {
				continue
			}
			done[host] = true
			variants = append(variants, variant{Label: strings.Join([]string{host, a.Harness, model}, " "),
				Overrides: map[string]string{"host": host, "profile": "pins-qualify-" + a.Harness, "model": model}})
		}
	}
	if len(variants) == 0 {
		return nil
	}
	example, err := pinsQualifyExampleID(q)
	if err != nil {
		return err
	}
	kind := "ab"
	if len(variants) == 1 {
		kind = "single"
	}
	project := ciProject
	v, err := expCreate(q, &contract.LabExperimentCreateRequest{ProjectId: &project, PipelineId: ptr(pinsQualifyPipeline), Kind: &kind,
		Gate: ptr(true), Title: ptr(line.Name + ": try " + model), Variants: jsonBytes(variants), Examples: jsonBytes([]string{example}),
		Evaluators: json.RawMessage(`[{"kind":"script","ref":"example.checks","form":"pass_fail"}]`),
		Goal:       ptr("Qualify " + model + " for the line " + line.Name), LabGroup: jsonBytes(group),
		Hypothesis: ptr("The model makes one shell call, one Fleet call and the result file on every host that offers it.")}, false)
	if err != nil {
		return err
	}
	return expLaunch(q, v.Id)
}

// modelCostsMore: why the owner decides before the move, "" when both models have input and output prices, the same
// token units in the same currencies, and none of the new model's is higher.
func modelCostsMore(q *Request, current, next string) (string, error) {
	rates := func(model string) (map[string]db.PriceEntry, error) {
		rows, err := q.db().PricesList(q.ctx(), model)
		out := map[string]db.PriceEntry{}
		for _, r := range rows { // newest first per unit
			if _, seen := out[r.Unit]; !seen && !r.EffectiveFrom.After(time.Now()) {
				out[r.Unit] = r
			}
		}
		return out, err
	}
	old, err := rates(current)
	if err != nil {
		return "", err
	}
	now, err := rates(next)
	if err != nil {
		return "", err
	}
	for _, unit := range []string{"input_tokens", "output_tokens"} {
		if _, ok := now[unit]; !ok {
			return next + " has no price in Fleet", nil
		}
		if _, ok := old[unit]; !ok {
			return current + " has no price in Fleet, so the two cannot be compared", nil
		}
	}
	units := slices.Concat(slices.Collect(maps.Keys(old)), slices.Collect(maps.Keys(now)))
	slices.Sort(units)
	for _, unit := range slices.Compact(units) {
		a, haveOld := old[unit]
		b, haveNew := now[unit]
		if !haveOld || !haveNew || a.Currency != b.Currency {
			return "the prices of " + current + " and " + next + " cannot be compared for " + unit, nil
		}
		was, err := strconv.ParseFloat(a.Price, 64)
		if err != nil {
			return "", err
		}
		is, err := strconv.ParseFloat(b.Price, 64)
		if err != nil {
			return "", err
		}
		if is > was {
			return fmt.Sprintf("%s costs more per %s: %g %s per million against %g", next, strings.TrimSuffix(unit, "s"), is*1e6, b.Currency, was*1e6), nil
		}
	}
	return "", nil
}

// modelLineAsk asks the owner about one move.
func modelLineAsk(q *Request, request, profile string, line contract.ModelLineInfo, current, next, why string) error {
	project := ciProject
	bots, err := q.db().BotList(q.ctx(), db.BotListParams{})
	if err != nil {
		return err
	}
	for _, b := range bots {
		if bot, err := readBot(q, b.ID); err == nil && bot.Settings.ProfileId == profile {
			project = bot.ProjectId
			break
		}
	}
	_, err = askQuestionAs(q, questionAsk{Kind: "operator_decision", ProjectID: project, RequestID: &request, AskedBy: ptr("Fleet"), AddressedTo: ptr(ownerEmail(q)),
		Text:    fmt.Sprintf("%s: %s passed its trial, but %s. Should the profile %s move from %s to %s? Without an answer it stays on %s.", line.Name, next, why, profile, current, next, current),
		Options: jsonBytes([]string{modelLineTake, modelLineKeep}), Data: jsonBytes(map[string]string{"modelLine": profile, "from": current, "to": next})})
	return err
}

// lineSeeded: a saved profile that names a line and no model starts from the line's seed.
func lineSeeded(text string) string {
	p, err := openObject([]byte(text))
	if err != nil {
		return text
	}
	line, ok := contract.ModelLines[contract.ModelLine(p.text("modelLine"))]
	if !ok || p.text("model") != "" {
		return text
	}
	p["model"] = jsonBytes(line.Seed)
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return text
	}
	return string(raw) + "\n"
}

// modelLineMove writes the profile's next revision with the new model; the one before stays as previousModel.
func modelLineMove(q *Request, id string, line contract.ModelLineInfo, model string) error {
	head, err := headOf(q, "agent", id, true)
	if err != nil || head == nil {
		return err
	}
	profile, err := openObject(head.Content)
	if err != nil {
		return err
	}
	current := profile.text("model")
	profile["previousModel"], profile["model"], profile["modelUnchecked"] = jsonBytes(current), jsonBytes(model), jsonBytes(true)
	raw, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return err
	}
	if _, err := contract.ParseProfile(raw); err != nil {
		return err
	}
	text := string(raw) + "\n"
	owner := q.person
	q.person = nil // the revision is Fleet's own, not the owner's
	defer func() { q.person = owner }()
	message := fmt.Sprintf("%s moved from %s to %s after its trial", line.Name, current, model)
	// A person's unsaved draft of the profile stays.
	if _, err := appendRevisionWithDraft(q, "agent", id, head.Head, &text, head.RepoSha, "editor", message, true); err != nil {
		return err
	}
	if err := publishAfterSave(q, contract.DefinitionKey{Kind: contract.DefinitionKindAgent, Id: id}); err != nil {
		return err
	}
	return problemClose(q, "problem:model-line-gone:"+id)
}

func modelLineProblem(q *Request, cause, text string) error {
	return problemRaise(q, "model-line", Problem{Cause: cause, Rule: "model-line", ProjectID: ciProject, RefreshText: true, Text: text})
}

// botModel: the line, its model and what last answered, for a bot whose profile names a line.
func botModel(q *Request, bot contract.BotRecord) (*contract.BotModel, error) {
	p, err := readTrustedProfile(q, bot.Settings.ProfileId)
	if err != nil {
		return nil, nil // a bot with a broken profile still reads
	}
	line, ok := contract.ModelLines[contract.ModelLine(p.text("modelLine"))]
	if !ok {
		return nil, nil
	}
	out := &contract.BotModel{Line: line.Name, Model: p.text("model")}
	if previous := p.text("previousModel"); previous != out.Model { // equal: a person stepped back to it
		out.PreviousModel, out.Unchecked = optStr(previous), string(p["modelUnchecked"]) == "true"
	}
	last, err := q.db().BotAnsweredModel(q.ctx(), bot.Id)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	out.Answered = &last.Answered
	if !sameModel(last.Requested, last.Answered) {
		out.Mismatch = ptr(fmt.Sprintf("asked for %s, %s answered", last.Requested, last.Answered))
	}
	return out, nil
}

// sameModel: whether the model that answered is the one asked for: the same name, its dated snapshot, or an alias
// without a version ("opus").
func sameModel(asked, answered string) bool {
	a, b := modelKey(asked), modelKey(answered)
	if a == "" || a == b {
		return true
	}
	if !strings.ContainsAny(a, "0123456789") {
		return strings.Contains(b, a)
	}
	date, dated := strings.CutPrefix(b, a+"-")
	_, err := strconv.Atoi(date)
	return dated && len(date) == 8 && err == nil
}
