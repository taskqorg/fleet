// The saved measurement of a delivery check's telemetry reads (docs/contracts/task-lifecycle.md, Saved measurement).
package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	telemetrySampleBytes = 64 << 10
	telemetrySampleReads = 50
	telemetrySampleDays  = 30
)

var measurementLine = regexp.MustCompile("(?m)^[ \t]*(?:(?:[-*+]|[0-9]+[.)])[ \t]+)?Measurement:[ \t]*`?([0-9a-zA-Z-]+)")

type telemetryCheck struct {
	execution, project, task, key, director string
	subject                                 liveCheckSubject
}

type telemetryMeasurementFacts struct {
	contract.TelemetryMeasurement
	Director            string          `json:"director"`
	Request             json.RawMessage `json:"request"`
	Replay              *signalReplay   `json:"replay,omitempty"` // an open signal replay observation
	InstallationBinding string          `json:"installationBinding,omitempty"`
}

// telemetryCheckRun names the delivery check whose run is reading, nil for any other caller. It keeps the run's span
// reads to the task's project and unowned system spans, so the saved sample holds no other project's rows.
func telemetryCheckRun(q *Request) (*telemetryCheck, error) {
	eid, ok := strings.CutPrefix(q.agent, "execution:")
	if !ok || eid == "" {
		return nil, nil
	}
	var out *telemetryCheck
	err := q.app.store.Read(q.ctx(), q, func(tq *Request) error {
		e, err := executionMaybe(tq, eid)
		if err != nil || e == nil {
			return err
		}
		s, err := sessionMaybe(tq, e.SessionID)
		if err != nil || s == nil {
			return err
		}
		check := deliveryCheckOf(s.rest)
		if check == nil {
			return nil
		}
		link, err := tq.db().AgentExecutionLink(tq.ctx(), eid)
		if err != nil {
			return err
		}
		out = &telemetryCheck{execution: eid, project: deref(link.ProjectID), task: deref(link.TaskID), key: check.Key, director: s.DirectedBy}
		t, err := taskLoad(tq, out.task)
		if err != nil {
			return err
		}
		out.subject, err = liveCheckSubjectFor(tq, t)
		return err
	})
	if out != nil {
		q.hubSpanProjects = []string{out.project}
	}
	return out, err
}

// saveTelemetryMeasurement stores one read once, apart from any conclusion. m carries what the reply itself says; reason
// is already set when the reply is not whole.
func saveTelemetryMeasurement(q *Request, c *telemetryCheck, m contract.TelemetryMeasurement, from, to time.Time, request, reply any) (*contract.TelemetryMeasurement, error) {
	at, subject := time.Now().UTC(), c.subject
	sample, err := redactSample(reply)
	if err != nil {
		return nil, err
	}
	pr := subject.delivery
	why := func(reason string) {
		if m.Reason == nil {
			m.Reason = ptr(reason)
		}
	}
	stamp := func(t time.Time) *string {
		if t.IsZero() {
			return nil
		}
		return ptr(t.UTC().Format(time.RFC3339Nano))
	}
	switch {
	case subject.checkKey == "" || subject.installedAt.IsZero():
		why("The task has no verified current installation and check.")
	case subject.checkKey != c.key:
		why("The read belongs to another delivery or criterion than the admitted check.")
	case from.IsZero() || to.IsZero():
		why("The read has no time window.")
	case from.Before(subject.installedAt):
		why("The window starts before the installation.")
	case to.After(at):
		why("The window ends after the read; later spans are missing from it.")
	}
	if spanWriter != nil && !to.IsZero() {
		waiting, err := spanWriter.Waiting()
		if err != nil || waiting.Rows > 0 && waiting.Oldest.Before(to) {
			why("Spans of the window may still wait for the span store.")
		}
	}
	if len(sample) > telemetrySampleBytes {
		why("The sample exceeds 64 KiB and is not kept; narrow the read.")
		sample = ""
	}
	m.From, m.To, m.ObservedAt, m.CheckKey = stamp(from), stamp(to), stamp(at), ptr(c.key)
	m.Release, m.HeadSha, m.MergeSha, m.InstalledAt = strPtr(pr.Release), strPtr(pr.HeadSHA), strPtr(pr.MergeSHA), stamp(subject.installedAt)
	m.Unit, m.Complete = "span", m.Reason == nil
	err = q.app.store.Write(q.ctx(), q, nil, func(tq *Request) error {
		n, err := tq.db().TelemetryCheckReadCount(tq.ctx(), c.execution)
		if err != nil {
			return err
		}
		if n >= telemetrySampleReads {
			m.Complete, m.Reason = false, ptr("This run already saved 50 measurements; this read is not saved.")
			return nil
		}
		m.Id = ptr(newID())
		if err := tq.db().TelemetryCheckReadExpire(tq.ctx(), pgtype.Timestamptz{Time: at.AddDate(0, 0, -telemetrySampleDays), Valid: true}); err != nil {
			return err
		}
		return tq.db().TelemetryCheckReadInsert(tq.ctx(), db.TelemetryCheckReadInsertParams{
			ID: *m.Id, ExecutionID: c.execution, ProjectID: c.project, TaskID: c.task, CheckKey: c.key, ObservedAt: at,
			Facts:  jsonBytes(telemetryMeasurementFacts{TelemetryMeasurement: m, Director: c.director, Request: jsonBytes(request)}),
			Sample: optStr(sample),
		})
	})
	return &m, err
}

// redactSample redacts each string value before serializing, so the stored sample stays readable. Only a span
// attribute's name is data that can mark its value as a credential; the reply's own field names are not.
func redactSample(reply any) (string, error) {
	var v any
	if err := json.Unmarshal(jsonBytes(reply), &v); err != nil {
		return "", err
	}
	var walk func(field string, v any) any
	walk = func(field string, v any) any {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				if value, ok := child.(string); ok && field == "attrs" && contract.RedactSecrets(value) == value {
					if pair := string(jsonBytes(map[string]string{k: value})); contract.RedactSecrets(pair) != pair {
						x[k] = "[redacted]"
						continue
					}
				}
				x[k] = walk(k, child)
			}
		case []any:
			for i, child := range x {
				x[i] = walk(field, child)
			}
		case string:
			return contract.RedactSecrets(x)
		}
		return v
	}
	return string(jsonBytes(walk("", v))), nil
}

// readTelemetryMeasurement returns the saved facts to the project's readers, and the sample to its director or a
// full-access reader.
func readTelemetryMeasurement(q *Request, id string) (contract.TelemetryQueryReply, error) {
	out := contract.TelemetryQueryReply{Spans: []contract.Span{}, Groups: []contract.TelemetryGroup{}}
	var row db.TelemetryCheckRead
	err := q.app.store.Read(q.ctx(), q, func(tq *Request) error {
		var err error
		row, err = tq.db().TelemetryCheckRead(tq.ctx(), id)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!mayAccessProjectID(q.person, row.ProjectID) ||
		q.hubSpanProjects != nil && !slices.Contains(q.hubSpanProjects, row.ProjectID)) {
		return out, errNotFound
	}
	if err != nil {
		return out, err
	}
	var f telemetryMeasurementFacts
	if err := json.Unmarshal(row.Facts, &f); err != nil {
		return out, err
	}
	switch {
	case f.Operation == workReportOperation:
		out.Narrow = ptr("Only work-report receipt metadata is stored.")
	case !fullAccess(q.person) && (q.person == nil || q.person.Email != f.Director):
		out.Narrow = ptr("The sample is readable by the check's director and full-access readers.")
	case row.Sample == nil:
		out.Narrow = ptr("The sample is no longer kept; the facts remain.")
	default:
		// A trace reply is kept in its own shape: its spans read the same here.
		if err := json.Unmarshal([]byte(*row.Sample), &out); err != nil {
			return out, err
		}
		if out.Groups == nil {
			out.Groups = []contract.TelemetryGroup{}
		}
	}
	f.TelemetryMeasurement.Id = &row.ID
	out.Measurement = &f.TelemetryMeasurement
	return out, nil
}

// measurementRefusal says why an affirmative report of a delivery check does not rest on complete saved measurements of
// this run on the current installation.
func measurementRefusal(q *Request, executionID, taskID, key, summary string) (string, error) {
	named := measurementLine.FindAllStringSubmatch(summary, -1)
	if len(named) == 0 {
		return "Name the saved measurement behind the result, each on its own line: Measurement: <id> (the measurement.id of a telemetry read with complete true).", nil
	}
	t, err := taskLoad(q, taskID)
	if err != nil {
		return "", err
	}
	subject, err := liveCheckSubjectFor(q, t)
	if err != nil {
		return "", err
	}
	counted := false
	for _, line := range named {
		id := line[1]
		row, err := q.db().TelemetryCheckRead(q.ctx(), id)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (row.ExecutionID != executionID || row.TaskID != taskID) {
			return "Measurement " + id + " is not a saved read of this run.", nil
		}
		if err != nil {
			return "", err
		}
		var f telemetryMeasurementFacts
		if err := json.Unmarshal(row.Facts, &f); err != nil {
			return "", err
		}
		installed, _ := time.Parse(time.RFC3339Nano, deref(f.InstalledAt))
		switch {
		case f.Operation == workReportOperation:
			return "Measurement " + id + " is a work-report receipt, not a telemetry measurement.", nil
		case !f.Complete:
			return "Measurement " + id + " is incomplete: " + deref(f.Reason), nil
		case row.CheckKey != key || subject.checkKey != key:
			return "Measurement " + id + " belongs to another delivery or criterion.", nil
		case !installed.Equal(subject.installedAt):
			return "Measurement " + id + " was read on an earlier installation.", nil
		}
		counted = counted || f.Count > 0
	}
	if !counted {
		return "No named measurement counted a span: without a denominator the result is not shown.", nil
	}
	return "", nil
}
