// CI half of the Runners screen: GitHub Actions jobs in flight and queued, the self-hosted runners and the CI minutes
// spent today per runner type, read server side through githubRead (github.go), never from browsers.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// ciRepo: the repository whose CI the screen shows, and the project its keyed reads are made for.
const ciOwner, ciRepo, ciProject = "taskqorg", "fleet", "fleet"

type ciJob struct {
	observedAt  time.Time
	ID          int64    `json:"id"`
	RunID       int64    `json:"run_id"`
	RunAttempt  int64    `json:"run_attempt"`
	Name        string   `json:"name"`
	WorkflowRun string   `json:"workflow_name"`
	Status      string   `json:"status"`
	Conclusion  *string  `json:"conclusion"`
	URL         string   `json:"html_url"`
	Labels      []string `json:"labels"`
	RunnerID    int64    `json:"runner_id"`
	RunnerName  *string  `json:"runner_name"`
	RunnerGroup *string  `json:"runner_group_name"`
	CreatedAt   string   `json:"created_at"`
	StartedAt   string   `json:"started_at"`
	CompletedAt *string  `json:"completed_at"`

	Steps []releaseWorkflowStep `json:"steps"`
}

// ciDone: jobs of completed runs, which never change, so each run's jobs are read once per coordinator process.
// Keyed by run id and attempt (a re-run keeps the id); entries of runs no longer listed today are dropped.
type ciRunKey struct{ id, attempt int64 }

var (
	ciMu       sync.Mutex
	ciDone     = map[ciRunKey][]ciJob{}
	ciLastFill time.Time // keyless: when new completed runs were last read
)

// ciGeneric: labels that do not name a runner.
var ciGeneric = map[string]bool{"self-hosted": true, "linux": true, "windows": true, "macos": true, "x64": true, "arm64": true, "ARM64": true, "X64": true}

// ciRunner: a job's runner type: the runner's name for a self-hosted one, else its first label (ubuntu-latest).
func ciRunner(j ciJob) (string, bool) {
	hosted := j.RunnerGroup != nil && *j.RunnerGroup == "GitHub Actions"
	if !hosted && j.RunnerName != nil && *j.RunnerName != "" {
		return *j.RunnerName, false
	}
	for _, l := range j.Labels {
		if l == "self-hosted" { // queued for a self-hosted runner: name it by its first routing label (fleet-pds18)
			for _, x := range j.Labels {
				if !ciGeneric[x] {
					return x, false
				}
			}
			return l, false
		}
	}
	if len(j.Labels) > 0 {
		return j.Labels[0], true
	}
	if hosted { // no labels: GitHub names each hosted machine ("GitHub Actions 7"), so group them
		return "GitHub-hosted", true
	}
	if j.RunnerGroup != nil && *j.RunnerGroup != "" {
		return *j.RunnerGroup, hosted
	}
	return "unknown", true
}

func ciMs(s string) *float64 {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.IsZero() || t.Year() < 2000 {
		return nil
	}
	ms := float64(t.UnixMilli())
	return &ms
}

// ciRun: the fields of a GitHub workflow run the pass reads.
type ciRun struct {
	ID         *float64 `json:"id"`
	RunAttempt float64  `json:"run_attempt"`
	Status     string   `json:"status"`
	Conclusion *string  `json:"conclusion"`
	Event      string   `json:"event"`
	HeadBranch string   `json:"head_branch"`
	Path       string   `json:"path"`
	CreatedAt  string   `json:"created_at"`
}

// source: where a run comes from in words, for the row of a failed job.
func (r ciRun) source() *string {
	switch {
	case r.Event == "pull_request":
		return ptr("pull request")
	case r.Event == "merge_group":
		return ptr("merge queue")
	case r.Event == "push" && r.HeadBranch == "main":
		return ptr("main")
	}
	return nil
}

// stopped: a cancelled run or job that is no result. Only a pull request's run is cancelled by a newer push (ci.yml),
// and a run started by hand is stopped by hand. On main and in the merge queue "cancelled" is how GitHub ends a job
// that passed its time limit, so there it is a failure.
func (r ciRun) stopped(conclusion string) bool {
	return conclusion == "cancelled" && (r.Event == "pull_request" || r.Event == "workflow_dispatch")
}

// ciSummaryJob only repeats the results of the Go build, Go tests and both smoke jobs (ci.yml).
const ciSummaryJob = "go"

// ciFailedShown: the failed jobs worth a row. A stopped run (ciRun.stopped) is no failure, though its summary job
// says "failure"; and the summary job is left out when one of its parts tells the cause, so no failure counts twice.
func ciFailedShown(failed []contract.CiJob, cancelled map[int64]bool) []contract.CiJob {
	parts := map[int64]bool{}
	for _, j := range failed {
		parts[j.RunId] = parts[j.RunId] || j.Name != ciSummaryJob
	}
	return slices.DeleteFunc(failed, func(j contract.CiJob) bool {
		return cancelled[j.RunId] || j.Name == ciSummaryJob && parts[j.RunId]
	})
}

// Finished checks per hour, for the Delivery chart (owner, 29 December 2026: more errors than usual must show).
// The pass already lists the 100 newest runs; each run of the checks workflow is kept here by the hour it started,
// with its last conclusion. An hour is written once, as one delivery_sample row {"checks": {...}}, when it is over,
// the listings covered it without a gap and all its runs have ended; a stopped run (ciRun.stopped) is not counted.
// An hour that was not seen completely gets no row and is drawn empty, never as zero. Rows leave with the samples
// (7 days). ciHours is what is stored, read once at a start.
type ciSeenRun struct {
	created      time.Time
	done, failed bool
	counted      bool
}

type ciHourCount struct {
	Passed int64 `json:"passed"`
	Failed int64 `json:"failed"`
}

var (
	ciSeen        = map[int64]ciSeenRun{}
	ciCoveredFrom time.Time // every run started since then was listed
	ciListedAt    time.Time // when the runs were last listed
	ciHours       map[time.Time]ciHourCount
)

const ciListPage = 100 // runs_recent: per_page

// ciNoteRuns takes one listing (newest first, all workflows, started on or after dayStart) and returns the hours that
// are now complete and not stored.
func ciNoteRuns(runs []ciRun, dayStart, now time.Time) map[time.Time]ciHourCount {
	from := dayStart // a full page reaches back only to its oldest run
	for i, r := range runs {
		created, err := time.Parse(time.RFC3339, r.CreatedAt)
		if err != nil || r.ID == nil {
			continue
		}
		if len(runs) >= ciListPage && (i == 0 || created.Before(from)) {
			from = created
		}
		if strings.HasSuffix(r.Path, "/"+deliveryWorkflow) {
			conclusion := deref(r.Conclusion)
			failed := failedRequiredCI(conclusion) || conclusion == "cancelled" && !r.stopped(conclusion)
			ciSeen[int64(*r.ID)] = ciSeenRun{created.UTC(), r.Status == "completed", failed, failed || conclusion == "success"}
		}
	}
	if ciCoveredFrom.IsZero() || from.After(ciListedAt) { // runs started between the two listings were never seen
		ciCoveredFrom = from
	}
	ciListedAt = now
	open, counts := map[time.Time]bool{}, map[time.Time]ciHourCount{}
	for id, r := range ciSeen {
		hour := r.created.Truncate(time.Hour)
		if now.Sub(r.created) > 48*time.Hour {
			delete(ciSeen, id)
			continue
		}
		c := counts[hour]
		switch {
		case !r.done:
			open[hour] = true
		case r.failed:
			c.Failed++
		case r.counted:
			c.Passed++
		}
		counts[hour] = c
	}
	// Runs older than 48 hours are forgotten above, so an hour older than 47 is no longer judged. An hour is judged
	// five minutes after its end: GitHub may list a run some seconds late.
	covered, out := ciCoveredFrom, map[time.Time]ciHourCount{}
	if oldest := now.Add(-47 * time.Hour); covered.Before(oldest) {
		covered = oldest
	}
	for hour := covered.Truncate(time.Hour); !hour.Add(time.Hour + 5*time.Minute).After(now); hour = hour.Add(time.Hour) {
		if _, stored := ciHours[hour]; !stored && !hour.Before(covered) && !open[hour] {
			out[hour] = counts[hour]
		}
	}
	return out
}

// ciStoreHours loads the stored hours once and writes the new complete ones.
func ciStoreHours(ctx context.Context, a *App, runs []ciRun, dayStart, now time.Time) error {
	ciMu.Lock()
	loaded := ciHours != nil
	ciMu.Unlock()
	if !loaded {
		stored := map[time.Time]ciHourCount{}
		if err := a.store.Read(ctx, nil, func(q *Request) error {
			rows, err := q.db().DeliverySampleChecks(q.ctx(), db.DeliverySampleChecksParams{ProjectID: ciProject, Since: now.Add(-8 * 24 * time.Hour)})
			for _, r := range rows {
				var p struct {
					Checks ciHourCount `json:"checks"`
				}
				if json.Unmarshal(r.Payload, &p) == nil {
					stored[r.At.UTC()] = p.Checks
				}
			}
			return err
		}); err != nil {
			return err
		}
		ciMu.Lock()
		if ciHours == nil {
			ciHours = stored
		}
		ciMu.Unlock()
	}
	ciMu.Lock()
	fresh := ciNoteRuns(runs, dayStart, now)
	ciMu.Unlock()
	if len(fresh) == 0 {
		return nil
	}
	repo := ciOwner + "/" + ciRepo
	if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for hour, c := range fresh {
			if err := q.db().DeliverySampleAdd(q.ctx(), db.DeliverySampleAddParams{ProjectID: ciProject, Repo: &repo, At: hour,
				Payload: jsonBytes(map[string]ciHourCount{"checks": c})}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	ciMu.Lock()
	for hour, c := range fresh {
		ciHours[hour] = c
	}
	ciMu.Unlock()
	return nil
}

// ciChecksIn: the stored hours on a chart's buckets.
func ciChecksIn(from time.Time, bucket time.Duration, buckets int) []contract.LiveDeliveryChecks {
	ciMu.Lock()
	defer ciMu.Unlock()
	by := map[int64]contract.LiveDeliveryChecks{}
	for hour, c := range ciHours {
		if i := int64(hour.Sub(from) / bucket); !hour.Before(from) && i < int64(buckets) {
			by[i] = contract.LiveDeliveryChecks{Index: i, Passed: by[i].Passed + c.Passed, Failed: by[i].Failed + c.Failed}
		}
	}
	out := make([]contract.LiveDeliveryChecks, 0, len(by))
	for _, c := range by {
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b contract.LiveDeliveryChecks) int { return cmp.Compare(a.Index, b.Index) })
	return out
}

// ciListDay: the day the listing starts at. Two hours into a new day it still starts at yesterday, so the last hours
// of a day are seen to their end.
func ciListDay(now time.Time) time.Time { return now.Add(-2 * time.Hour).Truncate(24 * time.Hour) }

// ciChecksEvery: how often the runs are listed when nobody looks at Live. A busy hour has over 150 runs of all
// workflows and one listing holds 100, so three listings an hour keep it without a gap (72 reads a day).
const ciChecksEvery = 20 * time.Minute

// ciChecksOnly lists the runs once for the hourly counts, when nobody looks at Live and the full pass sleeps.
func ciChecksOnly(ctx context.Context, a *App) error {
	now := time.Now().UTC()
	b, _, err := githubRead(ctx, a, ciProject, "runs_recent", map[string]string{"owner": ciOwner, "repo": ciRepo, "date": ciListDay(now).Format(time.DateOnly)})
	var r struct {
		Runs []ciRun `json:"workflow_runs"`
	}
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil || r.Runs == nil {
		return err
	}
	return ciStoreHours(ctx, a, r.Runs, ciListDay(now), now)
}

// ciLast: the last pass (ciPass), which executions_ci serves; nil before the first one ends.
type ciSnapshot struct {
	contract.ExecutionsCiReply
	byID map[int64]ciJob
}

var (
	ciLastMu   sync.Mutex
	ciLast     *ciSnapshot
	ciViewedAt time.Time // the pass reads GitHub only while someone looks (keyed reads mint a token and record a call)
	ciOff      bool
)

func executionsCI(q *Request, _ *contract.ExecutionsCiRequest) (contract.ExecutionsCiReply, error) {
	// Keyed reads are made for ciProject: only a caller who may see that project gets them.
	if !mayAccessProjectID(q.person, ciProject) && q.person != nil {
		return contract.ExecutionsCiReply{}, fail(404, "Unknown project")
	}
	ciLastMu.Lock()
	defer ciLastMu.Unlock()
	ciViewedAt = time.Now()
	if ciLast == nil {
		p := "first CI read still running"
		if ciOff {
			p = "CI reads are off (FLEET_RUNNERS_CI_TICK_MS=0)"
		}
		return contract.ExecutionsCiReply{ServerNow: time.Now().UnixMilli(), Jobs: []contract.CiJob{}, MinutesToday: []contract.CiMinutes{}, Problems: []string{p}}, nil
	}
	return ciLast.ExecutionsCiReply, nil
}

// ciPass reads GitHub once (background, every FLEET_RUNNERS_CI_TICK_MS) and keeps the reply for executions_ci.
func ciPass(ctx context.Context, a *App, first bool) error {
	ciLastMu.Lock()
	idle := !first && time.Since(ciViewedAt) > 10*time.Minute
	ciLastMu.Unlock()
	if idle {
		// Without a viewer only the hourly counts go on.
		ciMu.Lock()
		due := time.Since(ciListedAt) >= ciChecksEvery
		ciMu.Unlock()
		if !due {
			return nil
		}
		return ciChecksOnly(ctx, a)
	}
	r, err := ciRead(ctx, a)
	ciLastMu.Lock()
	defer ciLastMu.Unlock()
	if err != nil {
		// The last good pass stays, marked: jobs shown as running may have ended since.
		if ciLast != nil {
			stale := *ciLast
			stale.Problems = append(append([]string{}, stale.Problems...), "CI read failed, showing the pass of "+time.UnixMilli(stale.ServerNow).UTC().Format("15:04")+" UTC: "+err.Error())
			ciLast = &stale
		}
		return err
	}
	ciLast = &r
	return nil
}

func ciRead(ctx context.Context, a *App) (ciSnapshot, error) {
	args := func(kv ...string) map[string]string {
		m := map[string]string{"owner": ciOwner, "repo": ciRepo}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	problems := []string{}
	var keyed bool
	runsOf := func(readCtx context.Context, tool string, kv ...string) []ciRun {
		b, k, err := githubRead(readCtx, a, ciProject, tool, args(kv...))
		keyed = keyed || k
		var r struct {
			Runs []ciRun `json:"workflow_runs"`
		}
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err != nil {
			problems = append(problems, err.Error())
		}
		return r.Runs
	}
	jobsOf := func(id, attempt int64) ([]ciJob, error) {
		var observed time.Time
		readCtx := context.WithValue(ctx, forgeReadAtKey{}, &observed)
		tool, params := "run_jobs", args("run_id", strconv.FormatInt(id, 10))
		if attempt > 0 {
			tool = "run_attempt_jobs"
			params["attempt"] = strconv.FormatInt(attempt, 10)
		}
		b, k, err := githubRead(readCtx, a, ciProject, tool, params)
		keyed = keyed || k
		var r struct {
			Jobs []ciJob `json:"jobs"`
		}
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		for i := range r.Jobs {
			r.Jobs[i].observedAt = observed
		}
		return r.Jobs, err
	}
	// prefetch: the jobs of several runs, read one after another in this background pass (at most the active runs and
	// 20 completed ones a pass).
	type jobsReply struct {
		jobs []ciJob
		err  error
	}
	prefetch := func(ids []int64, attempts map[int64]int64) map[int64]jobsReply {
		out := map[int64]jobsReply{}
		for _, id := range ids {
			js, err := jobsOf(id, attempts[id])
			out[id] = jobsReply{js, err}
		}
		return out
	}
	now := time.Now().UTC()
	today := now.Format("2006-01-02")
	runIDs := func(rs []ciRun) []int64 {
		out := []int64{}
		for _, r := range rs {
			if r.ID != nil {
				out = append(out, int64(*r.ID))
			}
		}
		return out
	}
	runID := func(r ciRun) int64 {
		if r.ID == nil {
			return 0
		}
		return int64(*r.ID)
	}
	pollCtx := forgePollContext(ctx, "github.com", ciOwner+"/"+ciRepo)
	active := append(runIDs(runsOf(pollCtx, "runs_in_progress")), runIDs(runsOf(pollCtx, "runs_queued"))...)
	recent := runsOf(ctx, "runs_recent", "date", ciListDay(now).Format(time.DateOnly))
	if recent != nil {
		if err := ciStoreHours(ctx, a, recent, ciListDay(now), now); err != nil {
			problems = append(problems, "Hourly check counts not stored: "+err.Error())
		}
	}
	// The rest of this pass is about today, as before.
	recent = slices.DeleteFunc(recent, func(r ciRun) bool { return r.CreatedAt != "" && r.CreatedAt < today })
	jobs := []contract.CiJob{}
	failedJobs := []contract.CiJob{}
	byID := map[int64]ciJob{}
	runOf, cancelled := map[int64]ciRun{}, map[int64]bool{}
	for _, run := range recent {
		runOf[runID(run)] = run
		cancelled[runID(run)] = run.stopped(deref(run.Conclusion))
	}
	record := func(j ciJob) {
		if runOf[j.RunID].stopped(deref(j.Conclusion)) {
			cancelled[j.RunID] = true
		}
		name, hosted := ciRunner(j)
		row := contract.CiJob{Id: j.ID, RunId: j.RunID, Workflow: j.WorkflowRun, Name: j.Name, Status: j.Status, Url: j.URL,
			Runner: name, Hosted: hosted, RunnerName: j.RunnerName, CreatedAt: ciMs(j.CreatedAt), StartedAt: ciMs(j.StartedAt),
			EndedAt: ciMs(deref(j.CompletedAt)), Conclusion: j.Conclusion, Source: runOf[j.RunID].source()}
		if j.RunAttempt > 0 {
			row.RunAttempt = &j.RunAttempt
		}
		if j.Status != "completed" {
			jobs = append(jobs, row)
		} else if failedRequiredCI(deref(j.Conclusion)) {
			failedJobs = append(failedJobs, row)
		}
		byID[j.ID] = j
	}
	type acc struct {
		minutes float64
		jobs    int
		hosted  bool
	}
	minutes := map[string]*acc{}
	count := func(j ciJob) {
		if j.Status != "in_progress" && j.Status != "completed" || j.RunnerName == nil || *j.RunnerName == "" {
			return // queued (waiting is not runner time), or skipped or cancelled before a runner took it: no runner, no minutes
		}
		start, _ := time.Parse(time.RFC3339, j.StartedAt)
		if start.IsZero() || start.Before(now.Truncate(24*time.Hour)) {
			return
		}
		end := now
		if j.CompletedAt != nil {
			if t, err := time.Parse(time.RFC3339, *j.CompletedAt); err == nil && !t.IsZero() {
				end = t
			}
		}
		name, hosted := ciRunner(j)
		if minutes[name] == nil {
			minutes[name] = &acc{hosted: hosted}
		}
		minutes[name].minutes += max(0, end.Sub(start).Minutes()) // a skipped job can end a second before its recorded start
		minutes[name].jobs++
	}
	seen := map[int64]bool{}
	uniq := []int64{}
	for _, id := range active {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	got := prefetch(uniq, nil)
	for _, id := range uniq {
		js, err := got[id].jobs, got[id].err
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		for _, j := range js {
			count(j)
			record(j)
		}
	}
	// Completed runs of today: their jobs count toward minutes, read once each. Without a key at most 20 new runs per
	// 5 minutes; the rest fill in later and runsUncounted marks the minutes partial. ponytail: a day with many runs can
	// still exhaust GitHub's 60 keyless requests an hour; the github key lifts it to 5000.
	ciMu.Lock()
	budget := 20
	if !keyed && time.Since(ciLastFill) < 5*time.Minute {
		budget = 0
	}
	ciMu.Unlock()
	need := []int64{}
	attempts := map[int64]int64{}
	for _, run := range recent {
		id := runID(run)
		ciMu.Lock()
		_, ok := ciDone[ciRunKey{id, int64(run.RunAttempt)}]
		ciMu.Unlock()
		if !ok && !seen[id] && run.Status == "completed" && len(need) < budget {
			need = append(need, id)
			attempts[id] = int64(run.RunAttempt)
		}
	}
	read := prefetch(need, attempts)
	fresh, missing, listed := 0, 0, map[ciRunKey]bool{}
	for _, run := range recent {
		id := runID(run)
		k := ciRunKey{id, int64(run.RunAttempt)}
		listed[k] = true
		if seen[id] || run.Status != "completed" {
			continue // active runs were counted above; a requested or pending run has no jobs yet
		}
		seen[id] = true
		ciMu.Lock()
		js, ok := ciDone[k]
		ciMu.Unlock()
		if !ok {
			if fresh >= budget {
				missing++
				continue
			}
			fresh++
			got, ok := read[id]
			if !ok || got.err != nil {
				missing++
				continue
			}
			js = got.jobs
			// A cached response from before the workflow ended may still describe active jobs.
			if len(js) > 0 && !slices.ContainsFunc(js, func(job ciJob) bool { return job.Status != "completed" }) {
				ciMu.Lock()
				ciDone[k] = js
				ciMu.Unlock()
			} else {
				missing++
			}
		}
		for _, j := range js {
			count(j)
			if j.Status == "completed" {
				record(j)
			}
		}
	}
	ciMu.Lock()
	if fresh > 0 {
		ciLastFill = time.Now()
	}
	for k := range ciDone {
		if len(recent) > 0 && !listed[k] {
			delete(ciDone, k)
		}
	}
	ciMu.Unlock()
	mins := []contract.CiMinutes{}
	names := make([]string, 0, len(minutes))
	for n := range minutes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		mins = append(mins, contract.CiMinutes{Runner: n, Hosted: minutes[n].hosted, Minutes: minutes[n].minutes, Jobs: int64(minutes[n].jobs)})
	}
	out := contract.ExecutionsCiReply{ServerNow: now.UnixMilli(), Keyed: keyed, Jobs: jobs, FailedJobs: ciFailedShown(failedJobs, cancelled), MinutesToday: mins, RunsUncounted: int64(missing), Problems: problems}
	if len(recent) >= 100 {
		out.RunsUncounted = int64(missing) + 1 // more runs today than one page holds
	}
	// Self-hosted runners' online state needs a key with organization runner read; without one it is unknown (null).
	if keyed {
		if b, _, err := githubRead(ctx, a, ciProject, "org_runners", map[string]string{"owner": ciOwner}); err != nil {
			problems = append(problems, fmt.Sprintf("runners: %v", err))
			out.Problems = problems
		} else {
			var r struct {
				Runners []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
					Busy   bool   `json:"busy"`
					Labels []struct {
						Name string `json:"name"`
					} `json:"labels"`
				} `json:"runners"`
			}
			if err := json.Unmarshal(b, &r); err != nil {
				out.Problems = append(problems, fmt.Sprintf("runners: %v", err))
			} else {
				rs := []contract.CiRunner{}
				for _, x := range r.Runners {
					ls := []string{}
					for _, l := range x.Labels {
						ls = append(ls, l.Name)
					}
					rs = append(rs, contract.CiRunner{Name: x.Name, Status: x.Status, Busy: x.Busy, Labels: ls})
				}
				out.Runners = rs
			}
		}
	}
	return ciSnapshot{ExecutionsCiReply: out, byID: byID}, nil
}

type ciHealthHostBinding struct {
	HostId string    `json:"hostId"`
	From   time.Time `json:"from"`
}

var ciHealthHosts = sync.OnceValues(func() (map[string]map[string]ciHealthHostBinding, error) {
	raw := os.Getenv("FLEET_HOST_HEALTH_RUNNERS")
	if raw == "" {
		return nil, nil
	}
	var bindings map[string]map[string]ciHealthHostBinding
	err := json.Unmarshal([]byte(raw), &bindings)
	return bindings, err
})

func ciJobHostPressure(q *Request, r *contract.CiJobHostPressureRequest) (contract.CiJobHostPressureReply, error) {
	out := contract.CiJobHostPressureReply{Pressure: []contract.HostPressureWindow{}}
	if r.JobId <= 0 {
		return out, fail(400, "Specify a positive jobId")
	}
	if r.ProjectId != nil || r.Repo != nil || r.Host != nil {
		return gitlabJobHostPressure(q, r)
	}
	if q.person != nil && !mayAccessProjectID(q.person, ciProject) {
		return out, errNotFound
	}
	ciLastMu.Lock()
	snapshot := ciLast
	ciLastMu.Unlock()
	if snapshot == nil {
		return out, errNotFound
	}
	job, ok := snapshot.byID[r.JobId]
	if !ok {
		return out, errNotFound
	}

	_, hosted := ciRunner(job)
	if hosted || job.RunnerID <= 0 {
		out.Unavailable = ptr("CI runner host is unmapped")
		return out, nil
	}
	if job.Status != "in_progress" && job.Status != "completed" {
		out.Unavailable = ptr("CI job has no observed execution interval")
		return out, nil
	}
	var started, ended *time.Time
	if t, err := time.Parse(time.RFC3339, job.StartedAt); err == nil {
		started = &t
	}
	if job.Status == "in_progress" {
		// The snapshot proves the job was active at collection time only.
		if !job.observedAt.IsZero() {
			ended = &job.observedAt
		}
	} else if t, err := time.Parse(time.RFC3339, deref(job.CompletedAt)); err == nil {
		ended = &t
	}
	return attributedCiPressure(q.ctx(), "github.com/"+ciOwner+"/"+ciRepo, fmt.Sprintf("runner:%d", job.RunnerID), started, ended), nil
}

func attributedCiPressure(ctx context.Context, repo, runner string, started, ended *time.Time) contract.CiJobHostPressureReply {
	out := contract.CiJobHostPressureReply{Pressure: []contract.HostPressureWindow{}}
	bindings, err := ciHealthHosts()
	binding := bindings[repo][runner]
	if err != nil || binding.From.IsZero() || !hostID.MatchString(binding.HostId) {
		out.Unavailable = ptr("CI runner host is unmapped")
		return out
	}
	if started == nil || ended == nil || started.Before(binding.From) {
		out.Unavailable = ptr("CI job is outside the verified runner host interval")
		return out
	}
	observed := workHostPressure(ctx, binding.HostId, started, ended, true)
	return contract.CiJobHostPressureReply{HostId: observed.HostId, Pressure: observed.Pressure, Unavailable: observed.Unavailable}
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		d := envMs("FLEET_RUNNERS_CI_TICK_MS", 60*1000)
		if d <= 0 {
			ciLastMu.Lock()
			ciOff = true
			ciLastMu.Unlock()
		}
		// runNow: the first read at start, made even while nobody looks, so a deploy does not leave the panel empty
		// for a tick.
		first := true
		everyWake(ctx, "runners-ci", d, nil, true, func(ctx context.Context, _ bool) error {
			f := first
			first = false
			return ciPass(ctx, a, f)
		})
	})
	op("executions_ci", executionsCI)
	op("ci_job_host_pressure", ciJobHostPressure)
}
