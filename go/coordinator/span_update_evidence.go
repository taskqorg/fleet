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

	"fleet/contract"
	"fleet/obs"
)

const (
	updaterSource = "fleet.update.self_source"
	updaterState  = "fleet.update.self_state"
	updaterSHA    = "fleet.update.self_sha256"
)

var updaterBatchName = regexp.MustCompile(`^[0-9]+-[0-9]+\.jsonl$`)
var updaterDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type updaterBatchReader func(name string) (data []byte, untrusted bool)

func readProtectedUpdaterBatch(name string) ([]byte, bool) {
	return readUpdaterBatch("/", strings.TrimPrefix(updateSpanDir, "/"), name, 0)
}

func clearUpdaterEvidence(attrs map[string]string) {
	delete(attrs, updaterSource)
	delete(attrs, updaterState)
	delete(attrs, updaterSHA)
}

func updaterEvidenceAttr(key string) bool {
	return key == updaterSource || key == updaterState || key == updaterSHA
}

type updaterTraceBatch struct {
	trace string
	spans map[string]*obs.Span
	child *obs.Span
	loss  *obs.Span
}

func decodeUpdaterBatch(data []byte) (*updaterTraceBatch, contract.UpdaterEvidenceReason) {
	if !bytes.HasSuffix(data, []byte("\n")) {
		return nil, contract.UpdaterEvidenceReasonBatchShape
	}
	lines := bytes.Split(data[:len(data)-1], []byte("\n"))
	if len(lines) < 3 {
		return nil, contract.UpdaterEvidenceReasonBatchShape
	}
	// Buffer.Take writes the independent loss reading after obs.Root ends.
	var loss obs.Span
	if reason := decodeUpdaterSpan(lines[len(lines)-1], &loss); reason != "" {
		return nil, reason
	}
	if loss.Name != "telemetry.drops" ||
		loss.Kind != obs.KindCheck || loss.Outcome != obs.OK || loss.ParentSpanID != "" || loss.DurationNs != 0 ||
		!obs.ValidTraceID(loss.TraceID) || loss.Attrs["fleet.span_dropped"] != "0" {
		return nil, contract.UpdaterEvidenceReasonBatchLoss
	}
	batch := &updaterTraceBatch{spans: make(map[string]*obs.Span), loss: &loss}
	var root *obs.Span
	for _, line := range lines[:len(lines)-1] {
		var s obs.Span
		if reason := decodeUpdaterSpan(line, &s); reason != "" {
			return nil, reason
		}
		if s.Service != "fleet-update" || s.Name == "telemetry.drops" ||
			s.Service != loss.Service || s.Version != loss.Version || s.HostID != loss.HostID || s.TraceID == loss.TraceID ||
			s.ProjectID != nil || s.TaskID != nil || s.ExecutionID != nil || s.ExperimentID != nil || s.AccountID != nil ||
			batch.spans[s.SpanID] != nil {
			return nil, contract.UpdaterEvidenceReasonBatchShape
		}
		if s.DurationNs > math.MaxInt64 {
			return nil, contract.UpdaterEvidenceReasonBatchTime
		}
		if batch.trace == "" {
			batch.trace = s.TraceID
		}
		if s.TraceID != batch.trace {
			return nil, contract.UpdaterEvidenceReasonBatchShape
		}
		batch.spans[s.SpanID] = &s
		switch s.Name {
		case "update.pds18":
			if root != nil || s.ParentSpanID != "" || s.Kind != obs.KindInternal || s.Outcome != obs.OK {
				return nil, contract.UpdaterEvidenceReasonBatchShape
			}
			root = &s
		case "update.self_digest":
			if batch.child != nil || s.Kind != obs.KindInternal || s.Outcome != obs.OK {
				return nil, contract.UpdaterEvidenceReasonBatchShape
			}
			batch.child = &s
		}
	}
	if root == nil || !obs.ValidTraceID(root.TraceID) || batch.child == nil || batch.child.ParentSpanID != root.SpanID ||
		root.Version == "" {
		return nil, contract.UpdaterEvidenceReasonBatchShape
	}
	if loss.Start < root.Start {
		return nil, contract.UpdaterEvidenceReasonBatchTime
	}
	for id, s := range batch.spans {
		if id != root.SpanID && (s.ParentSpanID == id || batch.spans[s.ParentSpanID] == nil) {
			return nil, contract.UpdaterEvidenceReasonBatchShape
		}
	}
	digest, hasDigest := batch.child.Attrs[updaterSHA]
	switch batch.child.Attrs[updaterState] {
	case "current":
		if !updaterDigest.MatchString(digest) {
			return nil, contract.UpdaterEvidenceReasonBatchShape
		}
	case "replaced", "unknown":
		if hasDigest {
			return nil, contract.UpdaterEvidenceReasonBatchShape
		}
	default:
		return nil, contract.UpdaterEvidenceReasonBatchShape
	}
	return batch, ""
}

func decodeUpdaterSpan(line []byte, span *obs.Span) contract.UpdaterEvidenceReason {
	if json.Unmarshal(line, span) != nil {
		return contract.UpdaterEvidenceReasonBatchShape
	}
	if obs.Valid(span) {
		return ""
	}
	if _, err := time.Parse(obs.TimeFormat, span.Start); err != nil && span.Start != "" {
		return contract.UpdaterEvidenceReasonBatchTime
	}
	return contract.UpdaterEvidenceReasonBatchShape
}

// The private source field holds an intake failure code or a locator bound to the bytes seen at intake.
// A binding only gains authority after the protected file and every row have been checked again.
func updaterBatchSource(name string, data []byte) string {
	return fmt.Sprintf("%s:%x", name, sha256.Sum256(data))
}

func verifiedUpdaterEvidence(q *Request, trace string, rows []spanRow, readBatch updaterBatchReader) (*obs.Span, contract.UpdaterEvidenceReason) {
	if !slices.ContainsFunc(rows, func(row spanRow) bool {
		return row.Service == "fleet-update" && (row.Name == "update.pds18" || row.Name == "update.self_digest")
	}) {
		return nil, ""
	}
	first := slices.IndexFunc(rows, func(row spanRow) bool { return row.Service == "fleet-update" })
	source := rows[first].Attrs[updaterSource]
	switch reason := contract.UpdaterEvidenceReason(source); reason {
	case "":
		return nil, contract.UpdaterEvidenceReasonNoIntakeSource
	case contract.UpdaterEvidenceReasonIntakeUntrustedFile, contract.UpdaterEvidenceReasonIntakeProtectedReadFailed,
		contract.UpdaterEvidenceReasonIntakeBatchShape, contract.UpdaterEvidenceReasonIntakeBatchTime, contract.UpdaterEvidenceReasonIntakeBatchLoss:
		if slices.ContainsFunc(rows, func(row spanRow) bool {
			return row.Service == "fleet-update" && row.Attrs[updaterSource] != source
		}) {
			return nil, contract.UpdaterEvidenceReasonProducerRowMismatch
		}
		return nil, reason
	}
	name, digest, ok := strings.Cut(source, ":")
	if obs.HostID == "" || !ok || !updaterBatchName.MatchString(name) || !updaterDigest.MatchString(digest) {
		return nil, contract.UpdaterEvidenceReasonProtectedIdentity
	}
	data, untrusted := readBatch(name)
	if untrusted || data != nil && updaterBatchSource(name, data) != source {
		return nil, contract.UpdaterEvidenceReasonProtectedIdentity
	}
	if data == nil {
		return nil, contract.UpdaterEvidenceReasonProtectedRereadFailed
	}
	batch, reason := decodeUpdaterBatch(data)
	if reason != "" {
		return nil, reason
	}
	if batch.trace != trace {
		return nil, contract.UpdaterEvidenceReasonBatchShape
	}
	// Span IDs are shared across services in the trace. A collision would make
	// it ambiguous which returned row should carry the evidence.
	seen := make(map[string]bool, len(rows))
	matched := 0
	for _, row := range rows {
		if row.Visible != 1 || seen[row.SpanID] {
			return nil, contract.UpdaterEvidenceReasonProducerRowMismatch
		}
		seen[row.SpanID] = true
		if row.Service == "fleet-update" {
			if reason := updaterRowMismatch(row, batch.spans[row.SpanID], source); reason != "" {
				return nil, reason
			}
			matched++
			continue
		}
		for _, key := range [...]string{updaterSource, updaterState, updaterSHA} {
			if _, present := row.Attrs[key]; present {
				return nil, contract.UpdaterEvidenceReasonProducerRowMismatch
			}
		}
	}
	if matched != len(batch.spans) {
		return nil, contract.UpdaterEvidenceReasonProducerRowMismatch
	}
	loss, err := queryTraceRows(q, "trace_id = {t:String}", map[string]string{"t": batch.loss.TraceID}, 2)
	if slices.ContainsFunc(loss, func(row spanRow) bool { return row.Visible != 1 }) {
		return nil, ""
	}
	if err != nil || len(loss) != 1 || updaterRowMismatch(loss[0], batch.loss, source) != "" {
		return nil, contract.UpdaterEvidenceReasonIndependentLossUnverified
	}
	return batch.child, ""
}

func updaterRowMismatch(row spanRow, s *obs.Span, source string) contract.UpdaterEvidenceReason {
	if s == nil || row.Visible != 1 || row.Attrs[updaterSource] != source ||
		row.TraceID != s.TraceID || row.SpanID != s.SpanID || row.Service != s.Service ||
		row.HostID != obs.HostID || row.Version != s.Version || row.ProjectID != "" || row.TaskID != "" ||
		row.ExecutionID != "" || row.Parent != s.ParentSpanID || row.Name != s.Name || row.Kind != s.Kind ||
		row.Outcome != s.Outcome || row.ErrorClass != s.ErrorClass {
		return contract.UpdaterEvidenceReasonProducerRowMismatch
	}
	start, err := time.Parse(obs.TimeFormat, row.Start)
	if err != nil || start.Format(obs.TimeFormat) != s.Start || row.DurationNs != s.DurationNs {
		return contract.UpdaterEvidenceReasonProducerRowTime
	}
	expected := maps.Clone(s.Attrs)
	clearUpdaterEvidence(expected)
	actual := maps.Clone(row.Attrs)
	delete(actual, updaterSource)
	if !maps.Equal(expected, actual) {
		return contract.UpdaterEvidenceReasonProducerRowMismatch
	}
	return ""
}
