// An unsealed design selection is the Fleet owner's recorded choice of a retained draft that Fleet could not seal
// (owner decision of 2026-11-30). It admits one implementation writer like a sealed selection, is marked unsealed
// wherever it is stored or handed over, and yields to any sealed offer answered at or after it.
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
	"github.com/jackc/pgx/v5/pgtype"
)

const designUnsealedAnswer = "Use this unsealed draft"
const designUnsealedLimit = 12

type unsealedDesign struct {
	Unsealed   bool                              `json:"unsealed"`
	Revision   int                               `json:"revision"`
	Repository string                            `json:"repository"`
	Artifacts  []contract.DesignUnsealedArtifact `json:"artifacts"`
	Note       string                            `json:"note,omitempty"`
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

func (s *unsealedDesign) reply(row db.Question) contract.DesignUnsealedSelectReply {
	return contract.DesignUnsealedSelectReply{QuestionId: row.ID, ProjectId: deref(row.ProjectID), TaskId: deref(row.TaskID),
		Repository: s.Repository, State: "selected", Unsealed: true, Owner: deref(row.AnsweredBy), Artifacts: s.Artifacts, Note: strPtr(s.Note)}
}

func humanFleetOwner(q *Request) bool {
	return q.agent == "" && q.caller == nil && q.person != nil && q.person.Owner && !q.person.machine()
}

// unsealedDesignInForce answers the newest unsealed selection of task, and whether no sealed offer was answered at or after it.
func unsealedDesignInForce(q *Request, task string) (db.Question, bool, error) {
	row, err := q.db().LatestUnsealedDesignSelection(q.ctx(), &task)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Question{}, false, nil
	}
	if err != nil {
		return db.Question{}, false, err
	}
	if row.State != db.QuestionStateAnswered || row.AnsweredAt == nil {
		return row, false, nil
	}
	outranked, err := q.db().DesignSealedAnsweredSince(q.ctx(), db.DesignSealedAnsweredSinceParams{TaskID: &task, Since: pgtype.Timestamptz{Time: *row.AnsweredAt, Valid: true}})
	return row, err == nil && !outranked, err
}

// unsealedDesignArtifacts share-locks the named artifacts and answers them only while each is a stored artifact of task.
func unsealedDesignArtifacts(q *Request, project, task string, ids []string) ([]contract.DesignUnsealedArtifact, bool, error) {
	out := []contract.DesignUnsealedArtifact{}
	for _, id := range ids {
		a, err := q.db().DesignOfferArtifact(q.ctx(), id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, err
		}
		if err != nil || id == "" || a.ID != id || a.DeletedAt != nil || deref(a.TaskID) != task || deref(a.ProjectID) != project || a.Size <= 0 || !validDesignHash(a.ContentHash) {
			return nil, false, nil
		}
		out = append(out, contract.DesignUnsealedArtifact{ArtifactId: a.ID, Code: a.Code, Name: a.Name, Sha256: a.ContentHash})
	}
	return out, true, nil
}

// unsealedBuildSource rechecks the owner's unsealed selection at every claim and publication, as selectedBuildSource does for a seal.
func unsealedBuildSource(q *Request, row db.Question, s *unsealedDesign, repo string) error {
	owner := q.peopleSnapshot().person(deref(row.AnsweredBy))
	if !s.Unsealed || row.State != db.QuestionStateAnswered || deref(row.Answer) != designUnsealedAnswer || row.AnsweredBy == nil ||
		deref(row.AnsweredBy) != deref(row.AddressedTo) || deref(row.AnsweredBy) != deref(row.AskedBy) || owner == nil || !owner.Owner || owner.machine() {
		return &designBuildWait{"Waiting for the Fleet owner's design selection"}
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
	if !ok || len(current) == 0 || !slices.EqualFunc(current, s.Artifacts, func(a, b contract.DesignUnsealedArtifact) bool {
		return a.ArtifactId == b.ArtifactId && a.Sha256 == b.Sha256
	}) {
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
	out := strings.TrimLeft(b.String(), ".-")
	if len(out) > 120 {
		out = out[len(out)-120:]
	}
	if out == "" {
		return "artifact"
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

// unsealedDesignNotice is the mark the writer's turn text carries instead of the sealed selection line.
func unsealedDesignNotice(row db.Question, s *unsealedDesign) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nUNSEALED design selection: the Fleet owner (%s) chose this unsealed draft for the task (decision %s). ", deref(row.AnsweredBy), row.ID)
	b.WriteString("Fleet did not seal it: no digest of sealed originals and no four-frame references exist to verify against. ")
	b.WriteString("Use these owner-selected draft inputs for the current turn, and wherever the pull request cites the design selection, name it an unsealed owner selection with that decision ID.\n")
	if s.Note != "" {
		fmt.Fprintf(&b, "\nOwner note: %s\n", s.Note)
	}
	return b.String()
}

func unsealedDesignQuestion(task db.Task, s *unsealedDesign) string {
	var b strings.Builder
	fmt.Fprintf(&b, "UNSEALED design selection for %s. The Fleet owner chose this unsealed draft for the production stage. Fleet holds no seal for it: no digest of sealed originals and no four-frame references.", firstString(deref(task.Code), task.Title))
	for _, a := range s.Artifacts {
		fmt.Fprintf(&b, "\n%s · %s", firstString(deref(a.Code), a.ArtifactId), a.Name)
	}
	if s.Note != "" {
		fmt.Fprintf(&b, "\n\nOwner note: %s", s.Note)
	}
	return b.String()
}

func selectUnsealedDesign(q *Request, r *contract.DesignUnsealedSelectRequest) (contract.DesignUnsealedSelectReply, error) {
	var out contract.DesignUnsealedSelectReply
	if !humanFleetOwner(q) {
		return out, fail(403, "Only the Fleet owner can select an unsealed design draft")
	}
	note := strings.TrimSpace(deref(r.Note))
	ids := slices.Clone(r.ArtifactIds)
	slices.Sort(ids)
	if strings.TrimSpace(r.TaskId) == "" || len(r.ArtifactIds) < 1 || len(r.ArtifactIds) > designUnsealedLimit || len(slices.Compact(ids)) != len(r.ArtifactIds) || len(note) > 2000 {
		return out, fail(400, "Provide a task ID, one to twelve distinct artifact IDs and a note of at most 2000 bytes")
	}
	t, err := taskLoad(q, r.TaskId)
	if err != nil {
		return out, err
	}
	if deref(t.ProjectID) != "fleet" {
		return out, fail(400, "An unsealed design selection is a Fleet task decision")
	}
	if err := activeDesignTask(q, t.ID, "fleet"); err != nil {
		return out, err
	}
	if t, err = taskLoad(q, t.ID); err != nil { // reread under the lifecycle lock
		return out, err
	}
	if !needsDesignSelection(t) {
		return out, fail(409, "An unsealed design selection needs a Fleet task declared visual or unknown")
	}
	sealed, err := q.db().LatestDesignOffer(q.ctx(), &t.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if err == nil && sealed.State == db.QuestionStateAnswered {
		return out, fail(409, "The task's sealed design offer is already answered and takes precedence")
	}
	artifacts, ok, err := unsealedDesignArtifacts(q, "fleet", t.ID, r.ArtifactIds)
	if err != nil {
		return out, err
	}
	if !ok {
		return out, fail(409, "Each selected artifact must be a stored artifact of this task")
	}
	s := unsealedDesign{Unsealed: true, Revision: 1, Repository: fleetDesignRepository, Artifacts: artifacts, Note: note}
	prior, inForce, err := unsealedDesignInForce(q, t.ID)
	if err != nil {
		return out, err
	}
	if prior.ID != "" {
		p, err := unsealedDesignRecord(prior)
		if err != nil {
			return out, err
		}
		if p == nil {
			return out, fail(409, "Previous unsealed design selection is unreadable")
		}
		s.Revision = p.Revision
		// A retry of the same choice by the same owner answers the record while it is still in force.
		if inForce && deref(prior.AnsweredBy) == q.person.Email && string(jsonBytes(*p)) == string(jsonBytes(s)) {
			return p.reply(prior), nil
		}
		s.Revision++
	}
	owner := q.person.Email
	id, err := askQuestionAs(q, questionAsk{Kind: "operator_decision", ProjectID: "fleet", TaskID: t.ID, AskedBy: &owner,
		Text: unsealedDesignQuestion(t, &s), Options: jsonBytes([]string{designUnsealedAnswer}), Data: jsonBytes(unsealedDesignData{Selection: &s}), DirectToOwner: true})
	if err != nil {
		return out, err
	}
	if err := q.db().AddressQuestion(q.ctx(), db.AddressQuestionParams{Holder: owner, ID: id}); err != nil {
		return out, err
	}
	moved, err := questionTransition(q, id, questionEvent{To: "answered", Answer: ptr(designUnsealedAnswer), AnsweredBy: &owner, AnsweredNow: true})
	if err != nil {
		return out, err
	}
	if !moved {
		return out, fail(409, "The unsealed design selection could not be recorded")
	}
	if err := audit(q, "task:"+t.ID, "designUnsealedSelection", nil, s, auditExtra{ProjectID: t.ProjectID, Note: "question:" + id}); err != nil {
		return out, err
	}
	if _, err := settleTask(q, t.ID, ""); err != nil {
		return out, err
	}
	if err := wakeTask(q, t.ID); err != nil {
		return out, err
	}
	row, err := q.db().TaskQuestion(q.ctx(), id)
	if err != nil {
		return out, err
	}
	return s.reply(row), nil
}

func init() { op("design_unsealed_select", selectUnsealedDesign) }
