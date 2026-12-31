package main

// The agent work report (docs/designs/fleet-analytics.md#agent-work-report): analytics_work_report, one read that says
// where a window's agent resources went and what was wasted, for agents first (HAL0 and local agents call it as a
// tool). Nothing is stored: it reads the agent runs of the window and of the window before it with their totals and
// their priced cost (execution_spend, the cost spend_summary reads), the questions, the queued messages and the
// delivery history, and groups them here. A figure the stored data cannot give is named in notes, never guessed.

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func init() {
	op(workReportOperation, analyticsWorkReport)
}

// workReportDefaults: the thresholds a request leaves out. They are parameters, not rules.
var workReportDefaults = workThresholds{repeatedFailures: 5, smallRunOutputTokens: 300, cacheReadPerTurn: 400_000,
	sessionsPerTask: 2, reviewSessionsPerTask: 2, stuckHours: 2, reviewProfile: "review"}

const (
	workReportOperation = contract.WorkReportOperation
	workReportHours     = 24
	workReportTop       = 10
	workProblemMax      = 120 // runes of a normalized problem
)

// workReportNotes: what Fleet does not record, so the report does not show it.
var workReportNotes = []string{
	"billedUsd is what was paid through provider keys; subscriptionUsd is the list-price value of runs on a subscription login, not a bill. They are never added. The subscription bill itself is not recorded.",
	"unit.prCost counts a pull request as linked when a Fleet run published it: its cost is that of the agent runs since previousFrom of its task, or of the publishing session without a task. Unlinked pull requests are counted apart; there is no figure across projects.",
	"Cost per completed task divides the window's totals by the tasks completed in it; a task's spend before the window is not in it.",
	"A task's time box is not recorded: there is no over-time figure.",
	"Review sessions are found by profile id (a part of it starts with thresholds.reviewProfile); unit.reviewRounds counts recorded review verdicts instead.",
	"Question churn, stuck runs and queue wait carry no cost: none is recorded for them.",
	"unit.unownedP50Ms and unownedP95Ms run from the loss of a run to the next start in its task, also while another run of the task works.",
}

type workThresholds struct {
	repeatedFailures, smallRunOutputTokens, cacheReadPerTurn, sessionsPerTask, reviewSessionsPerTask int64
	stuckHours                                                                                       float64
	reviewProfile                                                                                    string
}

func (t workThresholds) with(r *contract.AnalyticsWorkReportThresholds) (workThresholds, error) {
	if r == nil {
		return t, nil
	}
	for _, f := range []struct {
		name string
		v    *int64
		to   *int64
		min  int64
	}{{"repeatedFailures", r.RepeatedFailures, &t.repeatedFailures, 1}, {"smallRunOutputTokens", r.SmallRunOutputTokens, &t.smallRunOutputTokens, 0},
		{"cacheReadPerTurn", r.CacheReadPerTurn, &t.cacheReadPerTurn, 0}, {"sessionsPerTask", r.SessionsPerTask, &t.sessionsPerTask, 2},
		{"reviewSessionsPerTask", r.ReviewSessionsPerTask, &t.reviewSessionsPerTask, 1}} {
		if f.v == nil {
			continue
		}
		if *f.v < f.min {
			return t, fail(400, "thresholds."+f.name+" is below its minimum")
		}
		*f.to = *f.v
	}
	if r.StuckHours != nil {
		if *r.StuckHours < 0 || math.IsNaN(*r.StuckHours) {
			return t, fail(400, "thresholds.stuckHours is below its minimum")
		}
		t.stuckHours = *r.StuckHours
	}
	if r.ReviewProfile != nil {
		if *r.ReviewProfile == "" {
			return t, fail(400, "thresholds.reviewProfile is empty")
		}
		t.reviewProfile = *r.ReviewProfile
	}
	return t, nil
}

func (t workThresholds) reply() contract.AnalyticsWorkReportThresholds {
	return contract.AnalyticsWorkReportThresholds{RepeatedFailures: &t.repeatedFailures, SmallRunOutputTokens: &t.smallRunOutputTokens,
		CacheReadPerTurn: &t.cacheReadPerTurn, SessionsPerTask: &t.sessionsPerTask, ReviewSessionsPerTask: &t.reviewSessionsPerTask,
		StuckHours: &t.stuckHours, ReviewProfile: &t.reviewProfile}
}

// workReportIn: everything the report is built from. [from, mid) is the window before, [mid, to) the window.
type workReportIn struct {
	from, mid, to, now           time.Time
	hours, top                   int64
	th                           workThresholds
	runs                         []db.WorkReportRunsRow
	paid                         []db.WorkReportPaidCallsRow
	notStarted                   []db.WorkReportNotStartedRow
	preparing                    []db.WorkReportPreparingRow
	queue                        []db.WorkReportQueueWaitRow
	questions                    []db.WorkReportQuestionsRow
	flow                         db.WorkReportTaskFlowRow
	reliability                  db.WorkReportReliabilityRow
	completed, previousCompleted int64
	delivered                    map[string]spendTaskOutcome
	projectCheck                 bool                     // a named delivery check has one project
	delivery                     bool                     // the caller may read the delivery history
	prs                          []contract.DeliveryPr    // merged in [from, to)
	prProjects                   []string                 // the project of each
	prRuns                       []db.WorkReportPrRunsRow // of those merged in [mid, to)
	prRunsMissing                bool                     // their read failed
	deliveryRowsMissing          bool                     // a retained row could not qualify as a merged PR
	refreshedAt                  string
	deliveryProblem              string // the delivery pass's last problem
	deliveryFrom                 string // the day the delivery history starts (YYYY-MM-DD)
	localUsage                   *contract.WorkReportLocalUsage
}

func analyticsWorkReport(q *Request, r *contract.AnalyticsWorkReportRequest) (contract.AnalyticsWorkReportReply, error) {
	var out contract.AnalyticsWorkReportReply
	project, err := workReportProject(q)
	if err != nil {
		return out, err
	}
	in := workReportIn{now: time.Now().UTC(), hours: workReportHours, top: workReportTop, projectCheck: q.checkProject != ""}
	in.to = in.now
	if s := strings.TrimSpace(string(r.To)); s != "" && s != "null" {
		t, err := parseAnalyticsBound(r.To)
		if err != nil {
			return out, err
		}
		in.to = t
	}
	if r.Hours != nil {
		in.hours = *r.Hours
	}
	if r.Top != nil {
		in.top = *r.Top
	}
	if in.hours < 1 || in.top < 1 {
		return out, fail(400, "hours and top are at least 1")
	}
	if in.hours > math.MaxInt64/int64(2*time.Hour) {
		return out, fail(400, "hours is longer than a time span can hold")
	}
	if in.th, err = workReportDefaults.with(r.Thresholds); err != nil {
		return out, err
	}
	if start := strings.TrimSpace(string(r.From)); start != "" && start != "null" {
		if r.Hours != nil {
			return out, fail(400, "Use from or hours")
		}
		in.mid, err = parseAnalyticsBound(r.From)
		if err != nil {
			return out, err
		}
		if !in.mid.Before(in.to) {
			return out, fail(400, "from must be before to")
		}
		seconds := in.to.Unix() - in.mid.Unix()
		if in.to.Nanosecond() < in.mid.Nanosecond() {
			seconds--
		}
		in.hours = seconds / 3600
	} else {
		// Keep the existing rolling report pinned to whole seconds.
		in.to = in.to.Truncate(time.Second)
		in.mid = in.to.Add(-time.Duration(in.hours) * time.Hour)
	}
	in.from = workReportPreviousStart(in.mid, in.to)
	if in.to.Year() > 9999 || in.from.Year() < 1 {
		return out, fail(400, "the window is outside the years 1 to 9999")
	}

	if q.workReportRead != nil {
		if !jsonGiven(r.From) || !jsonGiven(r.To) || in.to.After(in.now) {
			return out, fail(400, "A delivery-check receipt requires explicit from and to for a closed report window")
		}
		executionID, ok := strings.CutPrefix(q.agent, "execution:")
		if !ok || executionID == "" {
			return out, fail(403, "The work-report receipt requires an admitted execution")
		}
		check, err := authorizedWorkReportCheck(q, executionID)
		if err != nil {
			return out, err
		}
		if check.project != deref(project) || check.task != q.agentRunTask || in.now.Before(check.subject.installedAt) {
			return out, fail(409, "The report read does not match this execution's task, project and installed delivery")
		}
		*q.workReportRead = workReportCheckRead{check: check, from: in.mid, to: in.to, at: in.now.Truncate(time.Microsecond)}
	}

	d, ctx := q.db(), q.ctx()
	if in.runs, err = d.WorkReportRuns(ctx, db.WorkReportRunsParams{WinFrom: in.from, WinTo: in.to, ProjectID: project}); err != nil {
		return out, err
	}
	if in.paid, err = d.WorkReportPaidCalls(ctx, db.WorkReportPaidCallsParams{WinFrom: in.from, WinTo: in.to, ProjectID: project}); err != nil {
		return out, err
	}
	if in.notStarted, err = d.WorkReportNotStarted(ctx, db.WorkReportNotStartedParams{WinFrom: in.from, WinMid: in.mid, WinTo: in.to, ProjectID: project}); err != nil {
		return out, err
	}
	if in.preparing, err = d.WorkReportPreparing(ctx, project); err != nil {
		return out, err
	}
	if in.queue, err = d.WorkReportQueueWait(ctx, db.WorkReportQueueWaitParams{WinFrom: in.mid, WinTo: in.to, ProjectID: project}); err != nil {
		return out, err
	}
	if in.questions, err = d.WorkReportQuestions(ctx, db.WorkReportQuestionsParams{
		WinFrom: in.from, WinMid: in.mid, WinTo: in.to, ProjectID: project,
	}); err != nil {
		return out, err
	}
	if in.flow, err = d.WorkReportTaskFlow(ctx, db.WorkReportTaskFlowParams{WinFrom: in.from, WinMid: in.mid, WinTo: in.to, ProjectID: project}); err != nil {
		return out, err
	}
	if in.reliability, err = d.WorkReportReliability(ctx, db.WorkReportReliabilityParams{WinFrom: in.mid, WinTo: in.to, ProjectID: project}); err != nil {
		return out, err
	}
	in.reliability.StoppedReason = workReportWait(q, in.reliability.StoppedReason)
	in.delivered, err = spendTaskOutcomes(q, db.AnalyticsSpendSummaryParams{WinFrom: in.from, WinTo: in.to, ProjectID: project}, nil, true)
	if err != nil {
		return out, err
	}
	for _, task := range in.delivered {
		if task.deliveredAt.IsZero() {
			continue
		}
		if task.deliveredAt.Before(in.mid) {
			in.previousCompleted++
		} else {
			in.completed++
		}
	}
	if deliveryMay(q) == nil {
		if q.checkProject == ciProject {
			coverage, err := d.LiveDeliveryHistoryCoverage(ctx, q.checkProject)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return out, err
			}
			in.delivery, in.refreshedAt, in.deliveryProblem, in.deliveryFrom = err == nil, coverage.RefreshedAt, coverage.Problem, coverage.BackfilledFrom
		} else if q.checkProject == "" {
			// An ordinary agent without the project in its scope reads no state row.
			st, err := d.DeliveryHistoryState(ctx)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return out, err
			}
			in.delivery, in.refreshedAt, in.deliveryProblem, in.deliveryFrom = err == nil, st.RefreshedAt, st.Problem, st.BackfilledFrom
		}
	}
	if in.delivery {
		deliveryProject := optStr(q.checkProject)
		rows, err := d.WorkReportMergedPrs(ctx, db.WorkReportMergedPrsParams{
			MergedFrom: workReportDeliveryBound(in.from), MergedTo: workReportDeliveryBound(in.to), ProjectID: deliveryProject,
		})
		if err != nil {
			return out, err
		}
		for _, x := range rows {
			var p contract.DeliveryPr
			if json.Unmarshal(x.Payload, &p) != nil {
				in.deliveryRowsMissing = true
				continue
			}
			if q.workReportRead != nil {
				if _, err := time.Parse(time.RFC3339Nano, p.Merged); err != nil || p.Number <= 0 {
					in.deliveryRowsMissing = true
					continue
				}
			}
			in.prs, in.prProjects = append(in.prs, p), append(in.prProjects, x.ProjectID)
		}
		if err := withSavepoint(q, func(sub *Request) (err error) { // the rest of the report comes without this part
			in.prRuns, err = sub.db().WorkReportPrRuns(ctx, db.WorkReportPrRunsParams{MergedFrom: workReportDeliveryBound(in.mid),
				MergedTo: workReportDeliveryBound(in.to), ProjectID: deliveryProject, Target: strings.ToLower("publishing:" + ciOwner + "/" + ciRepo)})
			return err
		}); err != nil {
			if ctx.Err() != nil {
				return out, err
			}
			log.Printf("work report: pull request links: %v", err)
			in.prRunsMissing = true
		}
	}
	if !in.projectCheck && fullAccess(q.person) {
		if in.localUsage, err = readLocalUsage(q, in.mid, in.to, in.now); err != nil {
			return out, err
		}
	}
	out = workReportOf(in)
	_, out.PreviousSpend, err = workReportPreviousSpend(q, db.AnalyticsSpendSummaryParams{
		WinFrom: in.mid, WinTo: in.to, SystemMode: "exclude", ProjectID: project,
	})
	if err == nil && q.workReportRead != nil {
		q.workReportRead.reason = workReportCoverageRefusal(in)
	}
	return out, err
}

func workReportWait(q *Request, detail string) string {
	return viewerWaitDetail(detail, db.WorkStallsViewRow{Reason: "placement"}, db.ExecutionUnhandedStartsRow{},
		q.checkProject != "" || scopeOf(q.person) != nil)
}

func workReportCoverageRefusal(in workReportIn) string {
	refreshed, _ := time.Parse(time.RFC3339Nano, in.refreshedAt)
	switch {
	case slices.ContainsFunc(in.runs, func(run db.WorkReportRunsRow) bool { return run.Kind == "agent_run" && !run.HasTotals }):
		return "Managed execution totals are missing in the report windows."
	case !in.delivery || in.deliveryRowsMissing || in.prRunsMissing || in.deliveryProblem != "":
		return "The delivery and publishing portion of the report is incomplete."
	case in.projectCheck && slices.ContainsFunc(in.prRuns, func(run db.WorkReportPrRunsRow) bool { return run.TaskID == "" && run.SessionID == "" }):
		return "A publishing receipt has no work source in this project."
	case in.deliveryFrom == "" || in.from.Format(time.DateOnly) < in.deliveryFrom || refreshed.Before(in.to):
		return "The retained delivery history does not cover both report windows."
	}
	return ""
}

// workReportProject intersects a managed check's bound project with its director's current access.
func workReportProject(q *Request) (*string, error) {
	if q.checkProject == "" && !q.checkWorkReport {
		return optStr(q.hubProject), nil
	}
	if q.checkProject == "" || !q.checkWorkReport || q.agentRunTask == "" || q.agentRunProject != q.checkProject ||
		(q.hubProject != "" && q.hubProject != q.checkProject) || !mayAccessProjectID(q.person, q.checkProject) {
		return nil, fail(403, "The work report requires a named check in the execution's own task and project")
	}
	return &q.checkProject, nil
}

func workReportPreviousStart(from, to time.Time) time.Time {
	return time.Unix(2*from.Unix()-to.Unix(), int64(2*from.Nanosecond()-to.Nanosecond())).UTC()
}

func workReportPreviousSpend(q *Request, params db.AnalyticsSpendSummaryParams) (time.Time, *contract.SpendMoney, error) {
	params.WinTo, params.WinFrom = params.WinFrom, workReportPreviousStart(params.WinFrom, params.WinTo)
	params.IncludeOverview, params.IncludeDaily, params.IncludeOutcome = false, false, false
	params.GroupBy = "purpose"
	rows, err := q.db().AnalyticsSpendSummary(q.ctx(), params)
	if err != nil {
		return time.Time{}, nil, err
	}
	usd, _ := spendKnownUsd(rows)
	return params.WinFrom, usd, nil
}

// Delivery records are whole seconds. Ceil fractional bounds before comparing their UTC strings.
func workReportDeliveryBound(at time.Time) string {
	whole := at.Truncate(time.Second)
	if whole.Before(at) {
		whole = whole.Add(time.Second)
	}
	return whole.Format(time.RFC3339)
}

// ---- cost and groups ----

func divideCents(m *contract.SpendMoney, n int64) *contract.SpendMoney {
	out := divideSpend(m, n)
	if out != nil {
		out.BilledUsd, out.SubscriptionUsd = cents(out.BilledUsd), cents(out.SubscriptionUsd)
	}
	return out
}

// workCost: the USD of a set of runs, paid and subscription list value apart. A run without one ready USD figure is unpriced, never zero; one whose
// cost row waits to be priced again (or holds several figures) is counted apart, in repricing. atLeast: of unpriced, those with a figure that is a lower bound.
type workCost struct {
	metered, subscription        float64
	bases                        map[string]bool
	unpriced, atLeast, repricing int64
}

func (c *workCost) add(r db.WorkReportRunsRow) {
	if r.CostRepricing {
		c.repricing++
		return
	}
	if r.CostOpen || r.CostCurrency != "USD" || r.CostBasis == "" {
		c.unpriced++
		return
	}
	if c.bases == nil {
		c.bases = map[string]bool{}
	}
	c.bases[r.CostBasis] = true
	if r.CostPartial {
		c.unpriced++ // its known part still counts
		c.atLeast++
	}
	if r.CostBasis == string(contract.ResourceBasisSubscription) {
		c.subscription += r.CostValue
	} else {
		c.metered += r.CostValue
	}
}

func (c *workCost) merge(o workCost) {
	c.metered, c.subscription = c.metered+o.metered, c.subscription+o.subscription
	c.unpriced, c.atLeast, c.repricing = c.unpriced+o.unpriced, c.atLeast+o.atLeast, c.repricing+o.repricing
	for b := range o.bases {
		if c.bases == nil {
			c.bases = map[string]bool{}
		}
		c.bases[b] = true
	}
}

// money: the pair in cents; nil without a priced run.
func (c workCost) money() *contract.SpendMoney {
	if len(c.bases) == 0 {
		return nil
	}
	return &contract.SpendMoney{BilledUsd: cents(c.metered), SubscriptionUsd: cents(c.subscription)}
}

// rank orders rows by the larger of the two figures: they are never added into one.
func rank(billed, subscription float64) float64 { return max(billed, subscription) }

func cents(v float64) float64 { return math.Round(v*100) / 100 }

func (c workCost) figure() contract.WorkReportCost {
	out := contract.WorkReportCost{BilledUsd: cents(c.metered), SubscriptionUsd: cents(c.subscription), Unpriced: c.unpriced, Repricing: c.repricing, Basis: "unavailable"}
	switch len(c.bases) {
	case 0:
	case 1:
		for b := range c.bases {
			out.Basis = b
		}
	default:
		out.Basis = "mixed"
	}
	return out
}

type workGroup struct {
	runs, failed int64
	sessions     map[string]bool
	cost         workCost
}

type workGroups map[string]*workGroup

func (g workGroups) at(key string) *workGroup {
	if key == "" {
		key = "unknown"
	}
	x := g[key]
	if x == nil {
		x = &workGroup{sessions: map[string]bool{}}
		g[key] = x
	}
	return x
}

func (g workGroups) add(key string, r db.WorkReportRunsRow) {
	x := g.at(key)
	x.runs++
	if r.State == "failed" {
		x.failed++
	}
	if r.SessionID != "" {
		x.sessions[r.SessionID] = true
	}
	x.cost.add(r)
}

// rows: most spend first, then most runs.
func (g workGroups) rows() []contract.WorkReportGroup {
	out := make([]contract.WorkReportGroup, 0, len(g))
	for k, x := range g {
		out = append(out, contract.WorkReportGroup{Key: k, Runs: x.runs, Sessions: int64(len(x.sessions)), Failed: x.failed, Cost: x.cost.figure()})
	}
	slices.SortFunc(out, func(a, b contract.WorkReportGroup) int {
		return cmp.Or(cmp.Compare(rank(b.Cost.BilledUsd, b.Cost.SubscriptionUsd), rank(a.Cost.BilledUsd, a.Cost.SubscriptionUsd)), cmp.Compare(b.Runs, a.Runs), cmp.Compare(a.Key, b.Key))
	})
	return out
}

// workTaskState: the spend class of a run by the current state of its task.
func workTaskState(r db.WorkReportRunsRow) string {
	switch {
	case r.TaskID == "" && r.BotID != "":
		return "bot_session"
	case r.TaskID == "":
		return "no_task"
	case r.TaskState == "waiting" && r.TaskWaitReason == "question":
		return "waiting_question"
	case r.TaskState == "waiting" && r.TaskWaitReason == "awaiting result":
		return "awaiting_result"
	}
	return r.TaskState
}

var (
	workProblemPath   = regexp.MustCompile(`(^|[\s"'(=:])(?:/|[a-zA-Z]:[\\/]|\\\\)[^\s"')]+`)
	workProblemID     = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F-]{27}|\b[0-9a-f]{8,}\b|\d{6,}`)
	workProblemSpaces = regexp.MustCompile(`\s+`)
)

// workProblem: a run's problem with what differs between runs of one cause (paths, ids, long numbers) replaced by #;
// a short number (a status or exit code) stays, it tells causes apart.
func workProblem(s string) string {
	s = workProblemPath.ReplaceAllString(s, "${1}#")
	s = workProblemID.ReplaceAllString(s, "#")
	s = strings.TrimSpace(workProblemSpaces.ReplaceAllString(s, " "))
	if r := []rune(s); len(r) > workProblemMax {
		s = string(r[:workProblemMax])
	}
	if s == "" {
		return "no problem recorded"
	}
	return s
}

// workReviewProfile: a part of the profile id (between - or _) starts with the review word: claude-reviewer and
// website-review are review profiles, design-preview is not.
func workReviewProfile(id, word string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(id, func(r rune) bool { return r == '-' || r == '_' }), func(part string) bool { return strings.HasPrefix(part, word) })
}

func workTop[T any](xs []T, n int64) []T {
	if int64(len(xs)) > n {
		return xs[:n]
	}
	return xs
}

func workHours(d time.Duration) float64 { return math.Round(d.Hours()*10) / 10 }

// ---- the reply ----

type workTotals struct {
	runs, notStarted, tokensIn, tokensOut, cacheRead, wallMs, failed, cancelled int64
	sessions                                                                    map[string]bool
	cost                                                                        workCost
}

func (t *workTotals) add(r db.WorkReportRunsRow) {
	t.runs++
	t.tokensIn, t.tokensOut, t.cacheRead, t.wallMs = t.tokensIn+r.TokensInput, t.tokensOut+r.TokensOutput, t.cacheRead+r.TokensCacheRead, t.wallMs+r.WallMs
	if r.SessionID != "" {
		t.sessions[r.SessionID] = true
	}
	switch r.State {
	case "failed":
		t.failed++
	case "cancelled":
		t.cancelled++
	}
	t.cost.add(r)
}

func (t workTotals) reply() contract.WorkReportTotals {
	out := contract.WorkReportTotals{Runs: t.runs, NotStarted: t.notStarted, Sessions: int64(len(t.sessions)), TokensInput: t.tokensIn,
		TokensOutput: t.tokensOut, TokensCacheRead: t.cacheRead, WallHours: math.Round(float64(t.wallMs)/36_000) / 100, Cost: t.cost.figure(),
		Failed: t.failed, Cancelled: t.cancelled}
	if t.runs > 0 {
		out.FailedShare = math.Round(float64(t.failed)/float64(t.runs)*1000) / 1000
		out.CancelledShare = math.Round(float64(t.cancelled)/float64(t.runs)*1000) / 1000
	}
	return out
}

type workFailure struct {
	state, problem           string
	count, started, previous int64
	cost                     workCost
	projects, profiles       map[string]bool
}

type workSession struct {
	row         db.WorkReportRunsRow // its costliest run names the profile
	top         float64
	runs, turns int64
	cost        workCost
}

type workTask struct {
	row              db.WorkReportRunsRow
	sessions, review map[string]bool
	runs             int64
	cost, reviewCost workCost
}

func workKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// workReportOf builds the reply from the rows read.
func workReportOf(in workReportIn) contract.AnalyticsWorkReportReply {
	th := in.th
	cur, prev := workTotals{sessions: map[string]bool{}}, workTotals{sessions: map[string]bool{}}
	byState, byProject, byProfile, byBot, byModel, byHost := workGroups{}, workGroups{}, workGroups{}, workGroups{}, workGroups{}, workGroups{}
	smallBy := workGroups{}
	failures := map[string]*workFailure{}
	failure := func(state, problem string) *workFailure {
		p := workProblem(problem)
		f := failures[state+"\x00"+p]
		if f == nil {
			f = &workFailure{state: state, problem: p, projects: map[string]bool{}, profiles: map[string]bool{}}
			failures[state+"\x00"+p] = f
		}
		return f
	}
	sessions, tasks := map[string]*workSession{}, map[string]*workTask{}
	var small, heavy, child, deliveredCost workCost
	var smallN, botRuns, heavyN, measuredTurns, childN int64
	var repricing contract.WorkReportRepricing
	heavyRuns := []contract.WorkReportRun{}

	for _, r := range in.runs {
		if r.Kind != "agent_run" { // a measured child agent: counted beside the runs, in notes
			if !r.StartedAt.Before(in.mid) {
				childN++
				child.add(r)
			}
			continue
		}
		if r.StartedAt.Before(in.mid) {
			prev.add(r)
			if r.State == "failed" {
				failure(r.State, r.Problem).previous++
			}
			continue
		}
		cur.add(r)
		if at := in.delivered[r.TaskID].deliveredAt; !at.IsZero() && !at.Before(in.mid) {
			deliveredCost.add(r)
		}
		if r.CostRepricing {
			repricing.Runs++
			repricing.TokensInput, repricing.TokensOutput, repricing.TokensCacheRead = repricing.TokensInput+r.TokensInput,
				repricing.TokensOutput+r.TokensOutput, repricing.TokensCacheRead+r.TokensCacheRead
		}
		byState.add(workTaskState(r), r)
		byProject.add(r.ProjectID, r)
		byProfile.add(r.ProfileID, r)
		byModel.add(r.Model, r)
		byHost.add(r.HostID, r)
		if bot := firstString(r.BotID, r.SpendBotID); bot != "" {
			byBot.add(bot, r)
		}
		if r.BotID != "" {
			botRuns++
			if r.State == "succeeded" && r.TokensInput > 0 && r.TokensOutput < th.smallRunOutputTokens {
				smallN++
				small.add(r)
				smallBy.add(r.ProfileID, r)
			}
		}
		if r.State == "failed" {
			f := failure(r.State, r.Problem)
			f.count, f.started = f.count+1, f.started+1
			f.cost.add(r)
			f.projects[r.ProjectID], f.profiles[r.ProfileID] = true, true
		}
		if r.TurnCount > 0 {
			measuredTurns++
			if per := r.TokensCacheRead / r.TurnCount; per > th.cacheReadPerTurn {
				heavyN++
				heavy.add(r)
				var c workCost
				c.add(r)
				heavyRuns = append(heavyRuns, contract.WorkReportRun{ExecutionId: r.ID, SessionId: r.SessionID, Code: r.SessionCode, Profile: r.ProfileID,
					Turns: r.TurnCount, TokensCacheRead: r.TokensCacheRead, CacheReadPerTurn: per, Cost: c.figure()})
			}
		}
		if r.SessionID != "" {
			s := sessions[r.SessionID]
			if s == nil {
				s = &workSession{row: r, top: -1}
				sessions[r.SessionID] = s
			}
			var own workCost // the USD this run adds to the report names the session's profile
			own.add(r)
			if v := rank(own.metered, own.subscription); v > s.top {
				s.row, s.top = r, v
			}
			s.runs, s.turns = s.runs+1, s.turns+r.TurnCount
			s.cost.add(r)
		}
		if r.TaskID != "" && r.SessionID != "" {
			t := tasks[r.TaskID]
			if t == nil {
				t = &workTask{row: r, sessions: map[string]bool{}, review: map[string]bool{}}
				tasks[r.TaskID] = t
			}
			t.runs++
			t.sessions[r.SessionID] = true
			t.cost.add(r)
			if workReviewProfile(r.ProfileID, th.reviewProfile) {
				t.review[r.SessionID] = true
				t.reviewCost.add(r)
			}
		}
	}
	// Paid tool calls add their cost where they belong; they are no runs. Fleet's own calls stay apart, in notes.
	var calls, own workCost
	var callN, ownN int64
	for _, p := range in.paid {
		r := db.WorkReportRunsRow{ProjectID: p.ProjectID, SessionID: p.SessionID, TaskID: p.TaskID, TaskState: p.TaskState, TaskWaitReason: p.TaskWaitReason,
			CostValue: p.CostValue, CostCurrency: p.CostCurrency, CostBasis: p.CostBasis, CostOpen: p.CostRepricing, CostRepricing: p.CostRepricing, CostPartial: p.CostPartial}
		current := !p.StartedAt.Before(in.mid)
		switch {
		case p.Own && current:
			ownN++
			own.add(r)
		case p.Own:
		case !current:
			prev.cost.add(r)
		default:
			callN++
			calls.add(r)
			cur.cost.add(r)
			byProject.at(r.ProjectID).cost.add(r)
			byState.at(workTaskState(r)).cost.add(r)
			if at := in.delivered[r.TaskID].deliveredAt; !at.IsZero() && !at.Before(in.mid) {
				deliveredCost.add(r)
			}
			if s := sessions[r.SessionID]; s != nil {
				s.cost.add(r)
			}
			if t := tasks[r.TaskID]; t != nil {
				t.cost.add(r)
			}
		}
	}
	for _, r := range in.notStarted {
		t := &cur
		if !r.Current {
			t = &prev
		}
		t.notStarted += r.N // apart from failed and cancelled, which are started runs in totals and in every group
		if r.State != "failed" {
			continue // cancelled before it started: not a failed launch
		}
		f := failure(r.State, r.Problem)
		if r.Current {
			f.count += r.N
			f.projects[r.ProjectID], f.profiles[r.ProfileID] = true, true
		} else {
			f.previous += r.N
		}
	}

	out := contract.AnalyticsWorkReportReply{From: in.mid.Format(time.RFC3339Nano), To: in.to.Format(time.RFC3339Nano), PreviousFrom: in.from.Format(time.RFC3339Nano),
		Hours: in.hours, Thresholds: th.reply(), Totals: cur.reply(), Previous: prev.reply(),
		ByProject: byProject.rows(), ByProfile: byProfile.rows(), ByBot: byBot.rows(), ByModel: byModel.rows(), ByHost: byHost.rows(),
		TopSessions: []contract.WorkReportSession{}, LocalUsage: in.localUsage, Notes: slices.Clone(workReportNotes)}
	switch {
	case in.localUsage == nil:
		out.Notes = append(out.Notes, "Local Codex and Claude token totals are omitted for project-scoped reports.")
	case len(in.localUsage.MissingDays) > 0:
		out.Notes = append(out.Notes, "Local Codex and Claude tokens are reported separately in localUsage and never added to Fleet totals or cost; missing UTC days: "+strings.Join(in.localUsage.MissingDays, ", ")+".")
	default:
		out.Notes = append(out.Notes, "Local Codex and Claude tokens are reported separately in localUsage and never added to Fleet totals or cost.")
	}
	if in.projectCheck {
		out.Notes = append(out.Notes, "The report covers only this delivery check's project.")
	} else {
		out.Notes = append(out.Notes, "The report covers every project the caller can read.")
	}

	// Top sessions by cost.
	for id, s := range sessions {
		row := contract.WorkReportSession{SessionId: id, Code: s.row.SessionCode, Title: s.row.SessionTitle, ProjectId: s.row.ProjectID, Profile: s.row.ProfileID,
			Bot: optStr(s.row.BotID), TaskId: optStr(s.row.TaskID), Runs: s.runs, Turns: s.turns, Cost: s.cost.figure(), TaskState: workTaskState(s.row)}
		out.TopSessions = append(out.TopSessions, row)
	}
	slices.SortFunc(out.TopSessions, func(a, b contract.WorkReportSession) int {
		return cmp.Or(cmp.Compare(rank(b.Cost.BilledUsd, b.Cost.SubscriptionUsd), rank(a.Cost.BilledUsd, a.Cost.SubscriptionUsd)), cmp.Compare(b.Runs, a.Runs), cmp.Compare(a.SessionId, b.SessionId))
	})
	out.TopSessions = workTop(out.TopSessions, in.top)

	// Failed launches, most first; one seen only in the window before is left out.
	w := contract.WorkReportWaste{FailedLaunches: []contract.WorkReportFailure{}, QueueWait: []contract.WorkReportQueueWait{}}
	for _, f := range failures {
		if f.count == 0 {
			continue
		}
		w.FailedLaunches = append(w.FailedLaunches, contract.WorkReportFailure{Problem: f.problem, State: f.state, Count: f.count, Started: f.started,
			PreviousCount: f.previous, Repeated: f.count > th.repeatedFailures, Cost: f.cost.figure(), Projects: workKeys(f.projects), Profiles: workKeys(f.profiles)})
	}
	slices.SortFunc(w.FailedLaunches, func(a, b contract.WorkReportFailure) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Problem, b.Problem), cmp.Compare(a.State, b.State))
	})

	w.SmallRuns = contract.WorkReportSignal{Count: smallN, Cost: small.figure(), Of: &botRuns, ByProfile: smallBy.rows()}
	slices.SortFunc(heavyRuns, func(a, b contract.WorkReportRun) int {
		return cmp.Or(cmp.Compare(b.CacheReadPerTurn, a.CacheReadPerTurn), cmp.Compare(a.ExecutionId, b.ExecutionId))
	})
	w.ContextWeight = contract.WorkReportSignal{Count: heavyN, Cost: heavy.figure(), Of: &measuredTurns, Top: workTop(heavyRuns, in.top)}

	// Several sessions on one task, and its review sessions.
	dup := contract.WorkReportDuplicates{Top: []contract.WorkReportTask{}}
	var dupCost, reviewCost workCost
	for id, t := range tasks {
		// A worker and its reviewer are the normal flow: only sessions that are not reviews make a task duplicate work.
		workers := int64(len(t.sessions) - len(t.review))
		many, reviewed := workers >= th.sessionsPerTask, int64(len(t.review)) >= th.reviewSessionsPerTask
		if many {
			dup.Tasks++
			dup.Sessions += workers
			dupCost.merge(t.cost)
		}
		if reviewed {
			dup.ReviewTasks++
			dup.ReviewSessions += int64(len(t.review))
			reviewCost.merge(t.reviewCost)
		}
		if many || reviewed {
			dup.Top = append(dup.Top, contract.WorkReportTask{TaskId: id, Code: t.row.TaskCode, Title: t.row.TaskTitle, State: workTaskState(t.row),
				Sessions: int64(len(t.sessions)), ReviewSessions: int64(len(t.review)), Runs: t.runs, Cost: t.cost.figure()})
		}
	}
	slices.SortFunc(dup.Top, func(a, b contract.WorkReportTask) int {
		return cmp.Or(cmp.Compare(rank(b.Cost.BilledUsd, b.Cost.SubscriptionUsd), rank(a.Cost.BilledUsd, a.Cost.SubscriptionUsd)), cmp.Compare(b.Sessions, a.Sessions), cmp.Compare(a.TaskId, b.TaskId))
	})
	dup.Top, dup.Cost, dup.ReviewCost = workTop(dup.Top, in.top), dupCost.figure(), reviewCost.figure()
	w.DuplicateWork = dup

	w.QuestionChurn = workQuestions(in.questions, in.now)

	stuck := contract.WorkReportStuck{Runs: []contract.WorkReportStuckRun{}}
	for _, p := range in.preparing {
		if age := in.now.Sub(p.Since); age.Hours() > th.stuckHours {
			stuck.Count++
			stuck.Runs = append(stuck.Runs, contract.WorkReportStuckRun{ExecutionId: p.ID, State: p.State, Hours: workHours(age), ProjectId: p.ProjectID,
				Profile: p.ProfileID, HostId: p.HostID, SessionId: p.SessionID})
		}
	}
	stuck.Runs = workTop(stuck.Runs, in.top) // the oldest; count has them all
	w.Stuck = stuck
	for _, x := range in.queue {
		row := contract.WorkReportQueueWait{Source: x.Source, Messages: x.Messages, Started: x.Started}
		if x.Started > 0 { // no run started: no wait measured, never zero
			row.P50Ms, row.P95Ms = ptr(int64(math.Round(x.P50Ms))), ptr(int64(math.Round(x.P95Ms)))
		}
		w.QueueWait = append(w.QueueWait, row)
	}
	out.Waste = w

	// Unit economics and delivery.
	unit := contract.WorkReportUnit{CompletedTasks: in.completed, PreviousCompletedTasks: in.previousCompleted, ByTaskState: byState.rows(),
		PrCost: []contract.WorkReportPrCost{}, OpenedTasks: in.flow.Opened, ClosedTasks: in.flow.Closed, OpenTasks: in.flow.OpenAtEnd,
		PreviousOpenedTasks: in.flow.PreviousOpened, PreviousClosedTasks: in.flow.PreviousClosed, ReviewedTasks: in.flow.Reviewed, ReviewRounds: in.flow.Rounds,
		LostRuns: in.reliability.Lost, ResumedRuns: in.reliability.Resumed, ResumedByPerson: in.reliability.ResumedByPerson,
		StoppedMinutes: int64(math.Round(in.reliability.StoppedMinutes))}
	if in.reliability.Resumed > 0 {
		unit.UnownedP50Ms, unit.UnownedP95Ms = ptr(int64(in.reliability.P50Ms)), ptr(int64(in.reliability.P95Ms))
	}
	if in.reliability.StoppedReason != "" {
		unit.StoppedReason = &in.reliability.StoppedReason
	}
	if in.flow.Reviewed > 0 {
		unit.ReviewRoundsPerTask = ptr(math.Round(float64(in.flow.Rounds)/float64(in.flow.Reviewed)*10) / 10)
	}
	if in.delivery {
		del := workDelivery(in)
		out.Delivery = &del
		unit.MergedPrs = del.MergedPrs
		mid, merged := workReportDeliveryBound(in.mid), map[string]int64{}
		for i, p := range in.prs {
			if p.Merged < mid {
				unit.PreviousMergedPrs++
			} else {
				merged[in.prProjects[i]]++
			}
		}
		if in.prRunsMissing {
			clear(merged)
			out.Notes = append(out.Notes, "unit.prCost is unavailable: the read that links pull requests to runs failed.")
		}
		linked := workLinkedPrs(in)
		for project, n := range merged {
			l := linked[project]
			prs := int64(len(l.prs))
			row := contract.WorkReportPrCost{ProjectId: project, MergedPrs: n, LinkedPrs: prs, UnlinkedPrs: n - prs,
				Cost: l.cost.figure(), PullRequests: make([]contract.WorkReportLinkedPr, 0, len(l.prs))}
			for number, pr := range l.prs {
				rounds := int64(len(pr.rounds))
				row.PullRequests = append(row.PullRequests, contract.WorkReportLinkedPr{
					Number: number, PublisherExecutionIds: workKeys(pr.executions), ReviewRounds: rounds,
				})
				row.ReviewRounds += rounds
			}
			slices.SortFunc(row.PullRequests, func(a, b contract.WorkReportLinkedPr) int { return cmp.Compare(a.Number, b.Number) })
			if prs > 0 {
				row.ReviewRoundsPerLinkedPr = ptr(math.Round(float64(row.ReviewRounds)/float64(prs)*10) / 10)
				if m := l.cost.money(); m != nil && rank(m.BilledUsd, m.SubscriptionUsd) > 0 {
					row.CostPerLinkedPr = divideCents(m, prs)
				}
			}
			unit.PrCost = append(unit.PrCost, row)
		}
		if in.deliveryProblem != "" {
			out.Notes = append(out.Notes, "The delivery history's last refresh failed ("+in.deliveryProblem+"): merged pull requests and delivery may be incomplete.")
		}
		if in.deliveryFrom != "" && in.from.Format("2006-01-02") < in.deliveryFrom {
			out.Notes = append(out.Notes, "The delivery history starts on "+in.deliveryFrom+", inside or after the windows: merged pull requests and delivery before it are not counted.")
		}
		slices.SortFunc(unit.PrCost, func(a, b contract.WorkReportPrCost) int { return cmp.Compare(a.ProjectId, b.ProjectId) })
	} else {
		out.Notes = append(out.Notes, "The delivery history has no record this caller can read: merged pull requests and delivery are not in the report.")
	}
	unit.CostPerCompletedTask = divideCents(deliveredCost.money(), unit.CompletedTasks)
	out.Repricing = repricing
	if repricing.Runs > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d runs have a cost row waiting to be priced again or holding several figures: their cost is in no usd here (repricing has their tokens), so the totals are low by it; spend_summary prices them.", repricing.Runs))
	}
	cc := child.figure()
	out.Notes = append(out.Notes, fmt.Sprintf("Runs, tokens, hours and shares count agent runs only. The cost of totals, byProject, unit, topSessions and duplicateWork also has the paid tool calls: %d in the window, billed %.2f USD (%d of them a lower bound, %d without a USD figure); prCost and the other groups do not. Fleet's own calls are left out: %d, billed %.2f USD (%d a lower bound, %d without a USD figure). A lower bound counts the known part: a part of the usage has no price, or its exact rate is not recorded.",
		callN, cents(calls.metered), calls.atLeast, calls.unpriced-calls.atLeast, ownN, cents(own.metered), own.atLeast, own.unpriced-own.atLeast))
	out.Notes = append(out.Notes, fmt.Sprintf("Measured child agents are their own executions and are left out: %d in the window, billed %.2f USD, subscription list-price value %.2f USD (basis %s, %d unpriced, %d repricing); spend_summary has them.",
		childN, cc.BilledUsd, cc.SubscriptionUsd, cc.Basis, cc.Unpriced, cc.Repricing))
	out.Unit = unit
	return out
}

type workLinked struct {
	prs     map[int64]*workLinkedPr
	sources map[string]bool // tasks, and sessions without a task
	cost    workCost
}

type workLinkedPr struct {
	executions map[string]bool
	rounds     map[string]bool // reviewed heads
}

// workLinkedPrs: per project, the merged pull requests that Fleet's runs published and the agent runs behind them.
func workLinkedPrs(in workReportIn) map[string]workLinked {
	out := map[string]workLinked{}
	for _, r := range in.prRuns {
		if r.ExecutionID == "" {
			continue // an unresolved receipt affects coverage only
		}
		l, ok := out[r.ProjectID]
		if !ok {
			l = workLinked{prs: map[int64]*workLinkedPr{}, sources: map[string]bool{}}
		}
		pr := l.prs[r.Number]
		if pr == nil {
			pr = &workLinkedPr{executions: map[string]bool{}, rounds: map[string]bool{}}
			l.prs[r.Number] = pr
		}
		pr.executions[r.ExecutionID] = true
		if source := firstString(r.TaskID, r.SessionID); source != "" || !in.projectCheck {
			l.sources[source] = true
		}
		if r.ReviewedHead != "" {
			pr.rounds[r.ReviewedHead] = true
		}
		out[r.ProjectID] = l
	}
	for _, r := range in.runs {
		if l, ok := out[r.ProjectID]; ok && r.Kind == "agent_run" && l.sources[firstString(r.TaskID, r.SessionID)] {
			l.cost.add(r)
			out[r.ProjectID] = l
		}
	}
	return out
}

// workQuestions: the operator's questions on top, every kind below.
func workQuestions(rows []db.WorkReportQuestionsRow, now time.Time) contract.WorkReportQuestions {
	kinds := map[string]*contract.WorkReportQuestionKind{}
	oldest := map[string]float64{}
	for _, r := range rows {
		k := kinds[r.Kind]
		if k == nil {
			k = &contract.WorkReportQuestionKind{Kind: r.Kind}
			kinds[r.Kind] = k
		}
		k.Asked, k.PreviousAsked, k.OpenNow = k.Asked+r.Asked, k.PreviousAsked+r.PreviousAsked, k.OpenNow+r.OpenNow
		switch r.State {
		case "withdrawn":
			k.Withdrawn += r.Asked
		case "answered":
			k.Answered += r.Asked
		case "open":
			k.Open += r.Asked
		}
		if r.OldestOpenMs > 0 && (oldest[r.Kind] == 0 || r.OldestOpenMs < oldest[r.Kind]) {
			oldest[r.Kind] = r.OldestOpenMs
		}
	}
	out := contract.WorkReportQuestions{ByKind: []contract.WorkReportQuestionKind{}}
	for kind, k := range kinds {
		if ms := oldest[kind]; ms > 0 {
			k.OldestOpenHours = ptr(workHours(now.Sub(time.UnixMilli(int64(ms)))))
		}
		out.ByKind = append(out.ByKind, *k)
		if kind == "operator_decision" {
			out.Asked, out.Withdrawn, out.OpenNow, out.OldestOpenHours = k.Asked, k.Withdrawn, k.OpenNow, k.OldestOpenHours
		}
	}
	slices.SortFunc(out.ByKind, func(a, b contract.WorkReportQuestionKind) int { return cmp.Compare(a.Kind, b.Kind) })
	return out
}

// workDelivery: the pull requests merged in the window (in.prs also holds the window before), from the delivery
// history's records and its own percentile.
func workDelivery(in workReportIn) contract.WorkReportDelivery {
	out := contract.WorkReportDelivery{Repo: ciOwner + "/" + ciRepo, RefreshedAt: optStr(in.refreshedAt), Stats: []contract.WorkReportStat{}}
	from, until := workReportDeliveryBound(in.mid), workReportDeliveryBound(in.to)
	for _, p := range in.prs {
		if p.Merged >= from && p.Merged < until {
			out.MergedPrs++
			out.QueueRuns, out.QueueRemovals, out.Flakes = out.QueueRuns+p.QueueRuns, out.QueueRemovals+p.QueueRemovals, out.Flakes+p.Flakes
		}
	}
	series := deliveryValues(in.prs, nil, from, until)
	for _, k := range []string{"pr_ci", "queue", "lead"} {
		ms := make([]int64, len(series[k]))
		for i, v := range series[k] {
			ms[i] = v.ms
		}
		slices.Sort(ms)
		out.Stats = append(out.Stats, contract.WorkReportStat{Key: k, N: int64(len(ms)), P50Ms: pctl(ms, .5), P95Ms: pctl(ms, .95)})
	}
	return out
}
