// The composite non-visual check: reproduction originals of an independent run, compared by another actor with the
// check's saved measurements (docs/contracts/task-lifecycle.md, Composite check).
package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const compositeOriginalPrefix = "reproduction-"

var criterionLabel = regexp.MustCompile(`(?i)live check`)

type compositeQualification struct {
	refusal, record, evidenceArtifactID, captureKey, target string
}

type compositeOriginal struct {
	ID          string `json:"id"`
	Sha256      string `json:"sha256,omitempty"`
	ExecutionID string `json:"executionId,omitempty"`
}

type compositeMeasurement struct {
	ID          string `json:"id"`
	ExecutionID string `json:"executionId,omitempty"`
}

// criterionLetters: the words of a criterion without case, spacing and punctuation.
func criterionLetters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// compositeCoverageRefusal: the parts, in order, are the whole criterion, and every part names evidence of its own.
// Fleet cuts no text into requirements: the verifier cuts, and nothing may be left out or added.
func compositeCoverageRefusal(requirement string, parts []contract.TaskCompositeCheckPart) string {
	if at := criterionLabel.FindStringIndex(requirement); at != nil && landingWaitPattern.MatchString(requirement) {
		requirement = requirement[at[1]:]
	}
	var covered strings.Builder
	originals, measurements := 0, 0
	for _, part := range parts {
		words := criterionLetters(part.CriterionText)
		if words == "" || len(part.OriginalArtifactIds)+len(part.MeasurementIds) == 0 {
			return "Every part needs its words of the criterion and at least one original or measurement."
		}
		covered.WriteString(words)
		originals += len(part.OriginalArtifactIds)
		measurements += len(part.MeasurementIds)
	}
	if covered.String() != criterionLetters(requirement) {
		return "The parts do not cover the whole criterion in order, word for word."
	}
	if originals == 0 || measurements == 0 {
		return "A composite check needs both reproduction originals and saved measurements."
	}
	return ""
}

// compositeVerifier refuses the source task's own work. It returns the deciding run, nil for a person or outside agent.
func compositeVerifier(q *Request, taskID string) (*agentExecution, error) {
	if !mayDecideTask(q, taskID) {
		return nil, fail(403, "The task's own runs, reviewers and helpers cannot decide its composite check")
	}
	id, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok {
		return nil, nil
	}
	return executionMaybe(q, id)
}

// startedBy: the run is the deciding run or its conversation, or was started by either: directly, through helpers, or
// by creating the task it works on. As in workOfTask, a link that cannot be read counts.
func startedBy(q *Request, run string, verifier *agentExecution) bool {
	theirs := func(session string) bool { return session != "" && session == verifier.SessionID }
	seen, next := map[string]bool{}, []string{run}
	for len(next) > 0 {
		id := next[0]
		next = next[1:]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		e, err := getExecution(q, id)
		if err != nil || id == verifier.ID || theirs(e.SessionID) {
			return true
		}
		next = append(next, e.ParentExecutionID)
		if e.TaskID != "" {
			t, err := taskLoad(q, e.TaskID)
			if err != nil || theirs(deref(t.CreatedBySessionID)) {
				return true
			}
			next = append(next, deref(t.CreatedByExecutionID))
		}
		if e.SessionID == "" {
			continue
		}
		s, err := sessionByID(q, e.SessionID)
		if err != nil || theirs(s.CreatedBySessionID) {
			return true
		}
		next = append(next, s.CreatedByExecutionID, s.ParentExecutionID)
	}
	return false
}

// currentWriter reads the director's right again: evidence of a run whose director lost the project does not count.
func currentWriter(q *Request, email, projectID string) (bool, error) {
	person, err := resolvePersonLive(q, email)
	return err == nil && mayWriteIn(person, projectID), err
}

// compositeOriginalRefusal: a stored required-grade original that an independent finished run of this project saved for
// exactly this check after the installation.
func compositeOriginalRefusal(q *Request, t db.Task, s liveCheckSubject, verifier *agentExecution, original *compositeOriginal) (string, time.Time, error) {
	var none time.Time
	name := "Original " + original.ID
	x, err := readableArtifactRow(withTx(q), q.app, original.ID)
	var denied *HTTPError
	if errors.Is(err, errNotFound) || errors.As(err, &denied) && (denied.Code == 403 || denied.Code == 404) {
		return name + " is unavailable to this actor.", none, nil
	}
	if err != nil {
		return "", none, err
	}
	// Another project's facts never enter this task's record.
	if deref(x.ProjectID) != s.projectID {
		return name + " belongs to another project.", none, nil
	}
	original.ID, original.Sha256, original.ExecutionID = x.ID, x.ContentHash, deref(x.ExecutionID)
	switch {
	case x.State != "stored" || x.Role != "original" || x.ExecutionID == nil:
		return name + " is not a stored original of a run.", none, nil
	case !strings.HasPrefix(x.Name, compositeOriginalPrefix+s.checkKey):
		return name + " was not saved for this check: its name must start with " + compositeOriginalPrefix + "<checkKey>.", none, nil
	case x.Created.Before(s.installedAt):
		return name + " predates the installation.", none, nil
	}
	run, err := executionMaybe(q, *x.ExecutionID)
	if err != nil {
		return "", none, err
	}
	switch {
	case run == nil || run.ProjectID != s.projectID || run.HostID == nil ||
		run.State != string(db.ExecutionStateSucceeded) || run.Observation != string(db.ObservationConfirmed):
		return name + " has no confirmed successful run of this project on a host.", none, nil
	case workOfTask(q, run.ID, t.ID):
		return name + " was saved by the source task's own work, not by an independent executor.", none, nil
	case verifier != nil && (verifier.ParentExecutionID == run.ID || run.TaskID != "" && run.TaskID == verifier.TaskID ||
		startedBy(q, run.ID, verifier)):
		return name + " was saved by the verifier's own work.", none, nil
	}
	session, err := sessionMaybe(q, run.SessionID)
	if err != nil {
		return "", none, err
	}
	if session == nil {
		return name + " has no conversation of its run.", none, nil
	}
	allowed, err := currentWriter(q, session.DirectedBy, s.projectID)
	if err != nil || !allowed {
		return name + " comes from a run whose director has no write access now.", none, err
	}
	return "", x.Created, nil
}

// compositeMeasurementRefusal: a complete read that Fleet saved for this task's check of this installation, and whose
// sample the verifier can read.
func compositeMeasurementRefusal(q *Request, t db.Task, s liveCheckSubject, m *compositeMeasurement) (string, telemetryMeasurementFacts, time.Time, error) {
	var f telemetryMeasurementFacts
	var none time.Time
	name := "Measurement " + m.ID
	row, err := q.db().TelemetryCheckRead(q.ctx(), m.ID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.TaskID != t.ID || row.ProjectID != s.projectID) {
		return name + " is not a saved read of this task.", f, none, nil
	}
	if err != nil {
		return "", f, none, err
	}
	m.ExecutionID = row.ExecutionID
	if err := json.Unmarshal(row.Facts, &f); err != nil {
		return "", f, none, err
	}
	installed, _ := time.Parse(time.RFC3339Nano, deref(f.InstalledAt))
	switch {
	case row.CheckKey != s.checkKey:
		return name + " belongs to another delivery or criterion.", f, none, nil
	case f.Operation == workReportOperation:
		return name + " is a work-report receipt without a composite evidence sample.", f, none, nil
	case !f.Complete:
		return name + " is incomplete: " + deref(f.Reason), f, none, nil
	case !installed.Equal(s.installedAt):
		return name + " was read on another installation.", f, none, nil
	case row.Sample == nil:
		return name + " no longer keeps its sample.", f, none, nil
	case !fullAccess(q.person) && q.person.Email != f.Director:
		return name + ": this verifier cannot read its sample.", f, none, nil
	}
	allowed, err := currentWriter(q, f.Director, s.projectID)
	if err != nil || !allowed {
		return name + " comes from a check whose director has no write access now.", f, none, err
	}
	return "", f, row.ObservedAt, nil
}

// qualifyCompositeCheck runs under the task lifecycle lock, so the delivery and criterion cannot move under it.
func qualifyCompositeCheck(q *Request, t db.Task, a db.TaskLiveCheckAttestation, s liveCheckSubject, r *contract.TaskLiveCheckAttachRequest) (compositeQualification, error) {
	var out compositeQualification
	if r.EvidenceArtifactId != nil {
		return out, fail(400, "Give either composite or evidenceArtifactId")
	}
	if designImpactOf(t.CompletionRequirements) != "nonvisual" || minorUITask(t) {
		return out, fail(409, "A composite check is for non-visual tasks only")
	}
	parts := r.Composite.Parts
	if len(parts) == 0 || len(parts) > 20 {
		return out, fail(400, "Expected 1 to 20 composite parts")
	}
	var originalIDs, measurementIDs []string
	for _, part := range parts {
		originalIDs = append(originalIDs, part.OriginalArtifactIds...)
		measurementIDs = append(measurementIDs, part.MeasurementIds...)
	}
	slices.Sort(originalIDs)
	slices.Sort(measurementIDs)
	originalIDs, measurementIDs = slices.Compact(originalIDs), slices.Compact(measurementIDs)
	if len(originalIDs) > 20 || len(measurementIDs) > 50 ||
		slices.ContainsFunc(originalIDs, func(id string) bool { return !idOK(id) }) ||
		slices.ContainsFunc(measurementIDs, func(id string) bool { return !idOK(id) }) {
		return out, fail(400, "Expected at most 20 original and 50 measurement IDs")
	}
	verifier, err := compositeVerifier(q, t.ID)
	if err != nil {
		return out, err
	}
	refuse := func(reason string) {
		if out.refusal == "" {
			out.refusal = reason
		}
	}
	pr := s.delivery
	version := pr.Release
	if pr.GitLab != nil {
		version = pr.GitLab.SHA
	}
	switch {
	case s.checkKey == "" || r.Composite.CheckKey != s.checkKey:
		refuse("The composite check names another delivery or criterion. Read task_delivery_check again.")
	case deref(r.ExpectedMergeSha) != pr.MergeSHA:
		refuse("The composite check names another merge.")
	case fleetAttestationTag(a.InstalledVersion) != fleetAttestationTag(version):
		refuse("The reported version is not the installed release.")
	}
	requirement, err := taskLiveCheck(t)
	if err != nil {
		return out, err
	}
	if reason := compositeCoverageRefusal(requirement, parts); reason != "" {
		refuse(reason)
	}
	var newest time.Time
	var hashes []string
	originals := make([]compositeOriginal, len(originalIDs))
	for i, id := range originalIDs {
		originals[i].ID = id
		reason, at, err := compositeOriginalRefusal(q, t, s, verifier, &originals[i])
		if err != nil {
			return out, err
		}
		if reason != "" {
			refuse(reason)
		} else if out.evidenceArtifactID == "" {
			out.evidenceArtifactID = originals[i].ID
		}
		hashes = append(hashes, originals[i].Sha256)
		if at.After(newest) {
			newest = at
		}
	}
	measurements := make([]compositeMeasurement, len(measurementIDs))
	counted := false
	for i, id := range measurementIDs {
		measurements[i].ID = id
		reason, facts, at, err := compositeMeasurementRefusal(q, t, s, &measurements[i])
		if err != nil {
			return out, err
		}
		if reason != "" {
			refuse(reason)
		}
		counted = counted || reason == "" && facts.Count > 0
		if at.After(newest) {
			newest = at
		}
	}
	if !counted {
		refuse("No named measurement counted a span: without a denominator the result is not shown.")
	}
	if a.CheckedAt != nil && a.CheckedAt.Before(newest.Truncate(time.Microsecond)) {
		refuse("The decision time is older than the evidence it names.")
	}
	out.record = string(jsonBytes(struct {
		CheckKey     string                            `json:"checkKey"`
		MergeSha     string                            `json:"mergeSha"`
		Verifier     string                            `json:"verifier"`
		Originals    []compositeOriginal               `json:"originals"`
		Measurements []compositeMeasurement            `json:"measurements"`
		Parts        []contract.TaskCompositeCheckPart `json:"parts"`
	}{r.Composite.CheckKey, deref(r.ExpectedMergeSha), a.RecordedBy, originals, measurements, parts}))
	slices.Sort(hashes)
	// One bundle of evidence qualifies once, also under aliases of the same bytes.
	out.captureKey = "composite:" + frameHash(append(append([]string{s.checkKey}, slices.Compact(hashes)...), measurementIDs...))
	out.target = pr.MergeSHA
	if validCommitSHA(pr.ReleaseTarget) {
		out.target = pr.ReleaseTarget
	}
	return out, nil
}
