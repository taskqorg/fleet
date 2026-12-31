package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/obs"
)

const (
	updaterSource = "fleet.update.self_source"
	updaterState  = "fleet.update.self_state"
	updaterSHA    = "fleet.update.self_sha256"
)

var updaterBatchName = regexp.MustCompile(`^[0-9]+-[0-9]+\.jsonl$`)
var updaterDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func readProtectedUpdaterBatch(name string) []byte {
	return readUpdaterBatch("/", strings.TrimPrefix(updateSpanDir, "/"), name, 0)
}

func clearUpdaterEvidence(attrs map[string]string) {
	delete(attrs, updaterSource)
	delete(attrs, updaterState)
	delete(attrs, updaterSHA)
}

type updaterTraceBatch struct {
	trace string
	spans map[string]*obs.Span
	child *obs.Span
	loss  *obs.Span
}

func decodeUpdaterBatch(data []byte) *updaterTraceBatch {
	if !bytes.HasSuffix(data, []byte("\n")) {
		return nil
	}
	lines := bytes.Split(data[:len(data)-1], []byte("\n"))
	if len(lines) < 3 {
		return nil
	}
	// Buffer.Take writes the independent loss reading after obs.Root ends.
	var loss obs.Span
	if json.Unmarshal(lines[len(lines)-1], &loss) != nil || !obs.Valid(&loss) || loss.Name != "telemetry.drops" ||
		loss.Kind != obs.KindCheck || loss.Outcome != obs.OK || loss.ParentSpanID != "" || loss.DurationNs != 0 ||
		!obs.ValidTraceID(loss.TraceID) || loss.Attrs["fleet.span_dropped"] != "0" {
		return nil
	}
	batch := &updaterTraceBatch{spans: make(map[string]*obs.Span), loss: &loss}
	var root *obs.Span
	for _, line := range lines[:len(lines)-1] {
		var s obs.Span
		if json.Unmarshal(line, &s) != nil || !obs.Valid(&s) || s.Service != "fleet-update" || s.Name == "telemetry.drops" ||
			s.Service != loss.Service || s.Version != loss.Version || s.HostID != loss.HostID || s.TraceID == loss.TraceID ||
			s.ProjectID != nil || s.TaskID != nil || s.ExecutionID != nil || s.ExperimentID != nil || s.AccountID != nil ||
			s.DurationNs > math.MaxInt64 || batch.spans[s.SpanID] != nil {
			return nil
		}
		if batch.trace == "" {
			batch.trace = s.TraceID
		}
		if s.TraceID != batch.trace {
			return nil
		}
		batch.spans[s.SpanID] = &s
		switch s.Name {
		case "update.pds18":
			if root != nil || s.ParentSpanID != "" || s.Kind != obs.KindInternal || s.Outcome != obs.OK {
				return nil
			}
			root = &s
		case "update.self_digest":
			if batch.child != nil || s.Kind != obs.KindInternal || s.Outcome != obs.OK {
				return nil
			}
			batch.child = &s
		}
	}
	if root == nil || !obs.ValidTraceID(root.TraceID) || batch.child == nil || batch.child.ParentSpanID != root.SpanID ||
		root.Version == "" || loss.Start < root.Start {
		return nil
	}
	for id, s := range batch.spans {
		if id != root.SpanID && (s.ParentSpanID == id || batch.spans[s.ParentSpanID] == nil) {
			return nil
		}
	}
	digest, hasDigest := batch.child.Attrs[updaterSHA]
	switch batch.child.Attrs[updaterState] {
	case "current":
		if !updaterDigest.MatchString(digest) {
			return nil
		}
	case "replaced", "unknown":
		if hasDigest {
			return nil
		}
	default:
		return nil
	}
	return batch
}

// The private source field is a locator and a binding to the bytes seen at intake. A stored
// value only gains authority after the protected file and every row have been checked again.
func updaterBatchSource(name string, data []byte) string {
	return fmt.Sprintf("%s:%x", name, sha256.Sum256(data))
}

func verifiedUpdaterEvidence(q *Request, trace string, rows []spanRow, readBatch func(string) []byte) *obs.Span {
	if obs.HostID == "" {
		return nil
	}
	first := slices.IndexFunc(rows, func(row spanRow) bool { return row.Service == "fleet-update" })
	if first < 0 {
		return nil
	}
	source := rows[first].Attrs[updaterSource]
	name, _, ok := strings.Cut(source, ":")
	if !ok || !updaterBatchName.MatchString(name) {
		return nil
	}
	data := readBatch(name)
	if data == nil || updaterBatchSource(name, data) != source {
		return nil
	}
	batch := decodeUpdaterBatch(data)
	if batch == nil || batch.trace != trace {
		return nil
	}
	// Span IDs are shared across services in the trace. A collision would make
	// it ambiguous which returned row should carry the evidence.
	seen := make(map[string]bool, len(rows))
	matched := 0
	for _, row := range rows {
		if row.Visible != 1 || seen[row.SpanID] {
			return nil
		}
		seen[row.SpanID] = true
		if row.Service == "fleet-update" {
			if !matchesUpdaterRow(row, batch.spans[row.SpanID], source) {
				return nil
			}
			matched++
			continue
		}
		for _, key := range [...]string{updaterSource, updaterState, updaterSHA} {
			if _, present := row.Attrs[key]; present {
				return nil
			}
		}
	}
	if matched != len(batch.spans) {
		return nil
	}
	loss, err := queryTraceRows(q, "trace_id = {t:String}", map[string]string{"t": batch.loss.TraceID}, 2)
	if err != nil || len(loss) != 1 || !matchesUpdaterRow(loss[0], batch.loss, source) {
		return nil
	}
	return batch.child
}

func matchesUpdaterRow(row spanRow, s *obs.Span, source string) bool {
	if s == nil || row.Visible != 1 || row.Attrs[updaterSource] != source ||
		row.TraceID != s.TraceID || row.SpanID != s.SpanID || row.Service != s.Service ||
		row.HostID != obs.HostID || row.Version != s.Version || row.ProjectID != "" || row.TaskID != "" ||
		row.ExecutionID != "" || row.Parent != s.ParentSpanID || row.Name != s.Name || row.Kind != s.Kind ||
		row.Outcome != s.Outcome || row.DurationNs != s.DurationNs || row.ErrorClass != s.ErrorClass {
		return false
	}
	start, err := time.Parse(obs.TimeFormat, row.Start)
	if err != nil || start.Format(obs.TimeFormat) != s.Start {
		return false
	}
	expected := maps.Clone(s.Attrs)
	clearUpdaterEvidence(expected)
	actual := maps.Clone(row.Attrs)
	delete(actual, updaterSource)
	return maps.Equal(expected, actual)
}
