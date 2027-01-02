// Gateway spool ingestion, call recording, transfer completion, and key accounting.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/githubapp"
	"fleet/obs"
	"github.com/jackc/pgx/v5"
)

// Only the periodic ingest span publishes these totals. Write timing is passed to Store
// for individual call writes, excluding the dedup read and the deferred spend wake.
type connIngestTiming struct {
	storeWriteTiming
	mutexWait, spoolReadParse, spoolCleanup, spendWake       time.Duration
	dedupRead, dedupQuery                                    time.Duration
	files, fileReadErrors, lineBytes, candidates, duplicates int
	parseErrors, completed, retryLines, dedupReads           int
	spoolScan, spendWakeOutcome                              string
}

func (t *connIngestTiming) record(span *obs.Span, added int) {
	for _, stage := range []struct {
		name string
		time time.Duration
	}{
		{"mutex_wait", t.mutexWait}, {"spool_read_parse", t.spoolReadParse}, {"spool_cleanup", t.spoolCleanup},
		{"dedup_read", t.dedupRead}, {"dedup_query", t.dedupQuery},
		{"write_admission", t.writeAdmission}, {"write_lock", t.writeLock},
		{"write_work", t.writeWork}, {"write_settlement", t.writeSettlement}, {"write_backoff", t.writeBackoff},
		{"end_hooks", t.endHooks}, {"spend_wake", t.spendWake},
	} {
		span.Set("fleet.ingest."+stage.name+"_ns", strconv.FormatInt(stage.time.Nanoseconds(), 10))
	}
	for _, count := range []struct {
		name  string
		value int
	}{
		{"files", t.files}, {"file_read_errors", t.fileReadErrors}, {"line_bytes", t.lineBytes},
		{"candidates", t.candidates}, {"duplicates", t.duplicates}, {"parse_errors", t.parseErrors},
		{"added", added}, {"completed", t.completed}, {"retry_lines", t.retryLines}, {"dedup_reads", t.dedupReads},
		{"write_attempts", t.writeAttempts}, {"write_begun", t.writeBegun}, {"write_committed", t.writeCommitted},
		{"write_retries", t.writeRetries}, {"end_hook_callbacks", t.hooks},
	} {
		span.Set("fleet.ingest."+count.name, strconv.Itoa(count.value))
	}
	span.Set("fleet.ingest.spool_scan", t.spoolScan)
	span.Set("fleet.ingest.spend_wake_outcome", t.spendWakeOutcome)
}

// spoolPosition tracks the bytes already examined on the gateway's append-only file. Retry ranges
// point to unconfirmed lines in that prefix so one bad line never makes us read the rest again.
type spoolPosition struct {
	file  os.FileInfo // nil when the position comes from the database (connSpoolLoad)
	End   int64
	Retry []spoolRange
}

type spoolRange struct {
	Offset int64
	Length int
}

// connSpoolKey is the system_setting that keeps connSpool over a restart. It is written after the calls it covers, so it
// can only be behind them: a restart reads the calls of the last minute again instead of two days of them.
const connSpoolKey = "connection_spool"

func connSpoolLoad(ctx context.Context, a *App) error {
	return a.store.Read(ctx, nil, func(q *Request) error {
		saved, err := q.db().SystemSettingGet(q.ctx(), connSpoolKey)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		positions := map[string]spoolPosition{}
		if err == nil {
			if err := json.Unmarshal(saved, &positions); err != nil {
				return fmt.Errorf("system_setting %s: %w", connSpoolKey, err)
			}
		}
		a.connSpool = positions
		return nil
	})
}

type spoolLine struct {
	span spoolRange
	body []byte
}

func readSpoolLines(path string, resume spoolPosition, past bool) ([]spoolLine, spoolPosition, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, spoolPosition{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, spoolPosition{}, err
	}
	pos := spoolPosition{file: info}
	var lines []spoolLine
	if resume.file == nil && info.Size() >= resume.End ||
		resume.file != nil && os.SameFile(resume.file, info) && info.Size() >= resume.file.Size() &&
			(info.Size() != resume.file.Size() || info.ModTime().Equal(resume.file.ModTime())) {
		pos.End = resume.End
		for _, span := range resume.Retry {
			body := make([]byte, span.Length)
			if _, err := file.ReadAt(body, span.Offset); err != nil {
				return nil, spoolPosition{}, err
			}
			lines = append(lines, spoolLine{span: span, body: body})
		}
	}
	tail, err := io.ReadAll(io.NewSectionReader(file, pos.End, info.Size()-pos.End))
	if err != nil {
		return nil, spoolPosition{}, err
	}
	if !past {
		tail = tail[:bytes.LastIndexByte(tail, '\n')+1] // the gateway can still be writing its last line
	}
	for len(tail) > 0 {
		body, next, _ := bytes.Cut(tail, []byte{'\n'})
		lines = append(lines, spoolLine{span: spoolRange{Offset: pos.End, Length: len(body)}, body: body})
		pos.End += int64(len(tail) - len(next))
		tail = next
	}
	return lines, pos, nil
}

// Spool ingest (§3): a gateway call is recorded once by callId. Metered and work-linked calls keep execution totals. Each
// unrecorded line runs in its own transaction locked only by "usageKey:" + key (or NOLOCK when no usageKey), never
// acquiring GLOBAL. A past day's file is deleted once its lines are committed; a file with a line that could not be
// imported is kept.
func connIngestPass(ctx context.Context, a *App) (added int, err error) {
	timing := connIngestTiming{spoolScan: "disabled", spendWakeOutcome: "skipped"}
	writeCtx := ctx
	if span := obs.From(ctx); span != nil && span.Name == "connections.ingest" {
		defer func() { timing.record(span, added) }()
		writeCtx = context.WithValue(ctx, storeWriteTimingKey{}, &timing.storeWriteTiming)
	}
	if gatewayDir() == "" {
		return 0, nil
	}
	release, waited, _, err := a.ingestQueue.enter(ctx, "connections.ingest.queue-wait")
	timing.mutexWait = waited
	if err != nil {
		return 0, err
	}
	defer release()
	start := time.Now()
	dir := filepath.Join(gatewayDir(), "state", "spool")
	entries, err := os.ReadDir(dir)
	if err != nil {
		timing.spoolReadParse = time.Since(start)
		timing.spoolScan = "error"
		if errors.Is(err, os.ErrNotExist) {
			timing.spoolScan = "missing"
		}
		return 0, nil
	}
	timing.spoolScan = "ok"
	// A spool pass publishes one activity change per scope and spend changes for the affected executions.
	var changed []string
	defer func() {
		if len(changed) == 0 {
			return
		}
		start := time.Now()
		publishErr := a.store.Write(ctx, nil, nil, func(q *Request) error {
			return q.db().ListSpendWakeGateway(q.ctx(), changed)
		})
		timing.spendWake = time.Since(start)
		timing.spendWakeOutcome = "ok"
		if publishErr != nil {
			timing.spendWakeOutcome = "error"
		}
		err = errors.Join(err, publishErr)
	}()
	yesterday := time.Now().Add(-24 * time.Hour).UTC().Format("2006-01-02")
	names := []string{}
	for _, e := range entries {
		if spoolFile.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if a.connSpool == nil {
		if err := connSpoolLoad(ctx, a); err != nil {
			return 0, err
		}
	}
	previous := a.connSpool
	a.connSpool = make(map[string]spoolPosition, len(names))
	timing.spoolReadParse = time.Since(start)
	for _, f := range names {
		start := time.Now()
		timing.files++
		path := filepath.Join(dir, f)
		past := f[:10] < yesterday
		// Retry from the previous checkpoint on a transaction failure. A past file's final line may lack a newline.
		a.connSpool[path] = previous[path]
		lines, pos, err := readSpoolLines(path, previous[path], past)
		if err != nil {
			timing.spoolReadParse += time.Since(start)
			timing.fileReadErrors++
			continue
		}
		unimported := 0
		parsedAny := false
		type parsedLine struct {
			call contract.CallLine
			span spoolRange
		}
		var parsed []parsedLine
		var callIDs []string
		for _, line := range lines {
			timing.lineBytes += len(line.body)
			if len(bytes.TrimSpace(line.body)) == 0 {
				continue
			}
			var l contract.CallLine
			if err := json.Unmarshal(line.body, &l); err != nil {
				log.Printf("spool %s: line not imported: %v", f, err)
				unimported++
				pos.Retry = append(pos.Retry, line.span)
				continue
			}
			parsedAny = true
			if l.CallId == "" || l.TokenSha256 == nil || l.ExecutionId == nil {
				continue
			}
			parsed = append(parsed, parsedLine{call: l, span: line.span})
			callIDs = append(callIDs, "call:"+l.CallId)
		}
		timing.spoolReadParse += time.Since(start)
		timing.parseErrors += unimported
		timing.retryLines += unimported
		timing.candidates += len(callIDs)
		// Rows already recorded, with their transfer phase ("" for a one-line call).
		existing, awaits := map[string]string{}, map[string]bool{}
		if len(callIDs) > 0 {
			start := time.Now()
			err := a.store.Read(ctx, nil, func(q *Request) error {
				queries, queryCtx := q.db(), q.ctx()
				queryStart := time.Now()
				rs, err := queries.ConnCallPhases(queryCtx, callIDs)
				timing.dedupQuery += time.Since(queryStart)
				if err != nil {
					return err
				}
				for _, r := range rs {
					existing[r.ID], awaits[r.ID] = r.Phase, r.AwaitsLine
				}
				return nil
			})
			timing.dedupRead += time.Since(start)
			timing.dedupReads++
			if err != nil {
				return added, err
			}
		}
		// Lines come in the order they were written, so the one in work is the oldest not imported. A line kept for a retry
		// is no measure: it can wait for good.
		working := func(line parsedLine) {
			if line.span.Offset >= previous[path].End {
				a.importOldest.Store(line.call.StartedAt + line.call.Ms)
			}
		}
		for _, line := range parsed {
			l := line.call
			phase, recorded := existing["call:"+l.CallId]
			if l.Phase != nil && *l.Phase == contract.CallPhaseCompleted {
				// A transfer's completion line updates its started row, also one this pass just inserted from the same file.
				if phase == string(contract.CallPhaseCompleted) {
					timing.duplicates++
					continue
				}
				working(line)
				var recorded bool
				if err := a.store.Write(writeCtx, nil, nil, func(q *Request) error {
					var err error
					recorded, err = connComplete(q, l)
					return err
				}); err != nil {
					return added, err
				}
				if !recorded {
					timing.retryLines++
					pos.Retry = append(pos.Retry, line.span)
				} else {
					timing.completed++
					existing["call:"+l.CallId] = string(contract.CallPhaseCompleted)
				}
				changed = append(changed, "call:"+l.CallId)
				continue
			}
			// A row the hub wrote first still takes its gateway line once (connRecord marks it).
			if recorded && !awaits["call:"+l.CallId] {
				timing.duplicates++
				continue
			}
			working(line)
			var locks []string
			if l.UsageKey != nil && *l.UsageKey != "" {
				locks = []string{"usageKey:" + *l.UsageKey}
			}
			var ok bool
			if err := a.store.Write(writeCtx, nil, locks, func(q *Request) error {
				var err error
				ok, err = connRecord(q, l)
				if err != nil {
					return err
				}
				if ok {
					publish(q)
				}
				return nil
			}); err != nil {
				return added, err
			}
			if !ok {
				timing.retryLines++
				pos.Retry = append(pos.Retry, line.span)
			} else {
				added++
				existing["call:"+l.CallId], awaits["call:"+l.CallId] = "", false
				if l.Phase != nil {
					existing["call:"+l.CallId] = string(*l.Phase)
				}
				changed = append(changed, "call:"+l.CallId)
			}
		}
		a.importOldest.Store(0)
		start = time.Now()
		if past && unimported > 0 {
			log.Printf("spool %s: past day kept, %d line(s) not imported", f, unimported)
		} else if past {
			// Keep a newly created empty file and any file that changed during ingest.
			if info, err := os.Stat(path); err == nil && os.SameFile(pos.file, info) && info.Size() == pos.End &&
				info.ModTime().Equal(pos.file.ModTime()) && (parsedAny || time.Since(info.ModTime()) >= time.Minute) {
				if err := os.Remove(path); err == nil {
					delete(a.connSpool, path)
					timing.spoolCleanup += time.Since(start)
					continue
				}
			}
		}
		if !past {
			// Publish the in-memory checkpoint only after all writes. Past files may end in unterminated lines.
			sort.Slice(pos.Retry, func(i, j int) bool { return pos.Retry[i].Offset < pos.Retry[j].Offset })
			a.connSpool[path] = pos
		}
		timing.spoolCleanup += time.Since(start)
	}
	if len(changed) > 0 && time.Since(a.connSpoolSaved) >= time.Minute {
		if err := a.store.Write(ctx, nil, nil, func(q *Request) error {
			return q.db().SystemSettingPut(q.ctx(), db.SystemSettingPutParams{Key: connSpoolKey, Value: jsonBytes(a.connSpool), UpdatedBy: "system:connections"})
		}); err != nil {
			return added, err
		}
		a.connSpoolSaved = time.Now()
	}
	return added, nil
}

// callData: a call row's data (tool_run) from its gateway line and run token.
type callData struct {
	GatewayDecisionVersion  *int64                 `json:"gatewayDecisionVersion,omitempty"`
	GatewayStartedDecision  *storedCallDecision    `json:"gatewayStartedDecision,omitempty"`
	GatewayDecision         *storedCallDecision    `json:"gatewayDecision,omitempty"`
	HubDecision             *storedCallDecision    `json:"hubDecision,omitempty"`
	CallFailureClasses      *int64                 `json:"callFailureClasses,omitempty"`
	SQLState                *string                `json:"sqlState,omitempty"`
	Tool                    string                 `json:"tool"`
	MeshyV2Read             bool                   `json:"meshyV2Read,omitempty"`
	HubTool                 string                 `json:"hubTool,omitempty"` // connection_call, when tool is the provider's tool it called
	Connection              string                 `json:"connection"`
	ErrorClass              contract.CallClass     `json:"errorClass,omitempty"`
	TokenRef                string                 `json:"tokenRef,omitempty"`
	Outcome                 contract.CallOutcome   `json:"outcome"`
	ErrorCode               *string                `json:"errorCode"`
	Refusal                 string                 `json:"refusal,omitempty"` // a Hub call with the code tool-error: why Fleet refused (refusalReason)
	Status                  int64                  `json:"status"`
	RetriedAfterStatus      *int64                 `json:"retriedAfterStatus,omitempty"`
	KeyFingerprint          *string                `json:"keyFingerprint"`
	Usage                   *contract.CallUsage    `json:"usage"`
	Billed                  bool                   `json:"billed,omitempty"` // the catalogue marks the tool as billed (fleet_free_call)
	DirectedBy              *string                `json:"directedBy"`
	StartedAt               int64                  `json:"startedAt"`
	Ms                      int64                  `json:"ms"`
	Transfer                *contract.CallTransfer `json:"transfer,omitempty"`
	Phase                   *contract.CallPhase    `json:"phase,omitempty"`
	Detail                  *string                `json:"detail,omitempty"`      // project access: what the call read (audit)
	GatewayLine             bool                   `json:"gatewayLine,omitempty"` // site_call, connection_call: the gateway's spool line was ingested
	UploadAccounted         bool                   `json:"uploadAccounted,omitempty"`
	TokenName               *string                `json:"tokenName,omitempty"`
	PipelineRunID           *string                `json:"pipelineRunId,omitempty"`
	HubTaskID               *string                `json:"hubTaskId,omitempty"`
	Asked                   string                 `json:"asked,omitempty"` // a failed Hub call: the code it asked for (hubAskedCode)
	AgentConnectionID       *string                `json:"agentConnectionId,omitempty"`
	McpSessionID            *string                `json:"mcpSessionId,omitempty"`
	ClientClaim             *string                `json:"clientClaim,omitempty"`
	Subagent                *string                `json:"subagent,omitempty"`
	DirectorAccessRevokedAt json.RawMessage        `json:"directorAccessRevokedAt,omitempty"`
}

type storedCallDecision struct {
	obs.Decision
	ObservedAt int64  `json:"observedAt,omitempty"`
	TraceID    string `json:"traceId,omitempty"`
}

func gatewayDecision(l contract.CallLine) *storedCallDecision {
	if l.DecisionVersion == nil || *l.DecisionVersion != obs.DecisionVersion {
		return nil
	}
	d := &storedCallDecision{Decision: l.ServiceDecision()}
	if l.StartedAt > 0 {
		d.ObservedAt = l.StartedAt + max(l.Ms, 0)
	}
	return d
}

// callExecution: a call row as insertExecution (store.go) takes it.
type callExecution struct {
	ID                string   `json:"id"`
	Kind              string   `json:"kind"`
	State             string   `json:"state"`
	ProjectID         *string  `json:"projectId"`
	ParentExecutionID *string  `json:"parentExecutionId"`
	ExperimentID      *string  `json:"experimentId"`
	TaskID            *string  `json:"taskId"`
	SessionID         *string  `json:"sessionId"`
	DirectedBy        *string  `json:"directedBy"`
	StartedAt         *int64   `json:"startedAt"`
	EndedAt           *int64   `json:"endedAt"`
	PipelineID        *string  `json:"pipelineId"`
	PipelineRevision  *int64   `json:"pipelineRevision"`
	StepID            *string  `json:"stepId"`
	ProfileID         *string  `json:"profileId"`
	ProfileRevision   *int64   `json:"profileRevision"`
	SystemActor       *string  `json:"systemActor"`
	Data              callData `json:"data"`
}

// An opaque attribution ID, separate from the token verifier.
func callTokenRef(tokenID string) string { return sha256hex([]byte(tokenID)) }

func connRecord(q *Request, l contract.CallLine) (bool, error) {
	if l.CallId == "" || l.TokenSha256 == nil || l.ExecutionId == nil {
		return false, nil
	}
	t, err := runTokenMaybe(q, "run-token:"+*l.TokenSha256)
	if err != nil || t == nil {
		return false, err
	}
	// Outside agent hub calls write their own single complete tool_run row (with projectId, agentConnectionId,
	// mcpSessionId and clientClaim) synchronously on /mcp; skip duplicate execution insertion here while keeping
	// key observation and token last-call bookkeeping. A connection_call shares its row with this line, for its usage.
	outside := strings.HasPrefix(deref(t.Personal), agentHubTokenPrefix)
	if outside {
		if err := tokenCallNote(q, t.ID, l); err != nil {
			return false, err
		}
		if shared, err := hubConnectionLine(q, l); err != nil {
			return false, err
		} else if !shared {
			return true, connObserveKey(q, l)
		}
	}
	// site_call is served only by the coordinator, to the agent hub and to Fleet runs. Its record and this line write one
	// execution, "call:<call id>", in either order: whichever comes first inserts it (here with the person and the run
	// from the line's detail); the coordinator's record then takes it over (insertHubToolRun), and a line after that
	// record adds its usage and key, once. A connection_call does the same.
	site := l.Tool == siteCallTool && deref(t.SystemActor) == "coordinator"
	id := "call:" + l.CallId
	state := "failed"
	if l.Outcome == contract.CallOutcomeOk {
		state = "succeeded"
	}
	billed, err := billedCall(q, l.Connection, l.Tool)
	if err != nil {
		return false, err
	}
	data := callData{Tool: l.Tool, Connection: l.Connection, Outcome: l.Outcome, ErrorCode: l.ErrorCode, CallFailureClasses: l.CallFailureClasses, SQLState: l.SqlState, Status: l.Status, RetriedAfterStatus: l.RetriedAfterStatus,
		KeyFingerprint: l.KeyFingerprint, Usage: l.Usage, Billed: billed, DirectedBy: t.DirectedBy, StartedAt: l.StartedAt, Ms: l.Ms, Transfer: l.Transfer,
		Phase: l.Phase, MeshyV2Read: isTrue(l.MeshyV2Read), TokenName: t.Personal, PipelineRunID: t.PipelineRunID, Detail: l.Detail}
	data.TokenRef = callTokenRef(t.ID)
	// A director can read their existing projectless history. Unbound decisions
	// are retained in the service's spool and trace instead.
	if deref(t.ProjectID) != "" {
		if l.Phase != nil && *l.Phase == contract.CallPhaseStarted {
			data.GatewayStartedDecision = gatewayDecision(l)
		} else {
			data.GatewayDecision = gatewayDecision(l)
		}
	} else if site || outside {
		// A later Hub merge can classify the existing spool fields once it proves the project.
		data.GatewayDecisionVersion = l.DecisionVersion
	}
	if outside {
		data.HubTool, data.Detail, data.GatewayLine = hubConnectionCall, new("tool: "+l.Tool), true
	}
	if l.Outcome != contract.CallOutcomeOk {
		data.ErrorClass = contract.RecordedCallErrorClass(deref(l.ErrorCode), l.CallFailureClasses)
	}
	if l.Phase != nil && *l.Phase == contract.CallPhaseCompleted && isUpload(l) {
		data.UploadAccounted = true
	}
	parent := t.ExecutionID
	if t.Personal != nil {
		parent = nil
	}
	if site {
		if run := siteLineRun(l); run != "" {
			parent = &run
		}
	}
	var pr db.ConnCallParentRow
	var hasParent bool
	if pid := deref(parent); pid != "" {
		var err error
		pr, err = q.db().ConnCallParent(q.ctx(), pid)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		hasParent = err == nil
	}
	var startedAt, endedAt *int64
	if l.StartedAt > 0 {
		start, end := l.StartedAt, l.StartedAt+max(l.Ms, 0)
		startedAt, endedAt = &start, &end
	}
	director := firstString(deref(t.DirectedBy), deref(pr.DirectedBy))
	if site {
		director = siteLineActor(l)
		data.DirectedBy, data.GatewayLine = &director, true
	}
	if deref(t.ProjectID) == "" && pr.SessionID == nil {
		if !isNull(t.DirectorAccessRevokedAt) {
			data.DirectorAccessRevokedAt = t.DirectorAccessRevokedAt
		} else if director != "" {
			active, err := q.db().ConnPersonExists(q.ctx(), director)
			if err != nil {
				return false, err
			}
			if !active {
				data.DirectorAccessRevokedAt = jsonBytes(nowMs())
			}
		}
	}
	var directedBy *string
	if director != "" {
		directedBy = &director
	}
	if deref(t.SystemActor) != "" && !hasParent && director == "" && t.Personal == nil && t.ExperimentID == nil &&
		t.PipelineRunID == nil && l.UsageKey == nil && startedAt != nil &&
		time.UnixMilli(*startedAt).Before(time.Now().UTC().Truncate(24*time.Hour).Add(48*time.Hour)) && l.Connection != "" && l.Outcome == contract.CallOutcomeOk &&
		l.Transfer == nil && l.Phase == nil && l.Usage == nil && !billed && l.Tokens == nil && l.Disabled == nil && l.KeyProblem == nil {
		recorded, err := recordSystemToolCall(q, db.ToolCallTelemetryInsertParams{
			ID: id, ProjectID: t.ProjectID, SystemActor: *t.SystemActor, ParentExecutionID: parent,
			StartedAt: time.UnixMilli(*startedAt), EndedAt: time.UnixMilli(*endedAt),
			WallMs: max(l.Ms, 0), Payload: jsonBytes(data),
		}, l.Connection, l.Tool)
		if err != nil || !recorded {
			return recorded, err
		}
		return true, connObserveKey(q, l)
	}
	inserted, err := insertExecution(q, callExecution{ID: id, Kind: "tool_run", State: state, ProjectID: t.ProjectID, ParentExecutionID: parent,
		ExperimentID: t.ExperimentID, TaskID: pr.TaskID, SessionID: pr.SessionID, DirectedBy: directedBy, StartedAt: startedAt, EndedAt: endedAt,
		PipelineID: pr.PipelineID, PipelineRevision: pr.PipelineRevision, StepID: pr.StepID, ProfileID: pr.ProfileID, ProfileRevision: pr.ProfileRevision,
		SystemActor: t.SystemActor, Data: data}, goesOnWith(deref(parent), fleetToolCall))
	if err == nil && !inserted && (site || outside) {
		// The hub's record came first: this line's usage and key are accounted once, when it marks that record.
		outcome, _ := siteOutcomeSplit(data)
		n, err := executionHubCallGatewayLine(q, db.HubCallGatewayLineParams{Outcome: outcome, State: db.ExecutionState(state), ID: id,
			Line: jsonBytes(struct {
				KeyFingerprint  *string             `json:"keyFingerprint"`
				Usage           *contract.CallUsage `json:"usage"`
				Billed          bool                `json:"billed,omitempty"`
				GatewayDecision *storedCallDecision `json:"gatewayDecision,omitempty"`
				MeshyV2Read     bool                `json:"meshyV2Read,omitempty"`
			}{l.KeyFingerprint, l.Usage, billed, gatewayDecision(l), isTrue(l.MeshyV2Read)})})
		if err != nil || n == 0 {
			return true, err
		}
		if site {
			if err := siteCallSettle(q, id); err != nil {
				return true, err
			}
		}
		return true, connAccount(q, id, l)
	}
	if err != nil || !inserted {
		return false, err
	}
	if l.Outcome != contract.CallOutcomeOk {
		if err := q.db().ConnCallProblem(q.ctx(), db.ConnCallProblemParams{ID: id, Problem: problemOf(string(l.Outcome), deref(l.ErrorCode))}); err != nil {
			return false, err
		}
		if l.Phase == nil || *l.Phase != contract.CallPhaseStarted {
			if parent != nil && data.ErrorClass != contract.CallUnknown {
				if _, err := q.db().RunAttributeGatewayFailure(q.ctx(), *parent); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return false, err
				}
			}
			if !outside { // the hub's record names the project of the failure
				if err := ingestCallGap(q, id, parent, t.ProjectID, startedAt, l); err != nil {
					return false, err
				}
			}
		}
	}
	if err := connAccount(q, id, l); err != nil {
		return false, err
	}
	if parent != nil && *parent != "" {
		if err := reconcilePipelinePaidCapForStep(q, *parent); err != nil {
			return false, err
		}
	}
	if t.Personal != nil && !outside {
		if err := tokenCallNote(q, t.ID, l); err != nil {
			return false, err
		}
	}
	return true, nil
}

// hubConnectionLine: l is a connection_call of an outside agent, which shares its row with this line. A file's lines stay
// apart: a transfer writes two and has no usage.
func hubConnectionLine(q *Request, l contract.CallLine) (bool, error) {
	c, err := unscoped(q, func() (*apiConnection, error) { return apiConnectionMaybe(q, "connection:"+l.Connection) })
	if err != nil || c == nil || !hubConnectionProvider(c.Provider) {
		return false, err
	}
	return gatewayProviders[c.Provider].Tools[l.Tool].File == nil, nil
}

// siteCallSettle: once a site_call's records merged, its detail's status and the access table's last-call outcome show
// the call's final result; the outcome changes only while this call (id "call:<call id>") is the person's last.
func siteCallSettle(q *Request, id string) error {
	row, err := q.db().HubSiteCallSettle(q.ctx(), id)
	if err != nil {
		return err
	}
	grant, _, _ := strings.Cut(strings.TrimPrefix(row.Detail, "grant: "), ";")
	if !strings.HasPrefix(row.Detail, "grant: ") || row.Person == "" {
		return nil
	}
	return q.db().AccessGrantCallSettle(q.ctx(), db.AccessGrantCallSettleParams{Outcome: row.State, GrantID: grant, Person: row.Person,
		CallID: strings.TrimPrefix(id, "call:")})
}

// siteOutcomeSplit: a site_call or connection_call record's outcome fields (outcome, status, error code and classes) and
// the rest, so the shared row takes a known outcome from whichever record has it (HubCallMerge, HubCallGatewayLine).
func siteOutcomeSplit(data callData) (outcome, rest []byte) {
	all := map[string]json.RawMessage{}
	_ = json.Unmarshal(jsonBytes(data), &all)
	picked := map[string]json.RawMessage{}
	for _, k := range []string{"outcome", "status", "errorCode", "errorClass", "callFailureClasses"} {
		if v, ok := all[k]; ok {
			picked[k] = v
			delete(all, k)
		}
	}
	return jsonBytes(picked), jsonBytes(all)
}

// siteLineActor: the person a site_call spool line names (its detail ends "actor: <email>").
func siteLineActor(l contract.CallLine) string {
	d := deref(l.Detail)
	if i := strings.LastIndex(d, "actor: "); i >= 0 {
		return d[i+len("actor: "):]
	}
	return ""
}

// siteLineRun: the Fleet run a site_call spool line names before its person ("run: <execution>; actor: <email>").
func siteLineRun(l contract.CallLine) string {
	d, _, ok := strings.Cut(deref(l.Detail), "; actor: ")
	i := strings.LastIndex(d, "; run: ")
	if !ok || i < 0 {
		return ""
	}
	return d[i+len("; run: "):]
}

// connAccount applies provider usage and key consequences after a call or upload completion is recorded.
func connAccount(q *Request, id string, l contract.CallLine) error {
	if isTrue(l.MeshyV2Read) {
		return nil
	}
	charged := id
	if l.UsageKey != nil {
		// A job is charged once, on the call that started it, whoever read its end: a run, an outside agent, a pipeline step or
		// Fleet itself (jobsRead). A job that Fleet did not start is charged on the first read with an amount.
		// Concurrent ingests of two reads of one job serialize on the key.
		if err := acquireTxLock(q, "usageKey:"+*l.UsageKey); err != nil {
			return err
		}
		job, err := q.db().ConnJobCall(q.ctx(), db.ConnJobCallParams{UsageKey: *l.UsageKey, ID: id})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		switch {
		case err != nil:
			if err := q.db().ConnSetUsageKey(q.ctx(), db.ConnSetUsageKeyParams{UsageKey: *l.UsageKey, ID: id}); err != nil {
				return err
			}
		case job.Charged:
			charged = ""
		default:
			charged = job.ID
		}
	}
	var cost any
	if u := l.Usage; u != nil {
		// The cost names its amount under its unit as well (a JSON object keyed by the provider's unit).
		cost = map[string]json.RawMessage{"unit": jsonBytes(u.Unit), u.Unit: jsonBytes(u.Amount), "amount": jsonBytes(u.Amount), "connection": jsonBytes(l.Connection)}
	}
	split := func(id string) error { // the model and its tokens stand where the amount stands, so a job is priced once
		tk := l.Tokens
		if tk == nil || deref(l.Model) == "" {
			return nil
		}
		var kinds json.RawMessage
		if len(tk.Kinds) > 0 {
			kinds = jsonBytes(tk.Kinds)
		}
		return q.db().ConnTokensWrite(q.ctx(), db.ConnTokensWriteParams{ID: id, Input: tk.Input, Output: tk.Output,
			CacheRead: tk.CacheRead, CacheWrite: tk.CacheWrite, Reasoning: tk.Reasoning, Kinds: kinds, Model: *l.Model})
	}
	if charged != id {
		if cost != nil && charged != "" {
			if err := errors.Join(writeConnectionCost(q, charged, cost), split(charged)); err != nil {
				return err
			}
		}
		cost = nil
	}
	if err := writeConnectionCost(q, id, cost); err != nil {
		return err
	}
	if charged == id {
		if err := split(id); err != nil {
			return err
		}
	}
	return connObserveKey(q, l)
}

func activeKeyProblemCause(fp string) string { return "key:" + fp + ":problem" }

func connObserveKey(q *Request, l contract.CallLine) error {
	if isTrue(l.MeshyV2Read) {
		return nil
	}
	at := l.StartedAt
	if l.ProviderAttemptAt != nil {
		at = *l.ProviderAttemptAt
	}
	if d := l.Disabled; d != nil && d.Key != "" {
		if err := connDisable(q, d.Key, d.Status, at); err != nil {
			return err
		}
	}
	if p := l.KeyProblem; p != nil && p.Key != "" {
		k, err := connKeyForUpdate(q, "key:"+p.Key)
		if err != nil || k == nil || k.State != "active" {
			return err
		}
		if at == 0 {
			at = nowMs()
		}
		if k.EnabledAt != nil && int64(*k.EnabledAt) >= at || k.Problem != nil && k.Problem.At > at {
			return nil
		}
		msg := p.Message
		if len(msg) > 500 {
			msg = msg[:500]
		}
		k.Problem = &keyProblem{Status: p.Status, Message: msg, At: at}
		if err := connKeyPut(q, *k); err != nil {
			return err
		}
		text := fmt.Sprintf("Active API key for %s reported a provider problem (HTTP %d).", l.Connection, p.Status)
		if deref(k.Kind) == githubapp.Kind {
			text = fmt.Sprintf("GitHub App key for %s: %s", l.Connection, msg)
		}
		return problemRaise(q, "connection-key", Problem{
			Cause: activeKeyProblemCause(p.Key), Severity: contract.ProblemSeverityNormal, ProjectID: deref(k.ProjectID),
			Text:        text,
			RefreshText: true, Data: map[string]string{"connection": l.Connection, "keyId": k.ID},
		})
	}
	if fp := deref(l.KeyFingerprint); l.Outcome == contract.CallOutcomeOk && fp != "" && at > 0 {
		k, err := connKeyForUpdate(q, "key:"+fp)
		if err != nil || k == nil || k.Problem == nil || k.Problem.At >= at {
			return err
		}
		k.Problem = nil
		if err := connKeyPut(q, *k); err != nil {
			return err
		}
		return problemClose(q, activeKeyProblemCause(fp))
	}
	return nil
}

func isUpload(l contract.CallLine) bool {
	return l.Transfer != nil && l.Transfer.Direction == contract.CallTransferDirectionUpload
}

// transferPatch: what a transfer's completed line writes over its started row's data; an upload also writes its key,
// usage (null when the line has none) and that it is accounted.
type transferPatch struct {
	GatewayDecision *storedCallDecision    `json:"gatewayDecision"`
	Outcome         contract.CallOutcome   `json:"outcome"`
	Status          int64                  `json:"status"`
	ErrorCode       *string                `json:"errorCode"`
	ErrorClass      contract.CallClass     `json:"errorClass"`
	Ms              int64                  `json:"ms"`
	Phase           contract.CallPhase     `json:"phase"`
	Transfer        *contract.CallTransfer `json:"transfer,omitempty"`
	KeyFingerprint  json.RawMessage        `json:"keyFingerprint,omitempty"`
	Usage           json.RawMessage        `json:"usage,omitempty"`
	UploadAccounted bool                   `json:"uploadAccounted,omitempty"`
}

// connComplete applies a file transfer's completed line (§9) to its started row. A repeated pass leaves the
// completed row unchanged. If the started line was lost, the completed line is recorded alone.
func connComplete(q *Request, l contract.CallLine) (recorded bool, err error) {
	id := "call:" + l.CallId
	p := problemOf(string(l.Outcome), deref(l.ErrorCode))
	state, problem := "failed", &p
	if l.Outcome == contract.CallOutcomeOk {
		state, problem = "succeeded", nil
	}
	ms := max(l.Ms, 0)
	patch := transferPatch{GatewayDecision: gatewayDecision(l), Outcome: l.Outcome, Status: l.Status, ErrorCode: l.ErrorCode, Ms: ms, Phase: contract.CallPhaseCompleted, Transfer: l.Transfer}
	if l.Outcome != contract.CallOutcomeOk {
		patch.ErrorClass = contract.RecordedCallErrorClass(deref(l.ErrorCode), l.CallFailureClasses)
	}
	upload := isUpload(l)
	if upload {
		patch.KeyFingerprint, patch.Usage, patch.UploadAccounted = jsonBytes(l.KeyFingerprint), jsonBytes(l.Usage), true
	}
	n, err := q.db().ConnTransferComplete(q.ctx(), db.ConnTransferCompleteParams{ID: id, Ms: ms, Problem: problem, Patch: jsonBytes(patch), Upload: upload})
	if err != nil {
		return false, err
	}
	if n == 1 {
		if _, err := executionTransition(q, id, executionEvent{To: state, KeepEnd: true, Correct: true}); err != nil {
			return false, err
		}
		if l.Outcome != contract.CallOutcomeOk {
			source, err := q.db().ConnToolLineage(q.ctx(), id)
			if err != nil {
				return false, err
			}
			var start *int64
			if source.StartedAt != nil {
				start = ptr(source.StartedAt.UnixMilli())
			}
			if source.ParentExecutionID != nil && patch.ErrorClass != contract.CallUnknown {
				if _, err := q.db().RunAttributeGatewayFailure(q.ctx(), *source.ParentExecutionID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return false, err
				}
			}
			if err := ingestCallGap(q, id, source.ParentExecutionID, source.ProjectID, start, l); err != nil {
				return false, err
			}
		}
		if upload {
			// A file upload has no usageOnce. Its usage and key effects are known only after the POST.
			if err := connAccount(q, id, l); err != nil {
				return false, err
			}
		} else if err := connObserveKey(q, l); err != nil {
			return false, err
		}
		if err := q.db().ConnTransferTotals(q.ctx(), db.ConnTransferTotalsParams{ID: id, Ms: ms}); err != nil {
			return false, err
		}
		publish(q)
		return true, nil
	}
	if exists, err := q.db().ConnExecutionExists(q.ctx(), id); err != nil || exists {
		return exists, err
	}
	ok, err := connRecord(q, l)
	if ok {
		publish(q)
	}
	return ok, err
}

func connDisable(q *Request, fp string, status, attemptedAt int64) error {
	k, err := connKeyForUpdate(q, "key:"+fp)
	if err != nil || k == nil || k.State == "retired" || k.State == "disabled" {
		return err
	}
	if k.EnabledAt != nil && attemptedAt > 0 && int64(*k.EnabledAt) > attemptedAt {
		return nil
	}
	st := fmt.Sprint(status)
	reason, now := "provider answered HTTP "+st, nowMs()
	k.State, k.DisabledReason, k.DisabledAt, k.Problem = "disabled", &reason, &now, nil
	if err := connKeyPut(q, *k); err != nil {
		return err
	}
	if err := problemClose(q, activeKeyProblemCause(fp)); err != nil {
		return err
	}
	publish(q)
	return problemRaise(q, "", Problem{Cause: "key:" + fp + ":disabled",
		Text: fmt.Sprintf("API key %s of %v was refused by the provider (HTTP %s) and is disabled. Re-enable it on the API keys screen once it works again, or retire it.", fp, k.ConnectionID, st)})
}
