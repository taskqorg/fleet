package main

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/obs"
)

func init() { op("atlas_view", atlasView) }

// Legacy callers and formation recording retain the short window.
const atlasWindow = 15 * time.Minute
const atlasDay = 24 * time.Hour
const atlasSpanRows = 2000
const atlasHistoryPages = 4

func atlasView(q *Request, r *contract.AtlasViewRequest) (contract.AtlasViewReply, error) {
	at := time.Now().UTC().Truncate(time.Millisecond)
	if r.Until != nil && (!valueOr(r.Day) || *r.Until > at.UnixMilli()) {
		return contract.AtlasViewReply{}, fail(400, "Until requires a day ending in the past")
	}
	if r.Until != nil {
		at = time.UnixMilli(*r.Until).UTC()
	}
	if r.Since != nil && (!valueOr(r.Day) || *r.Since >= at.UnixMilli()) {
		return contract.AtlasViewReply{}, fail(400, "Since requires a day window starting before its end")
	}
	out := contract.AtlasViewReply{At: float64(at.UnixMilli()), Facts: []contract.AtlasFact{}, Sources: []contract.AtlasSourceRead{}}
	if isViewer(q.person) {
		return out, fail(403, "Atlas requires operator access")
	}
	if slices.Contains(r.ProjectIds, "") || slices.Contains(r.ExcludeProjectIds, "") {
		return out, fail(400, "Use '-' for work outside projects")
	}

	labels := atlasLabels{}
	observeAtlas(q, r, at, labels, &out)
	if err := q.app.store.Read(q.ctx(), q, func(read *Request) error {
		return atlasLinks(read, labels, out.Facts)
	}); err != nil {
		return out, err
	}
	return out, nil
}

func atlasStart(r *contract.AtlasViewRequest, at time.Time) time.Time {
	if valueOr(r.Day) {
		start := at.Add(-atlasDay)
		if r.Since != nil {
			if since := time.UnixMilli(*r.Since).UTC(); since.After(start) {
				return since
			}
		}
		return start
	}
	return at.Add(-atlasWindow)
}

func observeAtlas(q *Request, r *contract.AtlasViewRequest, at time.Time, labels atlasLabels, out *contract.AtlasViewReply) {
	var history []contract.AtlasFact
	state := "unavailable"
	if err := q.app.store.Read(q.ctx(), q, func(read *Request) error {
		history, state = atlasHistory(read, r, at, labels)
		return nil
	}); err != nil {
		history, state = nil, "unavailable"
	}
	addAtlasSource(out, contract.AtlasSourceHistory, history, state)
	for _, source := range []contract.AtlasSource{contract.AtlasSourceTools, contract.AtlasSourceCoordinator} {
		facts, state := atlasSpans(q, r, at, source, labels)
		addAtlasSource(out, source, facts, state)
	}
}

type atlasRunKey struct {
	id, project string
}

type atlasCohort struct {
	total, coordinator, commands int
}

func (c atlasCohort) formation() string {
	switch {
	case c.total >= 6 && 4*c.coordinator >= c.total:
		return "hive"
	case c.total < 8:
		return ""
	case 100*c.commands > 45*c.total:
		return "fern"
	default:
		return "seed"
	}
}

// The view is read-only. The coordinator freezes the first mature complete
// cohort once so multiple clients, late spans and window expiry agree.
func recordAtlasFormations(ctx context.Context, app *App) error {
	observed := contract.AtlasViewReply{}
	observeAtlas(backgroundRequest(ctx, app, nil), &contract.AtlasViewRequest{}, time.Now().UTC().Truncate(time.Millisecond), atlasLabels{}, &observed)
	for _, source := range observed.Sources {
		if source.State != "complete" {
			return nil
		}
	}
	cohorts := map[atlasRunKey]atlasCohort{}
	for _, fact := range observed.Facts {
		if fact.RunId == nil {
			continue
		}
		key := atlasRunKey{*fact.RunId, deref(fact.ProjectId)}
		counts := cohorts[key]
		counts.total++
		if fact.Source == contract.AtlasSourceCoordinator {
			counts.coordinator++
		}
		if fact.Source == contract.AtlasSourceTools && strings.SplitN(deref(fact.Operation), "/", 2)[0] == "commandExecution" {
			counts.commands++
		}
		cohorts[key] = counts
	}
	ids := []string{}
	for key, counts := range cohorts {
		if counts.formation() != "" {
			ids = append(ids, key.id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	type observation struct {
		ID        string `json:"id"`
		Project   string `json:"project"`
		Formation string `json:"formation"`
	}
	pending := []observation{}
	locks := []string{}
	if err := app.store.Read(ctx, nil, func(q *Request) error {
		runs, err := q.db().AtlasExecutions(q.ctx(), ids)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.AtlasFormation != "" || run.Kind == "pipeline_run" || run.Kind == "pipeline_step" {
				continue
			}
			project := deref(run.ProjectID)
			if shape := cohorts[atlasRunKey{run.ID, project}].formation(); shape != "" {
				pending = append(pending, observation{run.ID, project, shape})
				locks = append(locks, "execution:"+run.ID)
			}
		}
		return nil
	}); err != nil || len(pending) == 0 {
		return err
	}
	raw, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	return app.store.Write(ctx, nil, locks, func(q *Request) error {
		return q.db().AtlasFreezeFormations(q.ctx(), raw)
	})
}

func atlasHistory(q *Request, r *contract.AtlasViewRequest, at time.Time, labels atlasLabels) ([]contract.AtlasFact, string) {
	filter := contract.HistoryViewRequest{
		ProjectIds: r.ProjectIds, ExcludeProjectIds: r.ExcludeProjectIds,
		Since: ptr(atlasStart(r, at).UnixMilli()), Until: ptr(at.UnixMilli()),
		Limit: ptr(int64(historyMaxLimit)), EventTime: ptr(true),
	}
	facts := []contract.AtlasFact{}
	seen := map[int64]bool{}
	pageSize := historyMaxLimit
	if valueOr(r.Day) {
		pageSize = 1000
		filter.Limit = ptr(int64(pageSize))
	}
	for page := 0; valueOr(r.Day) || page < atlasHistoryPages; page++ {
		reply, err := historyViewLimit(q, &filter, pageSize)
		if err != nil {
			if len(facts) == 0 {
				return nil, "unavailable"
			}
			return facts, "partial"
		}
		for _, row := range reply.Entries {
			if seen[row.Seq] {
				continue
			}
			seen[row.Seq] = true
			fact := contract.AtlasFact{
				Id: "history:" + strconv.FormatInt(row.Seq, 10), Source: contract.AtlasSourceHistory,
				At: row.At, Kind: string(row.Kind), Verb: row.Verb, Outcome: atlasOutcome(string(row.Outcome), row.Verb),
				Actor: labels.label(deref(row.Actor)), Host: labels.label(deref(row.HostId)),
				ProjectId: row.ProjectId, TaskId: row.TaskId, SessionId: row.SessionId, ExperimentId: row.ExperimentId,
			}
			if value, ok := strings.CutPrefix(row.Subject, "execution:"); ok {
				fact.RunId = &value
			}
			if tool, ok := jsonText(row.Detail["tool"]); ok {
				fact.Operation = labels.label(tool)
			}
			if stamp, ok := jsonText(row.Detail["startedAt"]); ok {
				if started, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
					fact.Start = ptr(float64(started.UnixMicro()) / 1000)
				}
			}
			if reads, ok := jsonBool(row.Detail["reads"]); ok {
				fact.Read = &reads
			}
			if row.Kind == "task" && (row.Verb == "paused" || row.Verb == "cancelled") {
				if reason, ok := jsonText(row.Detail["reason"]); ok {
					fact.Reason = labels.label(reason)
				}
			}
			facts = append(facts, fact)
		}
		if reply.NextCursor == nil {
			return facts, "complete"
		}
		if filter.Before != nil && *filter.Before == *reply.NextCursor {
			return facts, "partial"
		}
		filter.Before = reply.NextCursor
	}
	return facts, "partial"
}

func atlasSpans(q *Request, r *contract.AtlasViewRequest, at time.Time, source contract.AtlasSource, labels atlasLabels) ([]contract.AtlasFact, string) {
	if spanStore == nil {
		return nil, "unavailable"
	}
	select {
	case telemetryQuerySlots <- struct{}{}:
		defer func() { <-telemetryQuerySlots }()
	default:
		return nil, "unavailable"
	}
	params := map[string]string{
		"from":  atlasStart(r, at).Format(obs.TimeFormat),
		"to":    at.Format(obs.TimeFormat),
		"limit": strconv.Itoa(atlasSpanRows + 1),
	}
	if valueOr(r.Day) {
		delete(params, "limit")
	}
	where := q.spanFilter(params)
	projectPredicate := "if(empty(ifNull(project_id, '')), '-', project_id)"
	if len(r.ProjectIds) > 0 {
		params["include"] = clickhouseStrings(r.ProjectIds)
		where += " AND " + projectPredicate + " IN {include:Array(String)}"
	}
	if len(r.ExcludeProjectIds) > 0 {
		params["exclude"] = clickhouseStrings(r.ExcludeProjectIds)
		where += " AND " + projectPredicate + " NOT IN {exclude:Array(String)}"
	}
	selector := "service = 'executor' AND name = 'tool' AND kind = 'check'"
	if source == contract.AtlasSourceCoordinator {
		selector = `service = 'coordinator' AND
			(name IN ('mcp.tool.dispatch', 'dispatch.command') OR
			 (kind = 'server' AND name != 'atlas_view' AND
				(notEmpty(ifNull(execution_id, '')) OR (outcome = 'refused' AND notEmpty(ifNull(project_id, ''))))))`
	}
	rows, err := readAtlasSpanRows(q, where, selector, params)
	if err != nil {
		return nil, "unavailable"
	}
	state := "complete"
	if !valueOr(r.Day) && len(rows) > atlasSpanRows {
		rows, state = rows[:atlasSpanRows], "partial"
	}
	facts := make([]contract.AtlasFact, 0, len(rows))
	for _, row := range rows {
		s := q.spanOf(&row)
		start, err := time.Parse(time.RFC3339Nano, s.Start)
		if err != nil || s.End == nil {
			state = "partial"
			continue
		}
		end, err := time.Parse(time.RFC3339Nano, *s.End)
		if err != nil {
			state = "partial"
			continue
		}
		outcome := string(s.Outcome)
		reason := ""
		if source == contract.AtlasSourceCoordinator && s.Attrs["fleet.decision.version"] == strconv.Itoa(obs.DecisionVersion) {
			outcome = s.Attrs["fleet.decision.outcome"]
			reason = s.Attrs["fleet.decision.reason"]
		}
		operation := firstString(s.Attrs["fleet.operation"], s.Attrs["fleet.mcp.tool"], s.Attrs["fleet.tool"])
		fact := contract.AtlasFact{
			Id: "span:" + s.TraceId + ":" + s.SpanId, Source: source, Kind: string(s.Kind),
			Verb: "finished", Outcome: atlasOutcome(outcome, ""),
			At: float64(end.UnixMicro()) / 1000, Start: ptr(float64(start.UnixMicro()) / 1000),
			DurationMs: &s.DurationMs, Operation: labels.label(operation), Route: labels.label(s.Name),
			Reason: labels.label(reason), Host: labels.label(deref(s.HostId)), Actor: atlasSpanActor(q, labels, row.Actor),
			ProjectId: s.ProjectId, TaskId: s.TaskId, RunId: s.ExecutionId,
			TraceId: &s.TraceId, SpanId: &s.SpanId, ParentSpanId: s.ParentSpanId,
		}
		if op, ok := contract.Operations[strings.TrimPrefix(operation, "fleet/")]; ok && op.Read {
			fact.Read = ptr(true)
		}
		if n, err := strconv.ParseInt(s.Attrs["http.response.status_code"], 10, 64); err == nil && n >= 100 && n <= 599 {
			fact.Status = &n
		}
		facts = append(facts, fact)
	}
	return facts, state
}

func atlasSpanActor(q *Request, labels atlasLabels, actor string) *string {
	if actor == "fleet" {
		return ptr("Fleet")
	}
	if actor != "" && q.peopleSnapshot().person(actor) != nil {
		return labels.label(whomOf(q, actor, ""))
	}
	return nil
}

func atlasOutcome(outcome, verb string) contract.AtlasOutcome {
	switch outcome {
	case "failed":
		return contract.AtlasOutcomeError
	case "stopped", "info":
		switch strings.TrimSuffix(verb, " before its start") {
		case "cancelled", "stopped":
			return contract.AtlasOutcomeCancelled
		case "paused":
			return contract.AtlasOutcomeWaiting
		default:
			return contract.AtlasOutcomeObserved
		}
	default:
		value := contract.AtlasOutcome(outcome)
		if value.Valid() {
			return value
		}
		return contract.AtlasOutcomeUnknown
	}
}

type atlasLabels map[string]*string

func (c atlasLabels) label(text string) *string {
	if text == "" {
		return nil
	}
	if cached, ok := c[text]; ok {
		return cached
	}
	redacted := ptr(contract.RedactSecrets(text))
	c[text] = redacted
	return redacted
}

func atlasLinks(q *Request, labels atlasLabels, facts []contract.AtlasFact) error {
	runIDs, taskIDs, labIDs, sessionIDs := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, fact := range facts {
		if fact.RunId != nil {
			runIDs[*fact.RunId] = true
		}
		if fact.TaskId != nil {
			taskIDs[*fact.TaskId] = true
		}
		if fact.ExperimentId != nil {
			labIDs[*fact.ExperimentId] = true
		}
		if fact.SessionId != nil {
			sessionIDs[*fact.SessionId] = true
		}
	}
	runs, err := q.db().AtlasExecutions(q.ctx(), slices.Collect(maps.Keys(runIDs)))
	if err != nil {
		return err
	}
	tasks, err := q.db().AtlasTaskCodes(q.ctx(), slices.Collect(maps.Keys(taskIDs)))
	if err != nil {
		return err
	}
	conversations, err := q.db().AtlasConversationCodes(q.ctx(), slices.Collect(maps.Keys(sessionIDs)))
	if err != nil {
		return err
	}
	sessionCodes := make(map[string]*string, len(conversations))
	for _, session := range conversations {
		sessionCodes[session.ID] = session.Code
	}
	labCodes := map[string]string{}
	lab := fullAccess(q.person) || hasRole(q.person, "architect")
	if lab && len(labIDs) > 0 {
		experiments, err := q.db().AtlasExperimentCodes(q.ctx(), slices.Collect(maps.Keys(labIDs)))
		if err != nil {
			return err
		}
		for _, experiment := range experiments {
			labCodes[experiment.ID] = deref(experiment.Code)
		}
	}
	taskCodes := make(map[string]struct{ code, project string }, len(tasks))
	for _, task := range tasks {
		taskCodes[task.ID] = struct{ code, project string }{deref(task.Code), deref(task.ProjectID)}
	}
	byID := make(map[string]int, len(runs))
	for i, run := range runs {
		byID[run.ID] = i
	}
	for i := range facts {
		f := &facts[i]
		if task := taskCodes[deref(f.TaskId)]; task.code != "" && task.project == deref(f.ProjectId) {
			f.TaskCode = &task.code
		} else {
			f.TaskId = nil
		}
		if code, ok := labCodes[deref(f.ExperimentId)]; ok {
			f.ExperimentCode = labels.label(code)
		} else {
			f.ExperimentId = nil
		}
		if code, ok := sessionCodes[deref(f.SessionId)]; ok {
			f.ConversationCode = code
		} else {
			f.SessionId = nil
		}
		index, exists := byID[deref(f.RunId)]
		if !exists || deref(runs[index].ProjectID) != deref(f.ProjectId) {
			f.RunId = nil
			continue
		}
		run := runs[index]
		f.Type, f.Harness = ptr(string(run.Kind)), run.Harness
		f.RunLabel = ptr("R" + strconv.FormatInt(run.Seq, 10))
		if f.Actor == nil && run.Harness != nil {
			f.Actor = labels.label(signatureOf(deref(run.Harness), *f.RunLabel, "").Text)
		}
		formation := run.AtlasFormation
		switch run.Kind {
		case "pipeline_run", "pipeline_step":
			formation = "branch"
		}
		if formation != "" {
			f.Formation = &formation
		}
		if f.SessionId == nil {
			f.SessionId, f.ConversationCode = run.SessionID, run.SessionCode
		}
		if f.ExperimentId == nil && lab && run.ExperimentID != "" {
			f.ExperimentId, f.ExperimentCode = labels.label(run.ExperimentID), labels.label(run.ExperimentCode)
		}
		f.PipelineRunId, f.PipelineStepId = labels.label(run.PipelineRunID), labels.label(run.PipelineStepID)
		f.PipelineId, f.PipelineStepKey = labels.label(run.PipelineID), labels.label(run.StepID)
	}
	return nil
}

func addAtlasSource(out *contract.AtlasViewReply, source contract.AtlasSource, facts []contract.AtlasFact, state string) {
	read := contract.AtlasSourceRead{Source: source, State: state}
	if state != "unavailable" {
		read.Count = ptr(int64(len(facts)))
		for _, fact := range facts {
			if read.LatestAt == nil || fact.At > *read.LatestAt {
				read.LatestAt = ptr(fact.At)
			}
		}
	}
	out.Sources = append(out.Sources, read)
	out.Facts = append(out.Facts, facts...)
}
