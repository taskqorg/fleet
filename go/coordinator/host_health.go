package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	hostHealthCausePrefix = "problem:host:"
	hostHealthCauseSuffix = ":health-"
	hostHealthRule        = "host-health"
	hostHealthGap         = 90 * time.Second
)

type hostHealthPolicy struct {
	MemoryPSI      float64 `json:"memoryPsi"`
	MacMemoryLevel string  `json:"macMemoryLevel"`
	SwapShare      float64 `json:"swapShare"`
	ResidentBytes  float64 `json:"residentBytes"`
	Hold           string  `json:"hold"`
}

var defaultHostHealth = hostHealthPolicy{MemoryPSI: 5, MacMemoryLevel: "warning", SwapShare: 0.8, ResidentBytes: 8 << 30, Hold: "4m"}

func (p hostHealthPolicy) duration() time.Duration {
	d, _ := time.ParseDuration(p.Hold)
	return d
}

var configuredHostHealth = sync.OnceValues(func() (map[string]hostHealthPolicy, error) {
	return parseHostHealthPolicies(os.Getenv("FLEET_HOST_HEALTH_POLICIES"))
})

func parseHostHealthPolicies(raw string) (map[string]hostHealthPolicy, error) {
	policies := map[string]hostHealthPolicy{}
	if raw == "" {
		return policies, nil
	}
	var routes map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &routes); err != nil || routes == nil {
		return nil, fmt.Errorf("invalid FLEET_HOST_HEALTH_POLICIES object")
	}
	for host, entry := range routes {
		policy := defaultHostHealth
		dec := json.NewDecoder(strings.NewReader(string(entry)))
		dec.DisallowUnknownFields()
		if !hostID.MatchString(host) || len(entry) == 0 || entry[0] != '{' || dec.Decode(&policy) != nil ||
			policy.MemoryPSI <= 0 || policy.MemoryPSI > 100 ||
			(policy.MacMemoryLevel != "warning" && policy.MacMemoryLevel != "critical") ||
			policy.SwapShare <= 0 || policy.SwapShare > 1 ||
			policy.ResidentBytes <= 0 || policy.duration() < time.Millisecond || policy.duration() >= 90*24*time.Hour {
			return nil, fmt.Errorf("invalid host health policy for %q", host)
		}
		policies[host] = policy
	}
	return policies, nil
}

func hostHealthPolicyFor(policies map[string]hostHealthPolicy, host string) hostHealthPolicy {
	if policy, ok := policies[host]; ok {
		return policy
	}
	return defaultHostHealth
}

type hostHealthSample struct {
	contract.HostHealthPoint
	HostID, TraceID string
	Consumers       []string
}

func init() {
	op("host_health", hostHealth)
	op("execution_host_pressure", executionHostPressure)
	op("ci_job_host_pressure", ciJobHostPressure)
}

func (s hostHealthSample) atMs() int64 {
	at, err := time.Parse(time.RFC3339Nano, s.At)
	if err != nil {
		return 0
	}
	return at.UnixMilli()
}

type pressureEvidence struct {
	contract.HostPressureWindow
	trace    string
	consumer string
	value    float64
}

// A window requires observations of the same signal (and consumer command, where applicable)
// across the entire hold. A single high point and the unseen time after the last beat prove no interval.
func hostHealthWindows(samples []hostHealthSample, policy hostHealthPolicy) []pressureEvidence {
	var windows []pressureEvidence
	active := map[string]pressureEvidence{}
	hold := policy.duration().Milliseconds()
	for _, sample := range samples {
		at := sample.atMs()
		if at <= 0 {
			continue
		}
		next := map[string]pressureEvidence{}
		observe := func(signal contract.HostPressureSignal, consumer string, value float64) {
			key := string(signal) + ":" + consumer
			if _, exists := next[key]; exists {
				return
			}
			evidence := active[key]
			if evidence.FromMs == 0 || at-evidence.ToMs > hostHealthGap.Milliseconds() {
				evidence = pressureEvidence{HostPressureWindow: contract.HostPressureWindow{Signal: signal, FromMs: at}, consumer: consumer}
			}
			evidence.ToMs, evidence.trace, evidence.value = at, sample.TraceID, value
			next[key] = evidence
		}
		if v := sample.MemorySomeAvg10; v != nil && *v >= policy.MemoryPSI && *v <= 100 {
			observe(contract.HostPressureSignalMemory, "", *v)
		} else if level := deref(sample.MemoryPressureLevel); level == "critical" || level == "warning" && policy.MacMemoryLevel == "warning" {
			observe(contract.HostPressureSignalMemory, "", 1)
		}
		if used, total := sample.SwapUsed, sample.SwapTotal; used != nil && total != nil && *total > 0 && *used <= *total {
			if share := *used / *total; share >= policy.SwapShare {
				observe(contract.HostPressureSignalSwap, "", share)
			}
		}
		for _, consumer := range sample.TopRss {
			if consumer.ResidentBytes >= policy.ResidentBytes && !math.IsInf(consumer.ResidentBytes, 0) {
				observe(contract.HostPressureSignalConsumer, consumer.Command, consumer.ResidentBytes)
			}
		}
		for key, evidence := range active {
			if resumed, ok := next[key]; (!ok || resumed.FromMs != evidence.FromMs) && evidence.ToMs-evidence.FromMs >= hold {
				windows = append(windows, evidence)
			}
		}
		active = next
	}
	for _, evidence := range active {
		if evidence.ToMs-evidence.FromMs >= hold {
			windows = append(windows, evidence)
		}
	}
	return windows
}

func hostHealth(q *Request, r *contract.HostHealthRequest) (contract.HostHealthReply, error) {
	now := nowMs()
	if strings.TrimSpace(r.HostId) == "" || r.FromMs <= 0 || r.ToMs < r.FromMs || r.ToMs > now {
		return contract.HostHealthReply{}, fail(400, "Specify hostId and a past interval with fromMs <= toMs")
	}
	rows, policy, err := hostHealthForInterval(q.ctx(), r.HostId, r.FromMs, r.ToMs, now)
	if err != nil {
		return contract.HostHealthReply{}, fail(503, "Host health unavailable")
	}
	reply := contract.HostHealthReply{HostId: r.HostId, FromMs: r.FromMs, ToMs: r.ToMs,
		Points: []contract.HostHealthPoint{}, Pressure: []contract.HostPressureWindow{}}
	for _, row := range rows {
		if at := row.atMs(); at >= r.FromMs && at <= r.ToMs {
			reply.Points = append(reply.Points, row.HostHealthPoint)
		}
	}
	reply.Pressure = hostHealthOverlap(rows, policy, r.FromMs, r.ToMs)
	return reply, nil
}

// Read enough adjacent beats to detect windows that started before the requested interval or
// qualified after it. Only observations currently available can establish an overlap.
func hostHealthForInterval(ctx context.Context, host string, from, to, now int64) ([]hostHealthSample, hostHealthPolicy, error) {
	policies, err := configuredHostHealth()
	if err != nil {
		return nil, hostHealthPolicy{}, err
	}
	policy := hostHealthPolicyFor(policies, host)
	padding := (policy.duration() + hostHealthGap).Milliseconds()
	rows, err := readHostHealth(ctx, host, max(1, from-padding), min(now, to+padding))
	return rows, policy, err
}

func hostHealthOverlap(rows []hostHealthSample, policy hostHealthPolicy, from, to int64) []contract.HostPressureWindow {
	overlap := []contract.HostPressureWindow{}
	for _, evidence := range hostHealthWindows(rows, policy) {
		if evidence.ToMs >= from && evidence.FromMs <= to {
			window := evidence.HostPressureWindow
			window.FromMs, window.ToMs = max(from, window.FromMs), min(to, window.ToMs)
			overlap = append(overlap, window)
		}
	}
	slices.SortFunc(overlap, func(a, b contract.HostPressureWindow) int {
		return cmp.Or(cmp.Compare(a.FromMs, b.FromMs), cmp.Compare(a.ToMs, b.ToMs), cmp.Compare(a.Signal, b.Signal))
	})
	return slices.Compact(overlap)
}

func hostHealthProblemCause(cause string) bool {
	host, ok := strings.CutPrefix(cause, hostHealthCausePrefix)
	return ok && strings.Contains(host, hostHealthCauseSuffix)
}

func readHostHealthFindings(ctx context.Context, now time.Time) ([]contract.Finding, error) {
	policies, err := configuredHostHealth()
	if err != nil {
		return nil, err
	}
	lookback := defaultHostHealth.duration() + hostHealthGap*2
	for _, policy := range policies {
		lookback = max(lookback, policy.duration()+hostHealthGap*2)
	}
	rows, err := readHostHealth(ctx, "", now.Add(-lookback).UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	var findings []contract.Finding
	for len(rows) > 0 {
		host := rows[0].HostID
		n := 1
		for n < len(rows) && rows[n].HostID == host {
			n++
		}
		policy := hostHealthPolicyFor(policies, host)
		latest := rows[n-1].atMs()
		if latest > 0 && now.UnixMilli()-latest <= hostHealthGap.Milliseconds() {
			active := map[contract.HostPressureSignal]pressureEvidence{}
			for _, evidence := range hostHealthWindows(rows[:n], policy) {
				prior, exists := active[evidence.Signal]
				if evidence.ToMs == latest && (!exists || evidence.value > prior.value || evidence.value == prior.value && evidence.consumer < prior.consumer) {
					active[evidence.Signal] = evidence
				}
			}
			for signal, evidence := range active {
				message := fmt.Sprintf("Host %s has sustained %s pressure.", host, signal)
				switch signal {
				case contract.HostPressureSignalMemory:
					if level := rows[n-1].MemoryPressureLevel; level != nil {
						message = fmt.Sprintf("Host %s is under memory pressure. macOS reported %s at the latest heartbeat.", host, *level)
					} else {
						message = fmt.Sprintf("Host %s is under memory pressure. Memory PSI was %.2f%% at the latest heartbeat.", host, evidence.value)
					}
				case contract.HostPressureSignalSwap:
					message = fmt.Sprintf("Host %s has sustained high swap use. The latest heartbeat shows %.2f%% occupied.", host, evidence.value*100)
				case contract.HostPressureSignalConsumer:
					message = fmt.Sprintf("Host %s repeatedly reported %s above the resident memory threshold. Latest RSS %s GB.", host, evidence.consumer, gb(evidence.value))
				}
				findings = append(findings, contract.Finding{Rule: hostHealthRule, HostId: &host, Subject: host,
					Cause: hostHealthCausePrefix + host + hostHealthCauseSuffix + string(signal), Value: evidence.value,
					Text: &message, Exemplars: []string{evidence.trace}})
			}
		}
		rows = rows[n:]
	}
	return findings, nil
}

func executionHostPressure(q *Request, r *contract.ExecutionHostPressureRequest) (contract.ExecutionHostPressureReply, error) {
	out := contract.ExecutionHostPressureReply{Pressure: []contract.HostPressureWindow{}}
	if strings.TrimSpace(r.ExecutionId) == "" {
		return out, fail(400, "Specify executionId")
	}
	var execution db.Execution
	if err := q.app.store.Read(q.ctx(), q, func(tx *Request) error {
		var err error
		execution, err = tx.db().ExecutionByID(tx.ctx(), r.ExecutionId)
		return err
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return out, errNotFound
		}
		return out, err
	}
	return workHostPressure(q.ctx(), deref(execution.HostID), execution.StartedAt, execution.EndedAt,
		executionEnds(string(execution.State)), string(execution.State) == "failed"), nil
}

func workHostPressure(ctx context.Context, host string, started, ended *time.Time, terminal, failed bool) contract.ExecutionHostPressureReply {
	out := contract.ExecutionHostPressureReply{HostId: optStr(host), Pressure: []contract.HostPressureWindow{}}
	if host == "" || started == nil {
		out.Unavailable = ptr("Work host or start time is unknown")
		return out
	}
	now := nowMs()
	from, to := started.UnixMilli(), now
	if ended != nil {
		to = ended.UnixMilli()
	} else if terminal {
		out.Unavailable = ptr("Work finish time is unknown")
		return out
	}
	if from <= 0 || to < from || to > now {
		out.Unavailable = ptr("Work interval is invalid")
		return out
	}
	rows, policy, err := hostHealthForInterval(ctx, host, from, to, now)
	if err != nil {
		out.Unavailable = ptr("Host health unavailable")
		return out
	}
	out.Pressure = hostHealthOverlap(rows, policy, from, to)
	if len(out.Pressure) == 0 {
		out.Unavailable = ptr("No pressure overlap established from retained host samples")
	} else if failed {
		out.FailureClassification = ptr("host_pressure_overlap")
	}
	return out
}
