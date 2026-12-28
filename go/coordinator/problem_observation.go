package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The typed facts Live shows about a Problem (docs/designs/fleet-system-management.md, "Observation and Live facts").

var (
	observedOperation = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	// The one note head old Bugsink reports carry: "YYYY-MM-DD events: <operation> 524 at 13:44-13:45[ and …]".
	noteObservationHead = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}) events: ([A-Za-z0-9_.-]{1,64}) (5\d\d at \d{2}:\d{2}-\d{2}:\d{2}(?: and 5\d\d at \d{2}:\d{2}-\d{2}:\d{2})*)(?: UTC\b|[.;,]|\s*\(|[ \t]*(?:\n|$))`)
	workChangeURL       = regexp.MustCompile(`^(T-[A-Z0-9]+-\d+)\s*(?:[·:-]\s*)?https://([^\s/]+)/([^\s?#]+?)/(pull|-/merge_requests)/(\d+)/?(?:\s|$)`)
	recordedChange      = regexp.MustCompile(`^(github|gitlab):[^\s#]+#(\d+)$`)
	labelledSubject     = regexp.MustCompile(`^(?:T-[A-Z0-9]+-\d+\s+)?[A-Z][A-Z0-9]*-\d{8}-R\d+ · [A-Z]+ · ([^·\n]+)`)
)

func validObservation(o contract.ProblemObservation) error {
	if _, err := time.Parse(time.DateOnly, o.ObservedOn); err != nil {
		return fail(400, "Expected observation.observedOn as YYYY-MM-DD")
	}
	if !observedOperation.MatchString(o.Operation) {
		return fail(400, "Expected observation.operation as a bare operation name of up to 64 letters, digits, dots, underscores or hyphens")
	}
	if len(o.Codes) == 0 || len(o.Codes) > 8 || slices.ContainsFunc(o.Codes, func(c int64) bool { return c < 100 || c > 599 }) {
		return fail(400, "Expected one to eight observation.codes from 100 to 599")
	}
	return nil
}

func noteObservation(note string) *contract.ProblemObservation {
	m := noteObservationHead.FindStringSubmatch(note)
	if m == nil {
		return nil
	}
	o := contract.ProblemObservation{ObservedOn: m[1], Operation: m[2]}
	for _, span := range strings.Split(m[3], " and ") {
		code, _ := strconv.ParseInt(span[:3], 10, 64)
		if !slices.Contains(o.Codes, code) {
			o.Codes = append(o.Codes, code)
		}
	}
	slices.Sort(o.Codes)
	if validObservation(o) != nil {
		return nil
	}
	return &o
}

// problemObservation: the recorded observation, else what an old Bugsink report's note states.
func problemObservation(p db.Problem) *contract.ProblemObservation {
	if len(p.Observation) != 0 {
		o, ok := jsonAs[contract.ProblemObservation](p.Observation)
		if !ok || validObservation(o) != nil {
			return nil
		}
		return &o
	}
	if p.Source != "direct" || jsonPathString(p.Data, "issueId") == "" {
		return nil
	}
	return noteObservation(p.Note)
}

// observationToStore: what an update writes into the column; nil keeps it. The first note edit keeps the observation
// that only the old note holds.
func observationToStore(p db.Problem, r *contract.ProblemUpdateRequest) []byte {
	if r.Observation != nil {
		return jsonBytes(r.Observation)
	}
	rewritesNote := r.Note != nil || r.Close != nil && *r.Close == contract.ProblemCloseDuplicate
	if !rewritesNote || len(p.Observation) != 0 {
		return nil
	}
	if o := problemObservation(p); o != nil {
		return jsonBytes(o)
	}
	return nil
}

func problemTopic(source, text string, data json.RawMessage) *string {
	if source == "task-recovery" {
		if m := recordedChange.FindStringSubmatch(jsonPathString(data, "change")); m != nil {
			if m[1] == "gitlab" {
				return ptr("MR !" + m[2])
			}
			return ptr("PR #" + m[2])
		}
	}
	if m := labelledSubject.FindStringSubmatch(text); m != nil {
		return optStr(strings.TrimSpace(m[1]))
	}
	return nil
}

// problemWorkChange verifies the change that work names: the task, in the Problem's project, must have a publication or
// delivery record of that number. A URL alone proves nothing: GitHub numbers issues and pull requests alike.
func problemWorkChange(q *Request, project, work string) (*contract.ProblemChange, error) {
	m := workChangeURL.FindStringSubmatch(strings.TrimSpace(work))
	if m == nil || project == "" {
		return nil, nil
	}
	code, host, repo, provider, kind := m[1], m[2], m[3], "github", "PR"
	if m[4] != "pull" {
		provider, kind = "gitlab", "MR"
	}
	number, err := strconv.ParseInt(m[5], 10, 64)
	if err != nil {
		return nil, nil
	}
	codes, err := resolveCodes(q, []string{code})
	if err != nil || codes[code].Type != "T" {
		return nil, err
	}
	task := codes[code].Id
	out := &contract.ProblemChange{Kind: kind, Number: number}
	if _, err := q.db().DeliveryQuestionPublication(q.ctx(), db.DeliveryQuestionPublicationParams{TaskID: task, ProjectID: project,
		Repo: repo, Provider: provider, Host: host, Number: m[5]}); err == nil {
		return out, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	proof, err := q.db().TaskDeliveryProof(q.ctx(), task)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil || deref(proof.ProjectID) != project {
		return nil, err
	}
	url := "https://" + host + "/" + repo + "/" + m[4] + "/" + m[5]
	if pr, err := retainedDelivery(proof); err == nil && pr.Number == number && strings.EqualFold(strings.TrimSuffix(pr.URL, "/"), url) {
		return out, nil
	}
	return nil, nil
}
