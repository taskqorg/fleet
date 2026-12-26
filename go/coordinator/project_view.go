package main

// Project view (project_view, docs/design-system/pages/projects.md, docs/designs/fleet-data-layer.md): one project's
// Overview in one read. Each block is the head of a facet: what waits for the person (open questions and Lab
// decisions), tasks in flight, the pipelines the project uses by job, the latest results and conversations, and
// delivery. Overview shares the facets’ scope and row projections, with limits on the rows it displays.

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("project_view", projectView)
}

const (
	projectViewQuestions     = 3
	projectViewTasks         = 5
	projectViewResults       = 3
	projectViewConversations = 3
	projectViewPMWindow      = 200
	projectViewLabDays       = 90
)

func projectView(q *Request, r *contract.ProjectViewRequest) (contract.ProjectViewReply, error) {
	return memoReads(q, func(q *Request) (contract.ProjectViewReply, error) {
		return readProjectView(q, r.ProjectId)
	})
}

func readProjectView(q *Request, id string) (contract.ProjectViewReply, error) {
	out := contract.ProjectViewReply{Waiting: []contract.QuestionRow{}, Decisions: []contract.ProjectDecision{}, InWork: []contract.TaskRow{},
		Pipelines: []contract.ProjectPipelineGroup{}, Results: []contract.ArtifactRow{}, Conversations: []contract.SessionRow{}, Delivery: []contract.DeliveryItem{}}
	if id == "" || id == "-" {
		return out, fail(400, "projectId: a project")
	}
	pc, err := projectContext(q, id)
	if err != nil {
		return out, err
	}
	setup, access, err := readProjectSetup(q, id, recOf(pc["settings"]))
	if err != nil {
		return out, err
	}
	out.Setup, out.SiteAccess = &setup, &access
	for k, dst := range map[string]**string{"description": &out.Description, "domain": &out.Domain} {
		if s, _ := jsonString(pc[k]); strings.TrimSpace(s) != "" {
			*dst = ptr(strings.TrimSpace(s))
		}
	}

	out.Waiting, out.WaitingTotal, err = projectWaiting(q, id)
	if err != nil {
		return out, err
	}

	board, err := labLeaderboard(q, &contract.LabLeaderboardRequest{ProjectId: &id, Days: ptr(int64(projectViewLabDays))})
	if err != nil {
		return out, err
	}
	exps, err := labExperimentsList(q, nil)
	if err != nil {
		return out, err
	}
	mine := []contract.LabExperimentRecord{}
	for _, x := range exps.Experiments {
		if x.ProjectId == id {
			mine = append(mine, x)
		}
	}
	for _, x := range mine {
		if x.State != "done" || x.Decision != nil && *x.Decision != "" && *x.Decision != "pending" {
			continue
		}
		d := contract.ProjectDecision{ExperimentId: x.Id, Goal: deref(x.Goal), At: x.CreatedAt, Choices: []contract.LabLeaderboardEntry{}}
		for _, e := range board.Entries {
			if e.LatestExperimentId == x.Id {
				d.Choices = append(d.Choices, e)
			}
		}
		if len(d.Choices) == 0 { // a later experiment re-ran every variant: there is nothing of this one to choose from
			continue
		}
		sort.SliceStable(d.Choices, func(i, j int) bool { return betterEntry(d.Choices[i], d.Choices[j]) })
		out.Decisions = append(out.Decisions, d)
	}

	tr := &contract.TaskPageRequest{Filter: &contract.TaskPageFilter{ProjectId: []string{id}, State: projectsRunningTasks()}, Limit: ptr(int64(projectViewTasks))}
	tasks, err := taskPage(q, tr, jsonBytes(tr.Filter)) // taskPage reads the filter from its text
	if err != nil {
		return out, err
	}
	out.InWork = append(out.InWork, tasks.Tasks...)
	for _, st := range tr.Filter.State { // counts are per state within the filter (counts-are-views)
		out.InWorkTotal += tasks.Counts[st]
	}

	if out.Pipelines, err = projectPipelines(q, id, board.Entries, mine); err != nil {
		return out, err
	}

	arts, err := opArtifactList(q, &contract.ArtifactListRequest{ProjectId: &id, Limit: ptr(int64(projectViewResults))})
	if err != nil {
		return out, err
	}
	out.Results = append(out.Results, arts.Artifacts...)
	for _, n := range arts.Counts {
		out.ResultsTotal += n
	}

	// Talk to PM uses the effective project role, including the shared default.
	pm := presetSettingsOf(withResolvedRoles(q, agentView[projectSettingsView](pc).Settings)).Roles["pm"]
	if pm == "" {
		pm = "pm"
	}
	if out.Conversations, out.ConversationsTotal, out.Pm, err = projectConversations(q, id, pm); err != nil {
		return out, err
	}

	allowed := map[string]bool{id: true}
	_, items, _, err := publishingItems(q, &contract.PublishingStatusRequest{}, allowed, nil)
	if err != nil {
		return out, err
	}
	for _, it := range items {
		if slices.Contains(projectsInFlight, it.Stage) {
			out.Delivery = append(out.Delivery, it)
		}
		if it.Merged != nil && (out.LastMergedAt == nil || *it.Merged > *out.LastMergedAt) {
			out.LastMergedAt = ptr(*it.Merged)
		}
	}
	out.Merged = homeMerged(allowed, time.Time{})
	return out, nil
}

// projectWaiting counts the people-only questions and hydrates just the oldest cards the overview shows.
func projectWaiting(q *Request, id string) ([]contract.QuestionRow, int64, error) {
	rows, err := readQuestionListRows(q, db.TaskQuestionsParams{State: ptr("open"), PeopleOnly: true}, []string{id}, nil, true)
	if err != nil {
		return nil, 0, err
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].AskedAt.UnixMilli() < rows[j].AskedAt.UnixMilli() })
	waiting, err := memoReads(q, func(q *Request) ([]contract.QuestionRow, error) {
		return enrichQuestionListRows(q, rows[:min(len(rows), projectViewQuestions)], true)
	})
	return waiting, int64(len(rows)), err
}

// projectConversations uses the conversation list's visibility, project focus, order and row projection.
func projectConversations(q *Request, id, pm string) ([]contract.SessionRow, int64, *contract.SessionRow, error) {
	f := rowFilter{HasProjects: true, Projects: []string{id}}
	o, err := sessionOrderOf(ptr("none"), nil)
	if err != nil {
		return nil, 0, nil, err
	}
	sql, args := sqlProjectConversationCandidates(f, o, projectViewPMWindow)
	type candidate struct {
		ID        string  `db:"id"`
		ProfileID *string `db:"profile_id"`
		Total     int64   `db:"total"`
	}
	recent, err := typedRows[candidate](q, sql, args)
	if err != nil {
		return nil, 0, nil, err
	}
	if len(recent) == 0 {
		return []contract.SessionRow{}, 0, nil, nil
	}
	n := min(projectViewConversations, len(recent))
	ids := make([]string, 0, n+1)
	for _, r := range recent[:n] {
		ids = append(ids, r.ID)
	}
	var pmID string
	for _, r := range recent {
		if deref(r.ProfileID) == pm {
			pmID = r.ID
			if !slices.Contains(ids, pmID) {
				ids = append(ids, pmID)
			}
			break
		}
	}
	sql, args, err = sqlSessionRows(f, o, ids)
	rows, err := sessionListRows(q, sql, args, err)
	if err != nil {
		return nil, 0, nil, err
	}
	var pmRow *contract.SessionRow
	for i := range rows {
		if rows[i].Id == pmID {
			pmRow = &rows[i]
			break
		}
	}
	return rows[:min(n, len(rows))], recent[0].Total, pmRow, nil
}

// betterEntry: whether a ranks above b on a project's sample: a higher mean score, then more trials that succeeded,
// then fewer failures, then a shorter median time.
func betterEntry(a, b contract.LabLeaderboardEntry) bool {
	if (a.ScoreMean == nil) != (b.ScoreMean == nil) {
		return a.ScoreMean != nil
	}
	if a.ScoreMean != nil && *a.ScoreMean != *b.ScoreMean {
		return *a.ScoreMean > *b.ScoreMean
	}
	if a.SucceededTrials != b.SucceededTrials {
		return a.SucceededTrials > b.SucceededTrials
	}
	if a.FailedTrials != b.FailedTrials {
		return a.FailedTrials < b.FailedTrials
	}
	if a.WallMsMedian == nil || b.WallMsMedian == nil {
		return a.WallMsMedian != nil
	}
	return *a.WallMsMedian < *b.WallMsMedian
}

// projectPipelines: the pipelines a project uses, by job. A job is a catalogue capability: its method in use for the
// project (the project's recommendation, else the shared default), the methods scoped to the project, and the
// methods whose pipelines the project's experiments ran. A pipeline the experiments ran that no method names forms a
// job of its use case. Shared methods the project neither uses nor tried stay out: they are Library's.
func projectPipelines(q *Request, id string, entries []contract.LabLeaderboardEntry, exps []contract.LabExperimentRecord) ([]contract.ProjectPipelineGroup, error) {
	c, err := catalogueBase(q, id)
	if err != nil {
		return nil, err
	}
	var cat struct {
		RecommendedMethod    *string `json:"recommendedMethod"`
		RecommendationSource *string `json:"recommendationSource"`
		Methods              []struct {
			ID, Name, Capability, Pipeline, Scope, Status, Description string
		} `json:"methods"`
	}
	json.Unmarshal(jsonBytes(c), &cat)

	type pipeStat struct {
		best   *contract.LabLeaderboardEntry
		trials int64
		lastAt string
		useCas string
	}
	stats := map[string]*pipeStat{}
	for i, e := range entries {
		s := stats[e.PipelineId]
		if s == nil {
			s = &pipeStat{}
			stats[e.PipelineId] = s
		}
		s.trials += e.Trials
		if e.LatestAt > s.lastAt {
			s.lastAt = e.LatestAt
		}
		if s.best == nil || betterEntry(e, *s.best) {
			s.best = &entries[i]
		}
		s.useCas = e.UseCaseId
	}
	groups := map[string]*contract.ProjectPipelineGroup{}
	order := []string{}
	group := func(capability string) *contract.ProjectPipelineGroup {
		g := groups[capability]
		if g == nil {
			g = &contract.ProjectPipelineGroup{Capability: capability, Pipelines: []contract.ProjectPipelineRow{}}
			groups[capability] = g
			order = append(order, capability)
		}
		return g
	}
	inUse := deref(cat.RecommendedMethod)
	// A method Lab promoted names its pipeline but no capability: it does the job of the methods naming the same pipeline.
	capOf := map[string]string{}
	for _, m := range cat.Methods {
		if m.Capability != "" && capOf[trimJSON(m.Pipeline)] == "" {
			capOf[trimJSON(m.Pipeline)] = m.Capability
		}
	}
	// One row per pipeline: when several methods run it (a base method and the variant Lab promoted from it), the one in
	// use, else the project's own, names the row.
	rank := func(m string, scope string) int {
		switch {
		case m == inUse:
			return 0
		case scope == id:
			return 1
		}
		return 2
	}
	pick := map[string]int{}
	for i, m := range cat.Methods {
		pipe := trimJSON(m.Pipeline)
		if j, ok := pick[pipe]; !ok || rank(m.ID, m.Scope) < rank(cat.Methods[j].ID, cat.Methods[j].Scope) {
			pick[pipe] = i
		}
	}
	listed := map[string]bool{}
	for i, m := range cat.Methods {
		pipe := trimJSON(m.Pipeline)
		s := stats[pipe]
		if pick[pipe] != i || m.ID != inUse && m.Scope != id && s == nil {
			continue
		}
		capability := m.Capability
		if capability == "" {
			capability = capOf[pipe]
		}
		if capability == "" && s != nil {
			capability = s.useCas
		}
		g := group(capability)
		if m.ID == inUse {
			g.InUse, g.InUseSource = ptr(m.ID), cat.RecommendationSource
		}
		row := contract.ProjectPipelineRow{PipelineId: pipe, MethodId: ptr(m.ID), Name: textPtr(m.Name), Status: textPtr(m.Status), Description: textPtr(m.Description)}
		if s != nil {
			row.Best, row.Trials, row.LastAt = s.best, s.trials, textPtr(s.lastAt)
			if g.UseCaseId == nil && s.useCas != "" {
				g.UseCaseId = ptr(s.useCas)
			}
		}
		g.Pipelines = append(g.Pipelines, row)
		listed[pipe] = true
	}
	unlisted := []string{}
	for pipe := range stats {
		if !listed[pipe] {
			unlisted = append(unlisted, pipe)
		}
	}
	sort.Strings(unlisted)
	for _, pipe := range unlisted {
		s := stats[pipe]
		// A pipeline no method names joins the job whose comparison (use case) it ran in, else forms one.
		var g *contract.ProjectPipelineGroup
		for _, k := range order {
			if u := groups[k].UseCaseId; u != nil && *u == s.useCas {
				g = groups[k]
			}
		}
		if g == nil {
			g = group(s.useCas)
			g.UseCaseId = ptr(s.useCas)
		}
		g.Pipelines = append(g.Pipelines, contract.ProjectPipelineRow{PipelineId: pipe, Best: s.best, Trials: s.trials, LastAt: textPtr(s.lastAt)})
	}
	out := make([]contract.ProjectPipelineGroup, 0, len(order))
	for _, k := range order {
		g := groups[k]
		pipes := map[string]bool{}
		for _, p := range g.Pipelines {
			pipes[p.PipelineId] = true
		}
		for _, x := range exps {
			if experimentRan(x, pipes) {
				g.Experiments++
			}
		}
		sort.SliceStable(g.Pipelines, func(i, j int) bool {
			a, b := g.Pipelines[i], g.Pipelines[j]
			if ai, bi := a.MethodId != nil && g.InUse != nil && *a.MethodId == *g.InUse, b.MethodId != nil && g.InUse != nil && *b.MethodId == *g.InUse; ai != bi {
				return ai
			}
			if (a.Best == nil) != (b.Best == nil) {
				return a.Best != nil
			}
			if a.Best != nil && b.Best != nil && betterEntry(*a.Best, *b.Best) != betterEntry(*b.Best, *a.Best) {
				return betterEntry(*a.Best, *b.Best)
			}
			return a.PipelineId < b.PipelineId
		})
		out = append(out, *g)
	}
	// Jobs with a decision to make or a method in use come first; the rest keep the catalogue's order.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Experiments > 0 && out[j].Experiments == 0 })
	return out, nil
}

// experimentRan: whether an experiment's baseline or a variant ran one of the pipelines.
func experimentRan(x contract.LabExperimentRecord, pipes map[string]bool) bool {
	if pipes[x.PipelineId] {
		return true
	}
	for _, v := range x.Variants {
		if v.PipelineId != nil && pipes[*v.PipelineId] {
			return true
		}
	}
	return false
}

// trimJSON: a catalogue method's pipeline file name as its pipeline id (search-basic.json is search-basic).
func trimJSON(file string) string {
	if len(file) > 5 && file[len(file)-5:] == ".json" {
		return file[:len(file)-5]
	}
	return file
}

func textPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func init() {
	op("project_pipeline_view", projectPipelineView)
}

// projectPipelineView: the pipeline page (project_pipeline_view): what the pipeline does and its outline, its method
// and whether the project uses it, the comparison on the project's sample for its job, and the project's experiments
// that ran it.
func projectPipelineView(q *Request, r *contract.ProjectPipelineViewRequest) (contract.ProjectPipelineViewReply, error) {
	out := contract.ProjectPipelineViewReply{PipelineId: r.PipelineId, Outline: []contract.PipelineOutlineLine{}, Ranking: []contract.LabLeaderboardEntry{},
		Experiments: []contract.LabExperimentRecord{}, Use: []contract.ProjectPipelineUse{}}
	id := r.ProjectId
	if id == "" || id == "-" || r.PipelineId == "" {
		return out, fail(400, "projectId and pipelineId")
	}
	if _, err := projectContext(q, id); err != nil {
		return out, err
	}
	xs, err := definitionsOf(q.ctx(), q.db(), definitionFilter{kind: "pipeline", id: r.PipelineId, live: true})
	if err != nil {
		return out, err
	}
	if len(xs) == 0 {
		return out, fail(404, "Unknown pipeline")
	}
	var d pipelineDef
	if err := json.Unmarshal(xs[0].Content, &d); err != nil {
		return out, fail(500, "Invalid pipeline")
	}
	out.Revision, out.Outline = xs[0].Revision, pipelineOutline(&d)
	out.Description, out.Reads, out.Returns = textPtr(d.Description), textPtr(d.Input), textPtr(d.Output)

	board, err := labLeaderboard(q, &contract.LabLeaderboardRequest{ProjectId: &id, Days: ptr(int64(projectViewLabDays))})
	if err != nil {
		return out, err
	}
	exps, err := labExperimentsList(q, nil)
	if err != nil {
		return out, err
	}
	mine := []contract.LabExperimentRecord{}
	for _, x := range exps.Experiments {
		if x.ProjectId == id {
			mine = append(mine, x)
		}
	}
	groups, err := projectPipelines(q, id, board.Entries, mine)
	if err != nil {
		return out, err
	}
	for _, g := range groups {
		for _, p := range g.Pipelines {
			if p.PipelineId != r.PipelineId {
				continue
			}
			out.Method, out.Capability, out.UseCaseId = p.MethodId, &g.Capability, g.UseCaseId
			out.InUse = p.MethodId != nil && g.InUse != nil && *p.MethodId == *g.InUse
			if out.Description == nil {
				out.Description = p.Description
			}
		}
	}
	for _, e := range board.Entries {
		if out.UseCaseId != nil && e.UseCaseId == *out.UseCaseId || out.UseCaseId == nil && e.PipelineId == r.PipelineId {
			out.Ranking = append(out.Ranking, e)
		}
	}
	sort.SliceStable(out.Ranking, func(i, j int) bool { return betterEntry(out.Ranking[i], out.Ranking[j]) })
	for _, x := range mine {
		if experimentRan(x, map[string]bool{r.PipelineId: true}) {
			out.Experiments = append(out.Experiments, x)
		}
	}
	sort.SliceStable(out.Experiments, func(i, j int) bool { return out.Experiments[i].CreatedAt > out.Experiments[j].CreatedAt })
	out.Use, err = projectPipelineUse(q, id, r.PipelineId)
	return out, err
}

// projectPipelineUse: who ran the project's pipeline over the last 30 days outside Lab: each app, then agents and people.
func projectPipelineUse(q *Request, projectID, pipelineID string) ([]contract.ProjectPipelineUse, error) {
	rs, err := q.db().ProjectPipelineUse(q.ctx(), db.ProjectPipelineUseParams{ProjectID: projectID, PipelineID: pipelineID, Since: appUseSince()})
	out := make([]contract.ProjectPipelineUse, 0, len(rs))
	for _, r := range rs {
		c := contract.ProjectPipelineCaller{Kind: contract.ProjectPipelineCallerKindPeople}
		if r.Caller != "" {
			c = contract.ProjectPipelineCaller{Kind: contract.ProjectPipelineCallerKindApp, Id: new(r.Caller), Name: new(firstString(r.Name, r.Caller))}
		}
		out = append(out, contract.ProjectPipelineUse{Caller: c, Runs: r.Runs, Failed: r.Failed, Cost: callGroupCost(r.Costs)})
	}
	return out, err
}
