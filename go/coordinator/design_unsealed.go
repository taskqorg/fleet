// The design selection is the Fleet owner's recorded choice of pictures the designer took in its own run (owner
// decisions of 2026-11-30 and 2026-12-09). It admits one implementation writer and is the one path of a visual task.
// The stored record keeps its "unsealed" names. A sealed offer of the retired sealed path still reads and admits.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const designUnsealedAnswer = "Use this unsealed draft"

type unsealedDesign struct {
	Unsealed bool `json:"unsealed"`
	Revision int  `json:"revision"`
	// SealedRevision is the lowest sealed offer revision whose answer outranks this record: the newest one when the owner
	// chose if it was unanswered, the next one if it was answered; 0 when there was none.
	SealedRevision int64                             `json:"sealedRevision"`
	Repository     string                            `json:"repository"`
	Artifacts      []contract.DesignUnsealedArtifact `json:"artifacts"`
	Note           string                            `json:"note,omitempty"`
}
type unsealedDesignData struct {
	Selection *unsealedDesign `json:"designUnsealedSelection,omitempty"`
}

func unsealedDesignRecord(row db.Question) (*unsealedDesign, error) {
	if len(row.Data) == 0 {
		return nil, nil
	}
	var d unsealedDesignData
	if err := json.Unmarshal(row.Data, &d); err != nil {
		return nil, err
	}
	return d.Selection, nil
}

func (s *unsealedDesign) reply(q *Request, row db.Question, inForce bool) (contract.DesignUnsealedSelectReply, error) {
	state := "selected"
	if !inForce {
		state = "superseded"
	}
	owner, err := answererOf(q, row.ID, deref(row.AnsweredBy))
	return contract.DesignUnsealedSelectReply{QuestionId: row.ID, ProjectId: deref(row.ProjectID), TaskId: deref(row.TaskID),
		Repository: s.Repository, State: state, Unsealed: true, Owner: owner, RightsOf: rightsOf(deref(row.AnsweredBy)), Artifacts: s.Artifacts, Note: strPtr(s.Note)}, err
}

// designChoiceAuthority: a design choice needs Fleet owner authority (the owner or a full-access grant). The addressee
// of the card is routing: whoever holds the grant may answer, a person or an agent (fleet-standard.md, rails rule).
func designChoiceAuthority(q *Request) bool {
	return q.person != nil && fullAccess(q.person)
}

// designChosenWithAuthority rechecks, at every admission and verification, that the recorded chooser still holds Fleet
// owner authority. An agent's answer is recorded as its execution; its authority is that of the run's director.
func designChosenWithAuthority(q *Request, answeredBy string) (bool, error) {
	p, err := designChooser(q, answeredBy)
	return p != nil && fullAccess(p), err
}

func designChooser(q *Request, answeredBy string) (*Person, error) {
	chooser := answeredBy
	if id, run := strings.CutPrefix(answeredBy, "execution:"); run {
		// The answering run may be projectless or belong to another project than the caller sees.
		// Its authority is the principal it acted for, as agent tools resolve it.
		e, err := unscoped(q, func() (*dispatchExecution, error) { return executionMaybeAs[dispatchExecution](q, id) })
		if err != nil || e == nil {
			return nil, err
		}
		chooser = firstString(rawText(e.TakenFrom), deref(e.DirectedBy))
	}
	return q.peopleSnapshot().person(chooser), nil
}

// unsealedDesignInForce answers the newest unsealed selection of task, and whether no sealed offer was answered after it.
func unsealedDesignInForce(q *Request, task string) (db.Question, bool, error) {
	row, err := q.db().LatestUnsealedDesignSelection(q.ctx(), &task)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Question{}, false, nil
	}
	if err != nil {
		return db.Question{}, false, err
	}
	s, err := unsealedDesignRecord(row)
	if err != nil || s == nil || row.State != db.QuestionStateAnswered {
		return row, false, err
	}
	outranked, err := q.db().DesignSealedAnsweredFrom(q.ctx(), db.DesignSealedAnsweredFromParams{TaskID: &task, Revision: s.SealedRevision})
	return row, err == nil && !outranked, err
}

// unsealedDesignArtifacts share-locks the named artifacts and answers them only while each is a stored artifact of task.
func unsealedDesignArtifacts(q *Request, project, task string, ids []string) ([]contract.DesignUnsealedArtifact, bool, error) {
	return readUnsealedDesignArtifacts(q, project, task, ids, true)
}

func readUnsealedDesignArtifacts(q *Request, project, task string, ids []string, lock bool) ([]contract.DesignUnsealedArtifact, bool, error) {
	out := []contract.DesignUnsealedArtifact{}
	for _, id := range ids {
		var a db.Artifact
		var err error
		if lock {
			a, err = q.db().DesignOfferArtifact(q.ctx(), id)
		} else {
			a, err = q.db().ArtByID(q.ctx(), id)
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, err
		}
		if err != nil || id == "" || a.ID != id || a.State != "stored" || a.DeletedAt != nil || deref(a.TaskID) != task || deref(a.ProjectID) != project || a.Size <= 0 || !validDesignHash(a.ContentHash) {
			return nil, false, nil
		}
		out = append(out, contract.DesignUnsealedArtifact{ArtifactId: a.ID, Code: a.Code, Name: a.Name, Sha256: a.ContentHash})
	}
	return out, true, nil
}

func sameUnsealedArtifact(a, b contract.DesignUnsealedArtifact) bool {
	return a.ArtifactId == b.ArtifactId && a.Sha256 == b.Sha256
}

// sameUnsealedChoice: the same artifacts in any order with the same note.
func sameUnsealedChoice(a, b *unsealedDesign) bool {
	sorted := func(s *unsealedDesign) []contract.DesignUnsealedArtifact {
		out := slices.Clone(s.Artifacts)
		slices.SortFunc(out, func(x, y contract.DesignUnsealedArtifact) int { return strings.Compare(x.ArtifactId, y.ArtifactId) })
		return out
	}
	return a.Note == b.Note && slices.EqualFunc(sorted(a), sorted(b), sameUnsealedArtifact)
}

// unsealedWriterStopped refuses a decision that would take the admission from a running writer of an unsealed
// selection: a newer unsealed selection or a sealed answer, as createDesignOffer refuses to replace a built seal.
func unsealedWriterStopped(q *Request, task string) error {
	active, err := unsealedWriterActive(q, task, "")
	if err == nil && active {
		err = fail(409, "Stop the active implementation before replacing its design")
	}
	return err
}

// unsealedWriterActive: an execution other than except still runs on an unsealed selection of task. A deleted
// execution has ended: its selection outlives it on the task.
func unsealedWriterActive(q *Request, task, except string) (bool, error) {
	writers, err := q.db().UnsealedDesignWriters(q.ctx(), &task)
	if err != nil {
		return false, err
	}
	for _, writer := range writers {
		if writer == "" || writer == except {
			continue
		}
		build, err := executionMaybe(q, writer)
		if err != nil {
			return false, err
		}
		if build != nil && !build.terminal() {
			return true, nil
		}
	}
	return false, nil
}

// unsealedBuildSource rechecks the owner's unsealed selection at every claim and publication, as selectedBuildSource does for a seal.
func unsealedBuildSource(q *Request, row db.Question, s *unsealedDesign, repo string) error {
	chooser := q.peopleSnapshot().person(deref(row.AnsweredBy))
	if !s.Unsealed || row.State != db.QuestionStateAnswered || deref(row.Answer) != designUnsealedAnswer || row.AnsweredBy == nil ||
		deref(row.AnsweredBy) != deref(row.AskedBy) || chooser == nil || !fullAccess(chooser) {
		return &designBuildWait{designWaitsForOwner}
	}
	if repo != s.Repository {
		return &designBuildWait{"The build repository differs from the selected design"}
	}
	ids := make([]string, 0, len(s.Artifacts))
	for _, a := range s.Artifacts {
		ids = append(ids, a.ArtifactId)
	}
	current, ok, err := unsealedDesignArtifacts(q, deref(row.ProjectID), deref(row.TaskID), ids)
	if err != nil {
		return err
	}
	if !ok || len(current) == 0 || !slices.EqualFunc(current, s.Artifacts, sameUnsealedArtifact) {
		return &designBuildWait{"Selected design evidence has changed"}
	}
	return nil
}

// unsealedInputName keeps one safe path element of an artifact name; the index before it keeps staged names distinct.
func unsealedInputName(name string) string {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.TrimLeft(b.String(), "-")
	if len(out) > 120 {
		out = out[len(out)-120:]
	}
	if strings.Trim(out, ".") == "" {
		return "artifact"
	}
	if out[0] == '.' { // a name with no ASCII stem keeps its extension
		return "artifact" + out
	}
	return out
}

func (s *unsealedDesign) inputs(prefix string) []contract.InputArtifact {
	out := []contract.InputArtifact{}
	for i, a := range s.Artifacts {
		out = append(out, contract.InputArtifact{ArtifactId: a.ArtifactId, Path: prefix + fmt.Sprintf("unsealed-%d-%s", i+1, unsealedInputName(a.Name))})
	}
	return out
}

// unsealedDesignNotice tells the writer who chose which pictures and how they were taken.
func unsealedDesignNotice(row db.Question, s *unsealedDesign, chooser string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nDesign selection: %s chose these pictures for the task (decision %s). ", chooser, firstString(deref(row.Code), row.ID))
	b.WriteString("The designer took them in its own run: Fleet rendered no four-frame references to verify against. ")
	fmt.Fprintf(&b, "Wherever the pull request cites the design selection, write that %s chose the designer's pictures, with that decision code.\n", chooser)
	if s.Note != "" {
		fmt.Fprintf(&b, "\nNote on the choice: %s\n", s.Note)
	}
	b.WriteString("\nUse these selected draft inputs for the current turn.\n")
	return b.String()
}

func unsealedDesignQuestion(task db.Task, s *unsealedDesign, chooser string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Design selection for %s. %s chose these pictures for the production stage. The designer took them in its own run; Fleet did not render them itself.", firstString(deref(task.Code), task.Title), chooser)
	for _, a := range s.Artifacts {
		if code := deref(a.Code); code != "" {
			fmt.Fprintf(&b, "\n%s · %s", code, a.Name)
		} else {
			fmt.Fprintf(&b, "\n%s", a.Name)
		}
	}
	if s.Note != "" {
		fmt.Fprintf(&b, "\n\nNote on the choice: %s", s.Note)
	}
	return b.String()
}

type unsealedChoicePlan struct {
	task      db.Task
	selection unsealedDesign
	replaced  any
	previous  *db.Question
}

// planUnsealedChoice checks the same selection in a read snapshot or under the writer's locks.
func planUnsealedChoice(q *Request, r *contract.DesignUnsealedSelectRequest, lock bool) (unsealedChoicePlan, error) {
	authorized := designChoiceAuthority(q)
	if !lock && q.hubProject == "fleet" && q.hubReader != nil {
		// Project-scoped Hub reads retain the live person for authority projections.
		authorized = fullAccess(q.hubReader)
	}
	if !authorized {
		return unsealedChoicePlan{}, fail(403, "Selecting an unsealed design draft requires Fleet owner authority")
	}
	note := strings.TrimSpace(deref(r.Note))
	ids := slices.Clone(r.ArtifactIds)
	slices.Sort(ids)
	if strings.TrimSpace(r.TaskId) == "" || len(r.ArtifactIds) < 1 || len(slices.Compact(ids)) != len(r.ArtifactIds) {
		return unsealedChoicePlan{}, fail(400, "Provide a task ID and at least one artifact ID, each named once")
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return unsealedChoicePlan{}, err
	}
	if deref(t.ProjectID) != "fleet" {
		return unsealedChoicePlan{}, fail(400, "An unsealed design selection is a Fleet task decision")
	}
	// The party whose work is judged does not judge it: a run of this task cannot select its own draft.
	if id, run := strings.CutPrefix(q.agent, "execution:"); run {
		own, err := getExecution(q, id)
		if err != nil {
			return unsealedChoicePlan{}, err
		}
		if own.TaskID == t.ID {
			return unsealedChoicePlan{}, fail(403, "A run of this task cannot select its own design draft")
		}
	}
	var activeErr error
	if lock {
		activeErr = activeDesignTask(q, t.ID, "fleet")
	} else {
		activeErr = readActiveDesignTask(q, t.ID, "fleet")
	}
	if activeErr != nil {
		return unsealedChoicePlan{}, activeErr
	}
	if t, err = taskLoad(q, t.ID); err != nil { // reread under the lifecycle lock
		return unsealedChoicePlan{}, err
	}
	if !needsDesignSelection(t) {
		return unsealedChoicePlan{}, fail(409, "An unsealed design selection needs a Fleet task declared visual or unknown")
	}
	sealed, err := q.db().LatestDesignOffer(q.ctx(), &t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return unsealedChoicePlan{}, err
	}
	var sealedRevision int64
	if err == nil {
		seal, err := designRecord(sealed)
		if err != nil {
			return unsealedChoicePlan{}, err
		}
		if seal == nil {
			return unsealedChoicePlan{}, fail(409, "Previous design offer is unreadable")
		}
		sealedRevision = int64(seal.Revision)
		// The owner's newest choice wins: an answered sealed offer yields to it once its writer has stopped, and only
		// a later sealed revision can outrank this record.
		if sealed.State == db.QuestionStateAnswered {
			sealedRevision++
			writer, err := designWriter(sealed)
			if err != nil {
				return unsealedChoicePlan{}, err
			}
			if writer != "" {
				build, err := executionMaybe(q, writer)
				if err != nil {
					return unsealedChoicePlan{}, err
				}
				if build != nil && !build.terminal() {
					return unsealedChoicePlan{}, fail(409, "Stop the active implementation before replacing its design")
				}
			}
		}
	}
	artifacts, ok, err := readUnsealedDesignArtifacts(q, "fleet", t.ID, r.ArtifactIds, lock)
	if err != nil {
		return unsealedChoicePlan{}, err
	}
	if !ok {
		return unsealedChoicePlan{}, fail(409, "Each selected artifact must be a stored artifact of this task")
	}
	var replaced any
	s := unsealedDesign{Unsealed: true, Revision: 1, SealedRevision: sealedRevision, Repository: fleetDesignRepository, Artifacts: artifacts, Note: note}
	prior, inForce, err := unsealedDesignInForce(q, t.ID)
	if err != nil {
		return unsealedChoicePlan{}, err
	}
	if prior.ID != "" {
		p, err := unsealedDesignRecord(prior)
		if err != nil {
			return unsealedChoicePlan{}, err
		}
		if p == nil {
			return unsealedChoicePlan{}, fail(409, "Previous unsealed design selection is unreadable")
		}
		s.Revision = p.Revision
		// A retry of the same choice by the same owner answers the record while it is still in force.
		if inForce && deref(prior.AnsweredBy) == q.person.Email && sameUnsealedChoice(p, &s) {
			return unsealedChoicePlan{previous: &prior, selection: *p}, nil
		}
		s.Revision++
		replaced = *p
		if err := unsealedWriterStopped(q, t.ID); err != nil {
			return unsealedChoicePlan{}, err
		}
	}
	return unsealedChoicePlan{task: t, selection: s, replaced: replaced}, nil
}

func selectUnsealedDesign(q *Request, r *contract.DesignUnsealedSelectRequest) (contract.DesignUnsealedSelectReply, error) {
	var out contract.DesignUnsealedSelectReply
	plan, err := planUnsealedChoice(q, r, true)
	if err != nil {
		return out, err
	}
	if plan.previous != nil {
		return plan.selection.reply(q, *plan.previous, true)
	}
	t, s, replaced := plan.task, plan.selection, plan.replaced

	owner := q.person.Email
	chooser, err := actingAs(q) // through a design card a run or an outside session chooses with this person's authority
	if err != nil {
		return out, err
	}
	// The decision is answered in the transaction that asks it: it never blocks the task, so the task is not settled.
	id := newID()
	if err := q.db().TaskQuestionInsert(q.ctx(), db.TaskQuestionInsertParams{ID: id, Kind: db.QuestionKindOperatorDecision, ProjectID: t.ProjectID, TaskID: &t.ID,
		Text: unsealedDesignQuestion(t, &s, chooser), Options: jsonBytes([]string{designUnsealedAnswer}), AskedBy: &owner, Data: jsonBytes(unsealedDesignData{Selection: &s})}); err != nil {
		return out, err
	}
	if err := q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{Holder: owner, ID: id}); err != nil {
		return out, err
	}
	// The row keeps the person, whose authority every admission checks again; the audit keeps who chose.
	moved, err := recordQuestionAnswer(q, db.Question{ID: id, ProjectID: t.ProjectID, AskedBy: &owner}, designUnsealedAnswer, owner)
	if err != nil {
		return out, err
	}
	if !moved {
		return out, fail(409, "The unsealed design selection could not be recorded")
	}
	if err := audit(q, "task:"+t.ID, "designUnsealedSelection", replaced, s, auditExtra{ProjectID: t.ProjectID, Note: "question:" + id}); err != nil {
		return out, err
	}
	wakeDispatchAfter(q)
	if err := wakeTask(q, t.ID); err != nil {
		return out, err
	}
	row, err := q.db().TaskQuestion(q.ctx(), id)
	if err != nil {
		return out, err
	}
	return s.reply(q, row, true)
}

func getUnsealedDesign(q *Request, r *contract.DesignUnsealedGetRequest) (contract.DesignUnsealedGetReply, error) {
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return nil, err
	}
	if !mayAccessProjectID(q.person, deref(t.ProjectID)) {
		return nil, errNotFound
	}
	row, inForce, err := unsealedDesignInForce(q, t.ID)
	if err != nil {
		return nil, err
	}
	if row.ID == "" {
		return jsonBytes(contract.DesignUnsealedAbsentReply{State: "absent", TaskId: t.ID}), nil
	}
	s, err := unsealedDesignRecord(row)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errNotFound
	}
	reply, err := s.reply(q, row, inForce)
	if err != nil {
		return nil, err
	}
	switch t.State {
	case db.TaskStatePaused, db.TaskStateCancelled, db.TaskStateFailed:
		reply.State = "inactive"
	}
	return jsonBytes(reply), nil
}

func init() {
	op("design_unsealed_select", selectUnsealedDesign)
	op("design_unsealed_get", getUnsealedDesign)
}
