package main

// Home view (home_view, docs/design-system/pages/home.md, docs/designs/fleet-data-layer.md): the Home screen in one
// read. It returns rows only for what Home shows as cards (open and failed sessions, open questions, the bots) and
// counts the rest here: the pulse's sessions done today, the quiet summary's done, merged and failed since the last
// visit, and the blocker chips grouped by cause and host. No finished session or run is sent to be counted.

import (
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op("home_view", homeView)
}

// homeSessions: the open sessions and the failed ones (app: openStates('session') and failed), at most homeRows.
var homeSessionStates = []string{"idle", "preparing", "running", "waiting", "failed"}

// homeRawInfraCauses: plain failure causes from host/infrastructure execution plumbing (hidden from Home FAILED and
// operator blockers so only operator-initiated product failures surface).
var homeRawInfraCauses = map[string]bool{
	"abandoned":      true,
	"interrupted":    true,
	"draining":       true,
	"download-cut":   true,
	"unregistered":   true,
	"host-checkout":  true,
	"host-setting":   true,
	"host-remote":    true,
	"host-not-ready": true,
	"host-files":     true,
	"host-login":     true,
	"preparation":    true,
	"unreported":     true,
	"agent-crashed":  true,

	"host-forge-login": true,
}

const homeRows = 200

func homeView(q *Request, r *contract.HomeViewRequest) (contract.HomeViewReply, error) {
	out := contract.HomeViewReply{Sessions: []contract.SessionRow{}, Failures: []contract.HomeFailure{}, Questions: []contract.QuestionRow{},
		Blockers: []contract.HomeBlocker{}, Bots: []contract.BotListItem{}}
	if err := excludeCheck(r.ExcludeProjectIds); err != nil {
		return out, err
	}
	if slices.Contains(r.ProjectIds, "") {
		return out, fail(400, "projectIds: an empty id; '-' is work outside projects")
	}
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if r.DayStart != nil {
		dayStart = time.UnixMilli(*r.DayStart)
	}

	// The scope as a list filter ('-' is work outside projects).
	f := rowFilter{}
	if len(r.ProjectIds) > 0 {
		f.HasProjects = true
		f.Projects, f.ProjectsNull = projectSplit(r.ProjectIds)
	}
	if len(r.ExcludeProjectIds) > 0 {
		f.HasExclude, f.Exclude = true, r.ExcludeProjectIds
	}

	var err error
	if out.FailedTasks, err = homeFailedTasks(q, r.ProjectIds, r.ExcludeProjectIds); err != nil {
		return out, err
	}

	// The last Home visit: the quiet summary counts from it (from the day's start without one). The app records a visit
	// when the person leaves Home, so it stays put while Home is open and rereads.
	since := dayStart
	if q.person != nil {
		at, err := q.db().PersonVisitGet(q.ctx(), db.PersonVisitGetParams{Email: q.person.Email, Page: "home"})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return out, err
		default:
			out.Counts.VisitAt = ptr(at.UnixMilli())
			since = at
		}
	}

	// Cards: the open and failed sessions, newest activity first.
	sf := f
	sf.States = homeSessionStates
	o, err := sessionOrderOf(ptr("none"), ptr("-activity"))
	if err != nil {
		return out, err
	}
	sql, p, err := sqlSessionPage(sf, o, nil, homeRows)
	if out.Sessions, err = sessionListRows(q, sql, p, err); err != nil {
		return out, err
	}
	if len(r.ProjectIds) > 0 && len(out.Sessions) > 0 {
		if err := focusHomeSessionWork(q, out.Sessions); err != nil {
			return out, err
		}
	}
	failed := []string{}
	for _, s := range out.Sessions {
		if s.State == "failed" {
			failed = append(failed, s.Id)
		}
	}
	if len(failed) > 0 {
		rs, err := q.db().HomeFailedSessions(q.ctx(), failed)
		if err != nil {
			return out, err
		}
		dropFailed := map[string]bool{}
		for _, id := range failed {
			dropFailed[id] = true
		}
		for _, x := range rs {
			if x.BotOwned || x.Problem == "" {
				continue
			}
			c := contract.PlainCause(x.Problem, "")
			if c == nil || homeRawInfraCauses[c.Cause] {
				continue
			}
			delete(dropFailed, x.SessionID)
			out.Failures = append(out.Failures, contract.HomeFailure{SessionId: x.SessionID, Cause: c.Cause, Text: c.Text, HostId: x.HostID, At: homeMs(x.At)})
		}
		if len(dropFailed) > 0 {
			kept := make([]contract.SessionRow, 0, len(out.Sessions))
			for _, s := range out.Sessions {
				if s.State == "failed" && dropFailed[s.Id] {
					continue
				}
				kept = append(kept, s)
			}
			out.Sessions = kept
		}
	}

	if out.TaskOutcomes, err = homeTaskOutcomes(q, out.Sessions); err != nil {
		return out, err
	}

	// Sessions done today and since the visit: counted here, never sent.
	if out.Counts.DoneToday, out.Counts.DoneSince, err = homeDone(q, f, dayStart, since); err != nil {
		return out, err
	}

	// Questions: every open question is a card's question, oldest first; problems are a summary, never questions.
	// Only questions to people: one a bot owns (a question in a task it manages) is the bot's to answer.
	qs, err := questionRows(q, db.TaskQuestionsParams{State: ptr("open"), PeopleOnly: true, OutsideProject: optStr(q.hubProject)}, r.ProjectIds, r.ExcludeProjectIds, true)
	if err != nil {
		return out, err
	}
	named, includeOutside := projectSplit(r.ProjectIds)
	excluded, excludeOutside := projectSplit(r.ExcludeProjectIds)
	delivered, err := q.db().HomeDeliveredResults(q.ctx(), db.HomeDeliveredResultsParams{
		Scoped: len(r.ProjectIds) > 0, Projects: named, IncludeOutside: includeOutside,
		Excluded: excluded, ExcludeOutside: excludeOutside,
	})
	if err != nil {
		return out, err
	}
	for _, row := range delivered {
		out.DeliveredResults = append(out.DeliveredResults, contract.HomeDeliveredResult{Code: deref(row.Code), Title: row.Title})
	}
	out.Questions = append(out.Questions, qs...)
	if out.Recovery, err = workStallRecovery(q, r.ProjectIds, r.ExcludeProjectIds); err != nil {
		return out, err
	}
	problemScope := db.HomeProblemsSummaryParams{
		Scoped: len(r.ProjectIds) > 0, Projects: named, IncludeOutside: includeOutside,
		Excluded: excluded, ExcludeOutside: excludeOutside,
	}
	if out.Problems, err = homeProblems(q, problemScope); err != nil {
		return out, err
	}
	if out.Problems.Total, out.Problems.Phases, err = homeProblemPhases(q, problemScope); err != nil {
		return out, err
	}
	blockers := map[string]*contract.HomeBlocker{}
	add := func(key string, b contract.HomeBlocker) {
		if had := blockers[key]; had != nil {
			had.N++
			if b.At > had.At {
				had.At, had.Text = b.At, b.Text
			}
			return
		}
		b.N = 1
		blockers[key] = &b
	}
	// Escalated or unowned open problems as blockers by family (a host problem by host and kind); bot-owned non-escalated
	// problems stay in System > Problems.
	ps, err := homeProblemsList(q, problemScope)
	if err != nil {
		return out, err
	}
	for _, p := range ps {
		parts := strings.Split(p.Cause, ":")
		family := parts[0]
		if family == "problem" && len(parts) > 1 {
			family = parts[1]
		}
		key, host := "problem:"+family, (*string)(nil)
		if family == "host" && parts[0] == "problem" {
			key = strings.Join(parts[:min(4, len(parts))], ":")
			if len(parts) > 2 && parts[2] != "" {
				host = &parts[2]
			}
		}
		add(key, contract.HomeBlocker{Kind: contract.HomeBlockerKindProblem, Cause: key, Text: p.Text, HostId: host, At: p.SeenAt.UnixMilli()})
	}
	sort.SliceStable(out.Questions, func(i, j int) bool { return textMs(out.Questions[i].AskedAt) < textMs(out.Questions[j].AskedAt) })

	// Failed runs that need a look (executions_list needsYou): operator-initiated product failures by plain cause and host,
	// and the failures since the visit. Host jobs, bot-owned runs, and raw host/infra execution failures are hidden.
	blockerCutoff := now.Add(-24 * time.Hour).Truncate(time.Millisecond)
	rp := db.TaskExecutionsPageParams{NeedsYou: true, HomeSince: pgTime(&blockerCutoff)}
	rp.Projects, rp.ProjectsNull = projectSplit(r.ProjectIds)
	rp.Excluded, rp.ExcludeNull = projectSplit(r.ExcludeProjectIds)
	runs, err := q.db().TaskExecutionsPage(q.ctx(), rp)
	if err != nil {
		return out, err
	}
	botOwnedExec := map[string]bool{}
	supersededExec := map[string]bool{}
	if len(runs) > 0 {
		runIDs := make([]string, len(runs))
		for i, e := range runs {
			runIDs[i] = deref(e.ID)
		}
		ownedIDs, err := q.db().HomeBotOwnedExecutions(q.ctx(), runIDs)
		if err != nil {
			return out, err
		}
		for _, id := range ownedIDs {
			botOwnedExec[id] = true
		}
		supersededIDs, err := q.db().HomeSupersededExecutions(q.ctx(), runIDs)
		if err != nil {
			return out, err
		}
		for _, id := range supersededIDs {
			supersededExec[id] = true
		}
	}
	for _, e := range runs {
		if botOwnedExec[deref(e.ID)] || supersededExec[deref(e.ID)] {
			continue
		}
		prob := deref(e.Problem)
		c := contract.PlainCause(prob, "")
		if c == nil || homeRawInfraCauses[c.Cause] || strings.Contains(prob, "preparation failed:") {
			continue
		}
		seen := e.StartedAt
		if e.LastSeenAt != nil {
			seen = e.LastSeenAt
		}
		at := homeMs(seen)
		if e.State != nil && *e.State == db.ExecutionStateFailed && at >= since.UnixMilli() {
			out.Counts.FailedSince++
		}
		add("run:"+c.Cause+":"+deref(e.HostID), contract.HomeBlocker{Kind: contract.HomeBlockerKindRun, Cause: c.Cause, Text: c.Text, HostId: e.HostID, At: at})
	}
	for _, b := range blockers {
		out.Blockers = append(out.Blockers, *b)
	}
	sort.Slice(out.Blockers, func(i, j int) bool {
		if out.Blockers[i].At != out.Blockers[j].At {
			return out.Blockers[i].At > out.Blockers[j].At
		}
		return out.Blockers[i].Cause+deref(out.Blockers[i].HostId) < out.Blockers[j].Cause+deref(out.Blockers[j].HostId)
	})

	bots, err := botList(q, &contract.BotListRequest{ProjectIds: r.ProjectIds, ExcludeProjectIds: r.ExcludeProjectIds})
	if err != nil {
		return out, err
	}
	out.Bots = bots.Bots

	// Pull requests merged since the visit: publishing_status's items (delivery's, then the publishing records), counted
	// here from memory without building the projects' publishing capabilities.
	_, allowed, err := publishingProjectFilter(q, nil, r.ProjectIds, r.ExcludeProjectIds)
	if err != nil {
		return out, err
	}
	out.Counts.MergedSince = homeMerged(allowed, since)
	return out, nil
}

func focusHomeSessionWork(q *Request, sessions []contract.SessionRow) error {
	positions := make(map[string]int, len(sessions))
	ids := make([]string, 0, len(sessions))
	for i, session := range sessions {
		positions[session.Id] = i
		ids = append(ids, session.Id)
	}
	rows, err := q.db().HomeSessionWork(q.ctx(), db.HomeSessionWorkParams{Ids: ids, ExcludeSecret: q.hubProject != ""})
	if err != nil {
		return err
	}
	for _, row := range rows {
		session := &sessions[positions[row.ID]]
		session.Executions = row.Executions
		session.OpenQuestions = row.OpenQuestions
		session.WaitingSince = nil
		if row.WaitingSince.Valid {
			session.WaitingSince = optTime(&row.WaitingSince.Time)
		}
	}
	return nil
}

// homeMerged: the pull requests of allowed projects merged since since, one per project, repository and number, as
// publishingStatus merges delivery's items with the publishing records (a record without a merge time keeps the item's).
func homeTaskOutcomes(q *Request, sessions []contract.SessionRow) (map[string]contract.TaskOutcomeFacts, error) {
	if len(sessions) == 0 {
		return nil, nil
	}
	sessionIDs := make([]string, 0, len(sessions))
	for _, session := range sessions {
		sessionIDs = append(sessionIDs, session.Id)
	}
	links, err := q.db().HomeSessionTasks(q.ctx(), sessionIDs)
	if err != nil {
		return nil, err
	}
	taskIDs := make([]string, 0, len(links))
	for _, link := range links {
		taskIDs = append(taskIDs, deref(link.TaskID))
	}
	tasks, err := taskOutcomes(q, taskIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]contract.TaskOutcomeFacts)
	for _, link := range links {
		if outcome, ok := tasks[deref(link.TaskID)]; ok {
			out[link.ID] = outcome
		}
	}
	return out, nil
}

func homeMerged(allowed map[string]bool, since time.Time) int64 {
	merged := map[string]string{}
	key := func(project, repo string, n int64) string {
		return project + "|" + strings.ToLower(repo) + "#" + itoa(int(n))
	}
	deliveryMu.Lock()
	last := deliveryLast
	deliveryMu.Unlock()
	for _, it := range deliveryReply(last, func(p string) bool { return allowed[p] }).Items {
		if allowed[it.ProjectId] {
			merged[key(it.ProjectId, it.Repo, it.Number)] = deref(it.Merged)
		}
	}
	pubMu.Lock()
	for _, rec := range pubRecords {
		if allowed[rec.ProjectId] && rec.Merged != nil {
			merged[key(rec.ProjectId, rec.Repo, rec.Number)] = *rec.Merged
		}
	}
	pubMu.Unlock()
	var n int64
	for _, m := range merged {
		if m != "" && textMs(m) >= since.UnixMilli() {
			n++
		}
	}
	return n
}

func homeFailedTasks(q *Request, projects, exclude []string) (*contract.HomeFailedTasks, error) {
	named, includeOutside := projectSplit(projects)
	excluded, excludeOutside := projectSplit(exclude)
	rows, err := q.db().HomeFailedTasks(q.ctx(), db.HomeFailedTasksParams{
		Scoped: len(projects) > 0, Projects: named, IncludeOutside: includeOutside,
		Excluded: excluded, ExcludeOutside: excludeOutside,
	})
	if err != nil {
		return nil, err
	}
	out := &contract.HomeFailedTasks{Rows: make([]contract.HomeFailedTask, 0, len(rows))}
	for _, row := range rows {
		out.Total = row.Total
		out.Rows = append(out.Rows, contract.HomeFailedTask{Code: row.Code, Title: failureTaskTitle(row.Title), Reason: row.Reason, FailedAt: row.FailedAt.UnixMilli()})
	}
	return out, nil
}

// homeDone: the succeeded sessions of the scope with activity since today and since since.
func homeDone(q *Request, f rowFilter, today, since time.Time) (int64, int64, error) {
	sql, p := sqlSessionDone(f, today, since)
	type row struct {
		Today int64 `db:"today"`
		Since int64 `db:"since"`
	}
	rs, err := typedRows[row](q, sql, p)
	if err != nil || len(rs) == 0 {
		return 0, 0, err
	}
	return rs[0].Today, rs[0].Since, nil
}

func homeProblemsList(q *Request, scope db.HomeProblemsSummaryParams) ([]db.Problem, error) {
	rows, err := q.db().HomeProblemsList(q.ctx(), db.HomeProblemsListParams{
		Scoped: scope.Scoped, Projects: scope.Projects, IncludeOutside: scope.IncludeOutside,
		Excluded: scope.Excluded, ExcludeOutside: scope.ExcludeOutside, Lim: 200,
	})
	for i, p := range rows {
		rows[i].Text, _ = visibleHandoffStall(q, p)
	}
	return rows, err
}

// homeProblemPhaseOrder: the order of home_view.problems.phases.
var homeProblemPhaseOrder = []contract.ProblemPhase{
	contract.ProblemPhaseNew, contract.ProblemPhaseWatching, contract.ProblemPhaseWorking, contract.ProblemPhaseStuck,
	contract.ProblemPhaseSnoozed, contract.ProblemPhaseReview, contract.ProblemPhaseEscalated,
}

// homeProblemPhases: every open problem of the scope, as a total and per phase its count and its oldest opening time.
// A person is counted only the projects they may read: the problem table's project_scope row policy applies to this
// read as to every other one of the request (a problem outside projects goes to full access and architects).
func homeProblemPhases(q *Request, scope db.HomeProblemsSummaryParams) (int64, []contract.HomeProblemPhase, error) {
	rows, err := q.db().HomeProblemPhases(q.ctx(), db.HomeProblemPhasesParams{
		Scoped: scope.Scoped, Projects: scope.Projects, IncludeOutside: scope.IncludeOutside,
		Excluded: scope.Excluded, ExcludeOutside: scope.ExcludeOutside,
	})
	if err != nil {
		return 0, nil, err
	}
	phases := make([]contract.HomeProblemPhase, len(homeProblemPhaseOrder))
	at := map[string]*contract.HomeProblemPhase{}
	for i, phase := range homeProblemPhaseOrder {
		phases[i].Phase = phase
		at[string(phase)] = &phases[i]
	}
	var total int64
	for _, row := range rows {
		ph := at[row.Phase]
		if ph == nil {
			continue
		}
		total += row.N
		ph.N = row.N
		ph.OldestOpenedAt = ptr(row.Oldest.Time.UnixMilli())
	}
	return total, phases, nil
}

// homeProblems: the pulse line's escalated, unowned, or paused/tombstoned-owner open problems.
func homeProblems(q *Request, scope db.HomeProblemsSummaryParams) (*contract.HomeProblems, error) {
	rows, err := q.db().HomeProblemsSummary(q.ctx(), scope)
	if err != nil {
		return nil, err
	}
	out := &contract.HomeProblems{Owners: []contract.HomeProblemOwner{}}
	by := map[string]int64{}
	pausedBy := map[string]bool{}
	anyPaused := false
	for _, r := range rows {
		out.Open += int64(r.N)
		if r.Phase == "stuck" {
			out.Stuck += int64(r.N)
		}
		if r.Owner == "" {
			out.Unowned += int64(r.N)
			continue
		}
		by[r.Owner] += int64(r.N)
		if r.OwnerPaused {
			pausedBy[r.Owner] = true
			anyPaused = true
		}
	}
	names := map[string]string{}
	for id, n := range by {
		name := id
		if nm, err := q.db().ProblemOwnerName(q.ctx(), id); err == nil {
			name = nm
		}
		names[id] = name
		owner := contract.HomeProblemOwner{BotId: id, Name: name, N: n}
		if pausedBy[id] {
			owner.Paused = ptr(true)
		}
		out.Owners = append(out.Owners, owner)
	}
	sort.Slice(out.Owners, func(i, j int) bool {
		if out.Owners[i].N != out.Owners[j].N {
			return out.Owners[i].N > out.Owners[j].N
		}
		return out.Owners[i].Name < out.Owners[j].Name
	})
	if out.Stuck > 0 || anyPaused {
		ps, err := homeProblemsList(q, scope)
		if err != nil {
			return nil, err
		}
		resumable := map[string]bool{}
		for _, p := range ps {
			if out.Stuck > 0 && out.FirstStuck == nil && p.Phase == "stuck" {
				out.FirstStuck = &contract.HomeProblemFirst{Code: problemCode(p.Seq), Text: p.Text}
			}
			if p.OwnerBotID != nil && pausedBy[*p.OwnerBotID] {
				botID := *p.OwnerBotID
				canResume, checked := resumable[botID]
				if !checked {
					canResume = isBotResumableByCaller(q, botID)
					resumable[botID] = canResume
				}
				item := contract.HomePausedProblem{
					Id:         p.ID,
					Code:       problemCode(p.Seq),
					Text:       p.Text,
					OwnerBotId: botID,
					OwnerName:  firstString(names[botID], botID),
				}
				if canResume {
					item.CanResume = ptr(true)
				}
				if problemRecoveryRetryEligible(q, p) {
					item.CanRetry = ptr(true)
				}
				out.PausedItems = append(out.PausedItems, item)
			}
		}
	}
	return out, nil
}

// msOf: a nullable time as Unix milliseconds (0 without one).
func homeMs(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

// textMs: a time as its JSON text (timeText) in Unix milliseconds (0 when it does not parse).
func textMs(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}
