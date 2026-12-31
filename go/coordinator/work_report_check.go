package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	workReportCheckUnit     = "work-report"
	workReportOtherEvidence = "The scoped work-report read is recorded. The remaining live-check evidence still requires qualification."
)

// workReportCheckRead is staged inside the authorized report snapshot. The host route saves it only after that read succeeds.
type workReportCheckRead struct {
	check        telemetryCheck
	from, to, at time.Time
	reason       string
}

func isWorkReportCheck(check *deliveryCheckSession) bool {
	return check != nil && slices.Contains(check.Reads, workReportOperation)
}

// workReportCheckOp allows only the named report and the run's own completion on this host route.
func workReportCheckOp(check *deliveryCheckSession, name string) bool {
	return !isWorkReportCheck(check) || contract.WorkReportCheckTool(name)
}

// restrictWorkReportStart removes inherited runtime tools from the payload without changing task placement or stored grants.
func restrictWorkReportStart(p *contract.StartPayload) error {
	for _, key := range []string{"connections", "mcpServers", "skills"} {
		delete(p.AgentConfig, key)
	}
	delete(p.Project, "agentSiteAccess")
	if raw := p.Project["execution"]; jsonGiven(raw) {
		execution := recOf(raw)
		delete(execution, "environment")
		delete(execution, "forge")
		if tools := jsonStrings(execution["tools"]); slices.Contains(tools, "browser") {
			execution["tools"] = jsonBytes(slices.DeleteFunc(tools, func(tool string) bool { return tool == "browser" }))
		}
		p.Project["execution"] = jsonBytes(execution)
	}
	p.FleetOperations = slices.DeleteFunc(p.FleetOperations, func(raw json.RawMessage) bool {
		return agentView[agentOperation](raw).Name != workReportOperation
	})
	if len(p.FleetOperations) != 1 {
		return fail(403, "The work-report check needs its authorized report operation")
	}
	p.Skills, p.GitNetwork = nil, nil
	// An omitted route leaves native Codex web search to its defaults. With no connections, this route disables web.
	p.WebRoute = ptr("connections")
	p.Setup = ptr("skip")
	return nil
}

func authorizedWorkReportCheck(q *Request, executionID string) (telemetryCheck, error) {
	var none telemetryCheck
	e, err := getExecution(q, executionID)
	if err != nil {
		return none, err
	}
	s, err := sessionMaybe(q, e.SessionID)
	if err != nil {
		return none, err
	}
	if s == nil || s.Access != "read" || s.Branch == nil || *s.Branch || s.ArchivedAt != nil || e.terminal() ||
		q.person == nil || q.person.Email != s.DirectedBy || !mayAccessProjectID(q.person, s.ProjectID) {
		return none, fail(403, "The active read-only delivery check and its current director are required")
	}
	check := deliveryCheckOf(s.rest)
	if check == nil || len(check.Reads) != 1 || check.Reads[0] != workReportOperation {
		return none, fail(403, "This delivery check was not admitted with the work report")
	}
	if _, refusal := deliveryCheckOperations(e.AgentConfig, q.person, check.Reads); refusal != "" {
		return none, fail(403, refusal)
	}
	link, err := q.db().AgentExecutionLink(q.ctx(), executionID)
	if err != nil {
		return none, err
	}
	if s.TaskID == "" || s.ProjectID == "" || deref(link.TaskID) != s.TaskID || deref(link.ProjectID) != s.ProjectID {
		return none, fail(403, "The work-report run and conversation do not belong to the same task and project")
	}
	attempts, err := q.db().TaskDeliveryVerificationAttempts(q.ctx(), check.Key)
	if err != nil {
		return none, err
	}
	if len(attempts) == 0 {
		return none, fail(409, "This execution has no admission for that delivery check")
	}
	last := attempts[len(attempts)-1]
	if last.ExecutionID != executionID || last.TaskID != s.TaskID || deref(last.ProjectID) != s.ProjectID {
		return none, fail(409, "This execution is not the current work-report check for the task")
	}
	t, err := taskLoad(q, s.TaskID)
	if err != nil {
		return none, err
	}
	if deref(t.ProjectID) != s.ProjectID || designImpactOf(t.CompletionRequirements) != "nonvisual" || minorUITask(t) {
		return none, fail(403, "The work-report check requires its own nonvisual task")
	}
	if firstString(deref(t.DirectedBy), s.DirectedBy) != s.DirectedBy {
		return none, fail(403, "The work-report check no longer belongs to the current task director")
	}
	subject, err := liveCheckSubjectFor(q, t)
	if err != nil {
		return none, err
	}
	if subject.key == "" || subject.checkKey != check.Key || subject.installedAt.IsZero() {
		return none, fail(409, "The admitted work-report check no longer matches the installed delivery")
	}
	return telemetryCheck{execution: executionID, project: s.ProjectID, task: s.TaskID, key: check.Key, director: s.DirectedBy, subject: subject}, nil
}

// saveWorkReportCheckRead uses the same bounded observation store as other delivery reads. The sample and raw request are omitted.
func saveWorkReportCheckRead(q *Request, read workReportCheckRead) (string, error) {
	var id string
	err := q.app.store.Write(q.ctx(), q, []string{"execution:" + read.check.execution}, func(q *Request) error {
		if err := refreshRequestAccess(q); err != nil {
			return err
		}
		current, err := authorizedWorkReportCheck(q, read.check.execution)
		if err != nil {
			return err
		}
		if current.project != read.check.project || current.task != read.check.task || current.key != read.check.key ||
			current.director != read.check.director || current.subject.key != read.check.subject.key ||
			!current.subject.installedAt.Equal(read.check.subject.installedAt) {
			return fail(409, "The work-report check changed between the read and its receipt")
		}
		n, err := q.db().TelemetryCheckReadCount(q.ctx(), current.execution)
		if err != nil {
			return err
		}
		if n >= telemetrySampleReads {
			return fail(409, "This run already saved the maximum number of delivery observations")
		}
		id = newID()
		stamp := func(t time.Time) *string { return ptr(t.UTC().Format(time.RFC3339Nano)) }
		pr := current.subject.delivery
		facts := telemetryMeasurementFacts{
			TelemetryMeasurement: contract.TelemetryMeasurement{
				Operation: workReportOperation, Unit: workReportCheckUnit, Count: 1, Complete: read.reason == "", Reason: optStr(read.reason),
				From: stamp(read.from), To: stamp(read.to), ObservedAt: stamp(read.at), CheckKey: &current.key,
				Release: optStr(pr.Release), HeadSha: optStr(pr.HeadSHA), MergeSha: optStr(pr.MergeSHA), InstalledAt: stamp(current.subject.installedAt),
			},
			Director: current.director, InstallationBinding: current.subject.key,
		}
		return q.db().TelemetryCheckReadInsert(q.ctx(), db.TelemetryCheckReadInsertParams{
			ID: id, ExecutionID: current.execution, ProjectID: current.project, TaskID: current.task, CheckKey: current.key,
			ObservedAt: read.at, Facts: jsonBytes(facts),
		})
	})
	return id, err
}

type workReportClaim struct {
	id       string
	from, to time.Time
}

func workReportClaimOf(summary string) (workReportClaim, bool) {
	var claim workReportClaim
	for _, line := range strings.Split(summary, "\n") {
		text, ok := strings.CutPrefix(strings.TrimSpace(line), "Work report receipt:")
		if !ok {
			continue
		}
		fields := strings.Fields(text)
		if claim.id != "" || len(fields) != 3 || !idOK(fields[0]) {
			return workReportClaim{}, false
		}
		var err error
		claim.id = fields[0]
		if claim.from, err = time.Parse(time.RFC3339Nano, fields[1]); err != nil {
			return workReportClaim{}, false
		}
		if claim.to, err = time.Parse(time.RFC3339Nano, fields[2]); err != nil || !claim.from.Before(claim.to) {
			return workReportClaim{}, false
		}
	}
	return claim, claim.id != ""
}

func workReportReceiptMismatch(row db.TelemetryCheckRead, facts telemetryMeasurementFacts, check telemetryCheck, claim workReportClaim) string {
	subject := check.subject
	pr := subject.delivery
	readTime, _ := time.Parse(time.RFC3339Nano, deref(facts.ObservedAt))
	installedAt, _ := time.Parse(time.RFC3339Nano, deref(facts.InstalledAt))
	from, _ := time.Parse(time.RFC3339Nano, deref(facts.From))
	to, _ := time.Parse(time.RFC3339Nano, deref(facts.To))
	switch {
	case row.ID != claim.id || row.ExecutionID != check.execution || row.TaskID != check.task || row.ProjectID != check.project ||
		facts.Director != check.director || subject.taskID != check.task || subject.projectID != check.project:
		return "The receipt belongs to another run, task, project or director."
	case facts.Operation != workReportOperation || facts.Unit != workReportCheckUnit || !facts.Complete || facts.Count != 1 || row.Sample != nil || facts.Reason != nil || jsonGiven(facts.Request) || facts.Replay != nil:
		return "The receipt is not an available, complete work-report read."
	case subject.key == "" || row.CheckKey != check.key || deref(facts.CheckKey) != check.key || subject.checkKey != check.key:
		return "The receipt belongs to another check key."
	case facts.InstallationBinding != subject.key || subject.installedAt.IsZero() || !installedAt.Equal(subject.installedAt) ||
		deref(facts.Release) != pr.Release || deref(facts.HeadSha) != pr.HeadSHA || deref(facts.MergeSha) != pr.MergeSHA:
		return "The receipt belongs to another installation."
	case readTime.IsZero() || !row.ObservedAt.Equal(readTime) || readTime.Before(installedAt) || readTime.After(subject.now):
		return "The receipt's observation time is not valid for this installation."
	case from.IsZero() || to.IsZero() || !from.Before(to) || to.After(readTime) || !from.Equal(claim.from) || !to.Equal(claim.to):
		return "The receipt does not match the claimed closed report window."
	}
	return ""
}

func workReportReceiptRefusal(q *Request, executionID, key, summary string) (string, error) {
	claim, ok := workReportClaimOf(summary)
	if !ok {
		return "Name one saved read as Work report receipt: <id> <from UTC> <to UTC>.", nil
	}
	check, err := authorizedWorkReportCheck(q, executionID)
	if err != nil {
		var refusal *HTTPError
		if errors.As(err, &refusal) && refusal.Code < 500 {
			return refusal.Msg, nil
		}
		return "", err
	}
	if check.key != key {
		return "The current verification key does not match this work-report check.", nil
	}
	row, err := q.db().TelemetryCheckRead(q.ctx(), claim.id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "The work-report receipt does not exist in this check's project.", nil
	}
	if err != nil {
		return "", err
	}
	var facts telemetryMeasurementFacts
	if err := json.Unmarshal(row.Facts, &facts); err != nil {
		return "", err
	}
	return workReportReceiptMismatch(row, facts, check, claim), nil
}
