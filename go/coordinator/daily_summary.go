package main

// Daily owner summary (T-FLT-758, docs/design-system/pages/home.md#daily-summary,
// docs/contracts/telegram-cards.md#daily-summary): one read-only coordinator operation shared by Home
// (`daily_summary_view`) and the daily private Telegram digest. It reads existing state (questions, hosts,
// managed accounts, Problems, task deliveries and live-check gaps, and lost/stopped tasks) and creates no
// state of its own.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

const (
	dailySummaryHour       = 9
	dailySummaryMaxActions = 3
	dailySummaryMaxDeliver = 3
	dailySummaryPrefix     = "daily-summary:"
	dailySummaryOverflow   = "/questions?class=only-you&sort=asked"
)

var (
	dailySummaryUUIDRe = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	dailySummarySHARe  = regexp.MustCompile(`(?i)\b[0-9a-f]{40,64}\b`)
	dailySummaryURLRe  = regexp.MustCompile(`https?://\S+`)
)

type dailySummaryOutboxPayload struct {
	Slot        string `json:"slot"`
	WindowStart int64  `json:"windowStart"`
	AsOf        int64  `json:"asOf"`
	Document    bool   `json:"document,omitempty"`
	FileName    string `json:"fileName,omitempty"`
	FullBody    string `json:"fullBody,omitempty"`
}

type dailySummaryBounds struct {
	WindowStart time.Time
	WindowEnd   time.Time
	Loc         *time.Location
}

func init() {
	op("daily_summary_view", dailySummaryView)
}

func dailySummaryView(q *Request, _ *contract.DailySummaryViewRequest) (contract.DailySummaryViewReply, error) {
	var out contract.DailySummaryViewReply
	if q.person == nil || !q.person.Owner {
		return out, fail(403, "Owner access required")
	}
	now := time.Now().UTC()
	settings, err := personSettings(q, q.person.Email)
	if err != nil {
		return out, err
	}
	loc := dailySummaryLocation(settings)
	bounds, err := dailySummaryHomeBounds(q, q.person.Email, now, loc)
	if err != nil {
		return out, err
	}
	return buildDailySummary(q, q.person, settings, bounds, true)
}

func dailySummaryLocation(settings contract.PersonSettings) *time.Location {
	if settings.Timezone != "" {
		if loc, err := time.LoadLocation(settings.Timezone); err == nil {
			return loc
		}
	}
	if n := settings.TelegramNotify; n != nil && n.QuietHours != nil && n.QuietHours.Timezone != "" {
		if loc, err := time.LoadLocation(n.QuietHours.Timezone); err == nil {
			return loc
		}
	}
	return time.UTC
}

// dailySummaryPrevSlot returns yesterday's scheduled 09:00 local slot as the lower bound before the first send.
func dailySummaryPrevSlot(now time.Time, loc *time.Location) time.Time {
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), dailySummaryHour, 0, 0, 0, loc)
	return today.AddDate(0, 0, -1)
}

func dailySummaryLastSent(q *Request, ownerEmail string) (*dailySummaryOutboxPayload, time.Time, error) {
	tp, err := q.db().TelegramPersonGet(q.ctx(), ownerEmail)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && tp.TelegramUserID == 0 {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	row, err := q.db().DailySummaryLastSent(q.ctx(), tp.TelegramUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	var p dailySummaryOutboxPayload
	_ = json.Unmarshal(row.Payload, &p)
	sentAt := row.CreatedAt
	if row.SentAt != nil {
		sentAt = *row.SentAt
	}
	return &p, sentAt, nil
}

// dailySummaryHomeBounds returns the delivery window shown on Home: the last acknowledged daily summary's window
// when one exists, or the due preview window before the first send.
func dailySummaryHomeBounds(q *Request, email string, now time.Time, loc *time.Location) (dailySummaryBounds, error) {
	last, sentAt, err := dailySummaryLastSent(q, email)
	if err != nil {
		return dailySummaryBounds{}, err
	}
	if last != nil && last.WindowStart > 0 && last.AsOf > 0 {
		return dailySummaryBounds{
			WindowStart: time.UnixMilli(last.WindowStart),
			WindowEnd:   time.UnixMilli(last.AsOf),
			Loc:         loc,
		}, nil
	}
	if last != nil && !sentAt.IsZero() {
		return dailySummaryBounds{
			WindowStart: dailySummaryPrevSlot(sentAt, loc),
			WindowEnd:   sentAt,
			Loc:         loc,
		}, nil
	}
	return dailySummaryBounds{
		WindowStart: dailySummaryPrevSlot(now, loc),
		WindowEnd:   now,
		Loc:         loc,
	}, nil
}

// dailySummarySlotTime parses a YYYY-MM-DD slot date into its 09:00 local scheduled time.
func dailySummarySlotTime(slot string, loc *time.Location) (time.Time, bool) {
	d, err := time.ParseInLocation("2006-01-02", slot, loc)
	if err != nil {
		return time.Time{}, false
	}
	return time.Date(d.Year(), d.Month(), d.Day(), dailySummaryHour, 0, 0, 0, loc), true
}

// dailySummarySendBounds returns the delivery window for a new daily Telegram digest at now:
// (previous acknowledged snapshot, now], or (preceding scheduled daily slot for slot, now] for the first send.
func dailySummarySendBounds(q *Request, email, slot string, now time.Time, loc *time.Location) (dailySummaryBounds, error) {
	last, sentAt, err := dailySummaryLastSent(q, email)
	if err != nil {
		return dailySummaryBounds{}, err
	}
	start := dailySummaryPrevSlot(now, loc)
	if slotAt, ok := dailySummarySlotTime(slot, loc); ok {
		start = slotAt.AddDate(0, 0, -1)
	}
	if last != nil && last.AsOf > 0 {
		start = time.UnixMilli(last.AsOf)
	} else if last != nil && !sentAt.IsZero() {
		start = sentAt
	}
	return dailySummaryBounds{
		WindowStart: start,
		WindowEnd:   now,
		Loc:         loc,
	}, nil
}

// dailySummarySection times one section for the Server-Timing header and as a child span of the request, so a
// stored trace shows which section a slow call spent its time in.
func dailySummarySection(q *Request, name string) func() {
	timed := phase(q.ctx(), name)
	_, span := obs.Start(q.ctx(), "daily_summary."+name, obs.KindInternal)
	return func() {
		timed()
		span.End(nil)
	}
}

// buildDailySummary computes the four daily summary sections at one coordinator read boundary.
func buildDailySummary(q *Request, owner *Person, settings contract.PersonSettings, bounds dailySummaryBounds, currentProof bool) (contract.DailySummaryViewReply, error) {
	out := contract.DailySummaryViewReply{
		OwnerActions:  []contract.DailySummaryOwnerAction{},
		Degraded:      []contract.DailySummaryDegraded{},
		Delivered:     contract.DailySummaryDelivered{Count: 0, Rows: []contract.DailySummaryDelivery{}},
		LostOrStopped: []contract.DailySummaryStopped{},
	}
	loc := bounds.Loc
	if loc == nil {
		loc = time.UTC
	}

	// Owner scope: all visible projects minus ignored projects ('-' ignores work outside projects).
	excludedProjects, excludeOutside := projectSplit(settings.Ignored)
	if excludedProjects == nil {
		excludedProjects = []string{}
	}
	var scoped bool
	var projects []string
	includeOutside := q.hubProject == ""
	excludeOutside = excludeOutside || !includeOutside
	if !fullAccess(owner) {
		scoped = true
		recipient := *q
		recipient.person = owner
		var err error
		if projects, err = projectIDs(&recipient); err != nil {
			return out, err
		}
	}

	// 1. Only you
	done := dailySummarySection(q, "owner_actions")
	actions, more, err := dailySummaryOwnerActions(q, owner, scoped, projects, includeOutside, excludedProjects, excludeOutside)
	done()
	if err != nil {
		return out, err
	}
	out.OwnerActions = actions
	out.MoreActions = more

	// 2. Degraded
	done = dailySummarySection(q, "degraded")
	degraded, err := dailySummaryDegraded(q, owner, excludedProjects, excludeOutside, loc)
	done()
	if err != nil {
		return out, err
	}
	out.Degraded = degraded

	// 3. Delivered since the last summary
	done = dailySummarySection(q, "delivered")
	delivered, err := dailySummaryDelivered(q, scoped, projects, includeOutside, excludedProjects, excludeOutside, bounds.WindowStart, bounds.WindowEnd, currentProof)
	done()
	if err != nil {
		return out, err
	}
	out.Delivered = delivered

	// 4. Lost or stopped
	done = dailySummarySection(q, "stopped")
	stopped, err := dailySummaryLostOrStopped(q, scoped, projects, includeOutside, excludedProjects, excludeOutside, bounds, currentProof)
	done()
	if err != nil {
		return out, err
	}
	done = dailySummarySection(q, "replans")
	replans, err := q.db().TaskReviewReplanChanges(q.ctx(), db.TaskReviewReplanChangesParams{
		WindowStart: bounds.WindowStart, WindowEnd: bounds.WindowEnd,
	})
	done()
	if err != nil {
		return out, err
	}
	replanTasks := make(map[string]bool)
	for _, row := range replans {
		project := deref(row.ProjectID)
		if slices.Contains(excludedProjects, project) || scoped && !slices.Contains(projects, project) ||
			project == "" && excludeOutside {
			continue
		}
		if row.Field == remainderField { // told once, not asked
			var told taskRemainder
			if json.Unmarshal(row.Value, &told) == nil {
				lines := told.lines()
				if currentProof {
					for i := range lines {
						lines[i].TaskRef = nonEmptyPtr(told.Parts[i].Carrier)
					}
				}
				stopped = append(stopped, lines...)
			}
			continue
		}
		var replan struct{ Task, Theme, Level, Change string }
		if json.Unmarshal(row.Value, &replan) != nil {
			continue
		}
		if replan.Task == "" || replanTasks[replan.Task] {
			continue
		}
		replanTasks[replan.Task] = true
		line := contract.DailySummaryStopped{
			Title: dailySummaryCleanLine(replan.Task),
			Reason: dailySummaryCleanLine("Review replan · " + firstString(replan.Theme, "repeated Fail rounds") +
				" · " + replan.Level + " · " + replan.Change),
		}
		if ref, ok := strings.CutPrefix(row.Target, "task:"); currentProof && ok {
			line.TaskRef = nonEmptyPtr(ref)
		}
		stopped = append(stopped, line)
	}
	out.LostOrStopped = stopped

	done = dailySummarySection(q, "information")
	information, err := q.db().DailySummaryInformationCount(q.ctx(), db.DailySummaryInformationCountParams{
		Scoped: scoped, Projects: projects, IncludeOutside: includeOutside,
		Excluded: excludedProjects, ExcludeOutside: excludeOutside,
		WindowStart: tsOf(&bounds.WindowStart), WindowEnd: tsOf(&bounds.WindowEnd),
	})
	done()
	if err != nil {
		return out, err
	}
	out.InformationCount = &information

	done = dailySummarySection(q, "work_line")
	flow, err := q.db().WorkReportTaskFlow(q.ctx(), db.WorkReportTaskFlowParams{
		WinFrom: workReportPreviousStart(bounds.WindowStart, bounds.WindowEnd),
		WinMid:  bounds.WindowStart, WinTo: bounds.WindowEnd, ProjectID: optStr(q.hubProject),
	})
	var lu *contract.WorkReportLocalUsage
	if err == nil && q.hubProject == "" && fullAccess(owner) {
		lu, err = readLocalUsage(q, bounds.WindowStart, bounds.WindowEnd, bounds.WindowEnd)
	}
	done()
	if err != nil {
		return out, err
	}
	line := formatDailyWorkLine(flow, lu)
	out.WorkLine = &line

	return out, nil
}

type dailySummaryOwnerEntry struct {
	ID     string
	Action contract.DailySummaryOwnerAction
}

func dailySummaryOwnerEntries(
	q *Request, owner *Person, scoped bool, projects []string, includeOutside bool, excluded []string, excludeOutside bool,
) ([]dailySummaryOwnerEntry, error) {
	finishRows := q.questionListTiming.start(questionListRows)
	rows, err := q.db().DailySummaryOpenQuestions(q.ctx(), db.DailySummaryOpenQuestionsParams{
		OwnerEmail:     owner.Email,
		Scoped:         scoped,
		Projects:       projects,
		IncludeOutside: includeOutside,
		Excluded:       excluded,
		ExcludeOutside: excludeOutside,
		ExcludeSecret:  q.hubProject != "",
	})
	finishRows()
	if err != nil {
		return nil, err
	}
	recipient := *q
	recipient.person = owner
	seen := map[string]bool{}
	all := make([]dailySummaryOwnerEntry, 0, len(rows))
	for _, row := range rows {
		elig, err := questionEligibility(&recipient, row, nil)
		if err != nil {
			return nil, err
		}
		if elig != "" && elig != "eligible" && elig != "rework-only" {
			continue
		}
		text := dailySummaryCleanLine(row.Text)
		if text == "" {
			text = "Answer " + firstString(deref(row.Code), "open question")
		}
		canon := strings.ToLower(strings.TrimSpace(text))
		if seen[canon] {
			continue
		}
		seen[canon] = true
		ref := firstString(deref(row.Code), row.ID)
		all = append(all, dailySummaryOwnerEntry{
			ID: row.ID,
			Action: contract.DailySummaryOwnerAction{
				Text: text,
				Href: "/questions/" + url.PathEscape(ref),
			},
		})
	}
	return all, nil
}

func dailySummaryOwnerActions(
	q *Request, owner *Person, scoped bool, projects []string, includeOutside bool, excluded []string, excludeOutside bool,
) ([]contract.DailySummaryOwnerAction, *contract.DailySummaryMoreActions, error) {
	entries, err := dailySummaryOwnerEntries(q, owner, scoped, projects, includeOutside, excluded, excludeOutside)
	if err != nil {
		return nil, nil, err
	}
	all := make([]contract.DailySummaryOwnerAction, len(entries))
	for i, e := range entries {
		all[i] = e.Action
	}
	if len(all) <= dailySummaryMaxActions {
		return all, nil, nil
	}
	return all[:dailySummaryMaxActions], &contract.DailySummaryMoreActions{
		Count: int64(len(all) - dailySummaryMaxActions),
		Href:  dailySummaryOverflow,
	}, nil
}

// dailySummaryOwnerQuestionIDs returns the ordered canonical owner-only question IDs for the caller,
// shared between daily_summary_view and questions_list(ownerOnly: true).
func dailySummaryOwnerQuestionIDs(q *Request, projectIDsFilter, excludeProjectIDs []string) ([]string, error) {
	if q.person == nil {
		return nil, nil
	}
	settings, err := personSettings(q, q.person.Email)
	if err != nil {
		return nil, err
	}
	mergedIgnored := append([]string{}, settings.Ignored...)
	for _, id := range excludeProjectIDs {
		if !slices.Contains(mergedIgnored, id) {
			mergedIgnored = append(mergedIgnored, id)
		}
	}
	excluded, excludeOutside := projectSplit(mergedIgnored)
	if excluded == nil {
		excluded = []string{}
	}
	var scoped bool
	var projects []string
	includeOutside := true
	if len(projectIDsFilter) > 0 {
		scoped = true
		projects, includeOutside = projectSplit(projectIDsFilter)
	} else if !fullAccess(q.person) {
		scoped = true
		if projects, err = projectIDs(q); err != nil {
			return nil, err
		}
	}
	entries, err := dailySummaryOwnerEntries(q, q.person, scoped, projects, includeOutside, excluded, excludeOutside)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	return ids, nil
}

type dailySummaryDegradedState struct {
	hostIDs       []string
	hosts         map[string]hostRecord
	persistedSeen map[string]float64
	readiness     map[string][]contract.HostReadinessEntry
	accounts      []db.ManagedAccount
}

// loadDailySummaryDegradedState reads only the host, observation and account state needed for the
// Daily Summary degraded section, avoiding full dispatch context (memory percentiles and quota history).
func loadDailySummaryDegradedState(q *Request) (*dailySummaryDegradedState, error) {
	hs, err := hostsLive(q)
	if err != nil {
		return nil, err
	}
	s := &dailySummaryDegradedState{
		hosts:         make(map[string]hostRecord, len(hs)),
		persistedSeen: make(map[string]float64, len(hs)),
		readiness:     map[string][]contract.HostReadinessEntry{},
	}
	for _, h := range hs {
		if !h.executes() {
			continue
		}
		s.hostIDs = append(s.hostIDs, h.ID)
		s.hosts[h.ID] = h
	}
	hostObservations, err := q.db().HostObservations(q.ctx())
	if err != nil {
		return nil, err
	}
	for _, r := range hostObservations {
		var o hostSeen
		if err := lenientDecode(r.Payload, &o); err != nil {
			return nil, err
		}
		s.persistedSeen[r.ID] = timeMs(r.LastSeenAt)
		if len(o.Readiness) > 0 {
			s.readiness[r.ID] = o.Readiness
		}
	}
	accounts, err := q.db().AccountRows(q.ctx())
	if err != nil {
		return nil, err
	}
	s.accounts = accounts
	return s, nil
}

func dailySummaryDegraded(q *Request, owner *Person, ignored []string, excludeOutside bool, loc *time.Location) ([]contract.DailySummaryDegraded, error) {
	k, err := loadDailySummaryDegradedState(q)
	if err != nil {
		return nil, err
	}
	targets := make([]string, 0, len(k.hostIDs)+len(k.accounts))
	for _, id := range k.hostIDs {
		targets = append(targets, "host:"+id)
	}
	for _, acc := range k.accounts {
		targets = append(targets, "account:"+acc.ID)
	}
	auditOnset := map[string]time.Time{}
	if len(targets) > 0 {
		changes, err := q.db().BalanceSettingChanges(q.ctx(), targets)
		if err != nil {
			return nil, err
		}
		for _, ch := range changes {
			if ch.Field == "intake" {
				if prev, ok := auditOnset[ch.Target]; !ok || ch.At.Before(prev) {
					auditOnset[ch.Target] = ch.At
				}
			}
		}
	}
	problems, err := q.db().DailySummaryDegradedProblems(q.ctx())
	if err != nil {
		return nil, err
	}
	problemOnsetByHost := map[string]time.Time{}
	for _, p := range problems {
		if p.ProjectID != nil && slices.Contains(ignored, *p.ProjectID) {
			continue
		}
		if host := dailySummaryProblemHost(p.Cause); host != "" {
			if prev, ok := problemOnsetByHost[host]; !ok || p.OpenedAt.Before(prev) {
				problemOnsetByHost[host] = p.OpenedAt
			}
		}
	}

	out := []contract.DailySummaryDegraded{}
	seen := map[string]bool{}
	add := func(work string, onset time.Time) {
		work = dailySummaryCleanLine(work)
		if work == "" {
			return
		}
		key := strings.ToLower(work)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, contract.DailySummaryDegraded{
			Work:  work,
			Since: dailySummaryFormatSince(onset, loc),
		})
	}

	checkoutProjects := map[string]bool{}
	for _, entries := range k.readiness {
		for _, entry := range entries {
			if entry.Check == readinessCheckWorktreeWrite && entry.State == contract.ReadinessProbeStateFailed {
				checkoutProjects[deref(entry.Project)] = true
			}
		}
	}
	delete(checkoutProjects, "")
	activeCheckouts := dailySummaryActiveHostCheckouts(q, checkoutProjects)
	nowMillis := nowMs()
	hostOnlineMap := map[string]bool{}
	degradedHosts := map[string]bool{}
	for _, id := range k.hostIDs {
		host := k.hosts[id]
		if host.ProjectID == nil && q.hubProject != "" ||
			host.ProjectID != nil && (slices.Contains(ignored, *host.ProjectID) || !mayAccessProjectID(owner, *host.ProjectID)) {
			continue
		}
		online := float64(nowMillis)-q.app.placementHostSeen(k.persistedSeen, id) < onlineMs
		hostOnlineMap[id] = online
		if !online {
			degradedHosts[id] = true
			add(id+" is offline", problemOnsetByHost[id])
			continue
		}
		if balanceIntake(host.Intake) == "out" {
			degradedHosts[id] = true
			onset := auditOnset["host:"+id]
			if onset.IsZero() {
				onset = problemOnsetByHost[id]
			}
			add(id+" takes no work", onset)
		}
		for _, entry := range k.readiness[id] {
			// Project browser grants and worker isolation diagnostics are reported through their own surfaces.
			if entry.State != contract.ReadinessProbeStateFailed ||
				entry.Check == contract.ReadinessCheckBrowserGrant || entry.Check == contract.ReadinessCheckWorkerScope {
				continue
			}
			if entry.Project != nil && (slices.Contains(ignored, *entry.Project) || !mayAccessProjectID(owner, *entry.Project)) {
				continue
			}
			if entry.Project == nil && excludeOutside {
				continue
			}
			if entry.Check == readinessCheckWorktreeWrite && entry.Project != nil && *entry.Project != "" {
				if activeCheckouts.isStale(id, *entry.Project, worktreeCheckoutKey(deref(entry.Target))) {
					continue // skip stale poll entry for a removed or replaced project/checkout target
				}
			}
			degradedHosts[id] = true
			// Preserve the exact restriction scope (project, harness, account binding, checkout target) and
			// use only the probe's own onset timestamp — never borrow an unrelated problem's onset.
			parts := nonEmptyStrings(deref(entry.Project), deref(entry.Harness), deref(entry.Account), deref(entry.Target))
			scope := strings.Join(parts, " ")
			if scope == "" {
				scope = entry.Check
			}
			workKind := "work"
			if strings.Contains(strings.ToLower(entry.Check), "write") || strings.Contains(strings.ToLower(entry.Check), "worktree") {
				workKind = "write work"
			}
			var onset time.Time
			if entry.Since != nil && *entry.Since > 0 {
				onset = time.UnixMilli(*entry.Since)
			}
			add(fmt.Sprintf("%s takes no %s %s", id, scope, workKind), onset)
		}
	}
	for _, acc := range k.accounts {
		if acc.ProjectID == nil && q.hubProject != "" ||
			acc.ProjectID != nil && (slices.Contains(ignored, *acc.ProjectID) || !mayAccessProjectID(owner, *acc.ProjectID)) {
			continue
		}
		if balanceIntake(acc.Intake) == "out" {
			label := firstString(deref(acc.Name), acc.ID)
			work := label + " takes no work"
			if h := deref(acc.Harness); h != "" {
				work = fmt.Sprintf("%s takes no %s work", label, h)
			}
			add(work, auditOnset["account:"+acc.ID])
		}
	}
	for _, p := range problems {
		if p.ProjectID != nil && (slices.Contains(ignored, *p.ProjectID) || !mayAccessProjectID(owner, *p.ProjectID)) {
			continue
		}
		// If a host problem names a registered host that is currently online, in intake, and has no failed readiness probe,
		// skip it unless it's a host-reported disk/capacity or external readiness problem.
		if h := dailySummaryProblemHost(p.Cause); h != "" {
			if online, known := hostOnlineMap[h]; known && online && !degradedHosts[h] && !strings.Contains(p.Cause, ":disk") && !strings.Contains(p.Cause, ":readiness") {
				continue
			}
		}
		add(p.Text, p.OpenedAt)
	}
	return out, nil
}

type dailySummaryCheckoutIndex struct {
	allFailed bool
	failed    map[string]bool // existing projects whose settings failed to load (fail open)
	active    map[string]bool // "host|project|checkoutKey" for successfully loaded projects
}

func (idx dailySummaryCheckoutIndex) isStale(hostID, projectID, checkoutKey string) bool {
	if idx.allFailed || projectID == "" || idx.failed[projectID] {
		return false
	}
	return !idx.active[hostID+"|"+projectID+"|"+checkoutKey]
}

func dailySummaryActiveHostCheckouts(q *Request, projects map[string]bool) dailySummaryCheckoutIndex {
	idx := dailySummaryCheckoutIndex{
		failed: map[string]bool{},
		active: map[string]bool{},
	}
	if len(projects) == 0 {
		return idx
	}
	ids, err := projectIDs(q)
	if err != nil {
		idx.allFailed = true
		return idx
	}
	for _, p := range ids {
		if !projects[p] {
			continue
		}
		d, err := projectContext(q, p)
		if err != nil {
			idx.failed[p] = true
			continue
		}
		st, _, err := projectSettings(d)
		if err != nil {
			idx.failed[p] = true
			continue
		}
		cfg := agentView[runSettings](st)
		for _, env := range cfg.Environments {
			if env.HostID == "" {
				continue
			}
			idx.active[env.HostID+"|"+p+"|"+worktreeCheckoutKey(env.CheckoutPath)] = true
		}
	}
	return idx
}

func nonEmptyStrings(xs ...string) []string {
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if s := strings.TrimSpace(x); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func dailySummaryProblemHost(cause string) string {
	parts := strings.Split(cause, ":")
	if len(parts) >= 3 && parts[0] == "problem" && parts[1] == "host" {
		return parts[2]
	}
	if len(parts) >= 2 && parts[0] == "host" {
		return parts[1]
	}
	return ""
}

func dailySummaryDelivered(
	q *Request, scoped bool, projects []string, includeOutside bool, excluded []string, excludeOutside bool, windowStart, windowEnd time.Time, currentProof bool,
) (contract.DailySummaryDelivered, error) {
	var legacyCompletionCutoff *time.Time
	if currentProof {
		legacyCompletionCutoff = &taskOutcomeSince
	}
	rows, err := q.db().DailySummaryDeliveredTasks(q.ctx(), db.DailySummaryDeliveredTasksParams{
		LegacyCompletionCutoff: tsOf(legacyCompletionCutoff),
		Scoped:                 scoped,
		Projects:               projects,
		IncludeOutside:         includeOutside,
		Excluded:               excluded,
		ExcludeOutside:         excludeOutside,
		WindowStart:            tsOf(&windowStart),
		WindowEnd:              tsOf(&windowEnd),
	})
	if err != nil {
		return contract.DailySummaryDelivered{}, err
	}
	var outcomes map[string]contract.TaskOutcomeFacts
	if currentProof {
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			if row.CreatedAt.After(taskOutcomeSince) {
				ids = append(ids, row.ID)
			}
		}
		outcomes, err = taskOutcomes(q, ids)
		if err != nil {
			return contract.DailySummaryDelivered{}, err
		}
	}
	out := contract.DailySummaryDelivered{
		Rows: make([]contract.DailySummaryDelivery, 0, min(dailySummaryMaxDeliver, len(rows))),
	}
	for _, row := range rows {
		unproven, notChecked := row.Unproven, false
		if currentProof && row.CreatedAt.After(taskOutcomeSince) {
			outcome := outcomes[row.ID]
			if outcome.State != "delivered" {
				continue
			}
			notChecked = deref(outcome.Proof) == "not_checked"
			unproven = deref(outcome.Proof) != "proven" && !notChecked
		}
		out.Count++
		if len(out.Rows) == dailySummaryMaxDeliver {
			continue
		}
		item := contract.DailySummaryDelivery{Title: firstString(dailySummaryCleanLine(row.Title), row.Code, "Delivered task")}
		if unproven {
			item.Unproven = ptr(true)
		}
		if notChecked {
			item.NotChecked = ptr(true)
		}
		out.Rows = append(out.Rows, item)
	}
	return out, nil
}

func dailySummaryLostOrStopped(
	q *Request, scoped bool, projects []string, includeOutside bool, excluded []string, excludeOutside bool, bounds dailySummaryBounds, browserLinks bool,
) ([]contract.DailySummaryStopped, error) {
	rows, err := q.db().DailySummaryLostOrStoppedTasks(q.ctx(), db.DailySummaryLostOrStoppedTasksParams{
		Scoped:         scoped,
		Projects:       projects,
		IncludeOutside: includeOutside,
		Excluded:       excluded,
		ExcludeOutside: excludeOutside,
		WindowStart:    tstz(bounds.WindowStart), WindowEnd: tstz(bounds.WindowEnd),
	})
	if err != nil {
		return nil, err
	}
	out := make([]contract.DailySummaryStopped, 0, len(rows))
	for _, row := range rows {
		title := dailySummaryCleanLine(row.Title)
		if title == "" {
			title = firstString(row.Code, "Task")
		}
		reason := "Lost"
		switch row.State {
		case "paused":
			reason = "Paused"
		case "waiting":
			reason = "Waiting for stopped " + firstString(row.StoppedAddressee, "addressee")
		}
		line := contract.DailySummaryStopped{Title: title, Reason: reason}
		if browserLinks {
			line.TaskRef = ptr(firstString(row.Code, row.ID))
		}
		out = append(out, line)
	}
	return out, nil
}

func dailySummaryFormatSince(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return "Start time unknown"
	}
	return t.In(loc).Format("2 Jan")
}

// dailySummaryCleanLine extracts the first clean plain-language line without raw UUIDs, commit SHAs or URLs.
func dailySummaryCleanLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = dailySummaryURLRe.ReplaceAllString(s, "")
	s = dailySummaryUUIDRe.ReplaceAllString(s, "")
	s = dailySummarySHARe.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, ".:;,- ")
	if r := []rune(s); len(r) > 160 {
		s = strings.TrimSpace(string(r[:157])) + "…"
	}
	return s
}
