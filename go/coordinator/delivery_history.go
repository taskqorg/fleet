// Delivery history and health (docs/designs/fleet-delivery-pipeline.md, Delivery health): one record per merged pull
// request, per release and per merge-queue run of the fleet repository, read from GitHub through the github connection
// every 10 minutes (the first pass backfills from the repository start). It reconciles releases with updater results
// and the independently recorded coordinator and site sightings. Over the records: the rolling 7-day baseline (P50/P90 per
// stage and per job), named snapshots, and the regression check (daily and after each release) that holds one needs-you
// question per worsened stage or job and withdraws it when the value is back (problemsSync, source delivery).
// Stored in tables (migration 82: delivery_pr, delivery_run, delivery_release, delivery_baseline, delivery_check,
// delivery_settings, delivery_history_state, delivery_site_observation, delivery_run_read): a few hundred rows a week,
// business records rather than spans, so Postgres and not ClickHouse.
// ponytail: the fleet repository only (its releases and hosts are the Fleet ones); other repositories need their own
// release and install mapping.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const (
	deliveryRepoStart = "2026-11-08" // the fleet repository's first day; the backfill reads from here
	deliveryWorkflow  = "ci.yml"
	// ciReuseStep: the step of ci.yml that succeeds in a job which reuses the pull request's checks instead of working.
	ciReuseStep = "Reuse pull request CI"
)

// deliveryStageKeys: the stage durations of a pull request, in pipeline order (DeliveryPr.durations).
var deliveryStageKeys = []string{"pr_ci", "enqueue", "queue", "merge", "release", "install", "ui", "ui_install", "lead", "total"}

// deliveryBasis: what install and total measure. exact-install-v1: total ends at the exact coordinator install;
// delivered-v2: the same, or for a UI-only release at the site serving its UI, whose UI on site is ui_install, no
// longer ui. A v1 baseline still compares install, not total or ui.
// full-runs-v3: as delivered-v2, and run and job durations count only runs and jobs that did the work (no reuse).
const deliveryBasis = "full-runs-v3"

// deliveryBasisOf: the bases under which a baseline's stat compares with today's; a stat not listed compares under any.
var deliveryBasisOf = map[string][]string{"install": {"exact-install-v1", "delivered-v2", deliveryBasis},
	"total": {"delivered-v2", deliveryBasis}, "ui": {"delivered-v2", deliveryBasis}}

// deliveryBasisStat: the bases a stat compares under; nil means any.
func deliveryBasisStat(key string) []string {
	if key == "run" || strings.HasPrefix(key, "job:") {
		return []string{deliveryBasis} // an older snapshot mixed reused and full runs
	}
	return deliveryBasisOf[key]
}

var deliveryDefaults = contract.DeliverySettings{Ratio: 1.5, MinSamples: 5, MinDeltaMs: 60_000}

// dhState: the pass's own state: delivery_history_state, the runs to read again (delivery_run_read)
// and each pull request's PR CI lookups (the retry columns of delivery_pr).
type dhState struct {
	BackfilledFrom string
	Backfilled     bool
	Through        string // the last UTC day whose runs were read
	PullsUpdated   string
	InstallsFrom   string
	RefreshedAt    string
	Problem        string
	CheckedRelease string
	CheckedAt      string            // the pass's last check; the reply is delivery_check
	RetryRuns      []dhRetry         // runs whose jobs read failed, read again each pass
	CiTried        map[string]string // pull request number to its last PR CI lookup while none was found
	CiRetry        map[string]int    // pull request number to failed PR CI lookups, read again up to dhRetries
	CiError        map[string]string // pull request number to its last failed PR CI lookup
}

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "delivery-history", envMs("FLEET_DELIVERY_HISTORY_TICK_MS", 10*60*1000), func(ctx context.Context) error { return deliveryHistoryPass(ctx, a) })
	})
	op("delivery_history", deliveryHistory)
	op("delivery_baseline", deliveryBaseline)
	op("delivery_baseline_set", deliveryBaselineSet)
	op("delivery_regressions", deliveryRegressionsOp)
}

// ---- storage ----

// dhPut stores one record of kind (its id is "<kind>:<key>", the key its table's unique column).
func dhPut(q *Request, kind, id string, v any) error {
	d, payload := q.db(), jsonBytes(v)
	key := strings.TrimPrefix(id, kind+":")
	number := func() (int64, error) {
		n, err := strconv.ParseInt(key, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("delivery record %s: %w", id, err)
		}
		return n, nil
	}
	switch kind {
	case "delivery-pr":
		n, err := number()
		if err != nil {
			return err
		}
		return d.DeliveryPrPut(q.ctx(), db.DeliveryPrPutParams{ID: id, Payload: payload, ProjectID: ciProject, Number: n})
	case "delivery-run":
		n, err := number()
		if err != nil {
			return err
		}
		return d.DeliveryRunPut(q.ctx(), db.DeliveryRunPutParams{ID: id, Payload: payload, ProjectID: ciProject, RunID: n})
	case "delivery-release":
		return d.DeliveryReleasePut(q.ctx(), db.DeliveryReleasePutParams{ID: id, Payload: payload, ProjectID: ciProject, Tag: key})
	case "delivery-baseline":
		return d.DeliveryBaselinePut(q.ctx(), db.DeliveryBaselinePutParams{ID: id, Payload: payload, ProjectID: ciProject, Name: key})
	case "delivery-check":
		return d.DeliveryCheckPut(q.ctx(), db.DeliveryCheckPutParams{ID: id, Payload: payload, ProjectID: ciProject})
	}
	return fmt.Errorf("unknown delivery record kind %s", kind)
}

// dhLoad: the records of kind in id order; one that does not decode as T is left out.
func dhLoad[T any](q *Request, kind string) ([]T, error) {
	d, ctx := q.db(), q.ctx()
	var rs [][]byte
	var err error
	switch kind {
	case "delivery-pr":
		rs, err = d.DeliveryPrPayloads(ctx, ciProject)
	case "delivery-run":
		rs, err = d.DeliveryRunPayloads(ctx, ciProject)
	case "delivery-release":
		rs, err = d.DeliveryReleasePayloads(ctx)
	case "delivery-baseline":
		rs, err = d.DeliveryBaselinePayloads(ctx)
	default:
		return nil, fmt.Errorf("unknown delivery record kind %s", kind)
	}
	return decodeDeliveryRecords[T](rs), err
}

func decodeDeliveryRecords[T any](rows [][]byte) []T {
	out := []T{}
	for _, r := range rows {
		var v T
		if json.Unmarshal(r, &v) == nil {
			out = append(out, v)
		}
	}
	return out
}

func dhStateOf(q *Request) (dhState, error) {
	st := dhState{CiTried: map[string]string{}, CiRetry: map[string]int{}, CiError: map[string]string{}}
	d, err := q.db().DeliveryHistoryState(q.ctx())
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return st, err
	}
	st.BackfilledFrom, st.Backfilled, st.Through, st.PullsUpdated = d.BackfilledFrom, d.Backfilled, d.Through, d.PullsUpdated
	st.InstallsFrom, st.RefreshedAt, st.Problem = d.InstallsFrom, d.RefreshedAt, d.Problem
	st.CheckedRelease, st.CheckedAt = d.CheckedRelease, d.CheckedAt
	runs, err := q.db().DeliveryRunReads(q.ctx())
	if err != nil {
		return st, err
	}
	for _, r := range runs {
		var run dhRun
		if json.Unmarshal(r.Payload, &run) == nil {
			st.RetryRuns = append(st.RetryRuns, dhRetry{Run: run, Tries: int(r.Attempts), Error: r.LastError})
		}
	}
	prs, err := q.db().DeliveryPrRetries(q.ctx())
	if err != nil {
		return st, err
	}
	for _, r := range prs {
		n := strconv.FormatInt(r.Number, 10)
		if r.Attempts > 0 {
			st.CiRetry[n] = int(r.Attempts)
		}
		if r.LastError != "" {
			st.CiError[n] = r.LastError // kept when the lookups were given up
		}
		if r.NextAttemptAt != nil {
			st.CiTried[n] = r.NextAttemptAt.Add(-time.Hour).UTC().Format(time.RFC3339) // a lookup is due an hour after the last
		}
	}
	return st, nil
}

// dhSave writes the pass's state: its row, the runs to read again (the others go) and the PR CI
// lookup state on the stored pull requests (the work kit's retry columns: attempts, next_attempt_at, last_error).
func dhSave(q *Request, st dhState) error {
	d := q.db()
	if err := d.DeliveryHistoryStateSave(q.ctx(), db.DeliveryHistoryStateSaveParams{BackfilledFrom: st.BackfilledFrom, Backfilled: st.Backfilled,
		Through: st.Through, PullsUpdated: st.PullsUpdated, InstallsFrom: st.InstallsFrom, RefreshedAt: st.RefreshedAt, Problem: st.Problem,
		CheckedRelease: st.CheckedRelease, CheckedAt: st.CheckedAt, ProjectID: ciProject}); err != nil {
		return err
	}
	type read struct {
		I int64           `json:"i"`
		P json.RawMessage `json:"p"`
		T int             `json:"t"`
		E string          `json:"e"`
	}
	ids, reads := []int64{}, []read{}
	for _, x := range st.RetryRuns {
		ids, reads = append(ids, x.Run.ID), append(reads, read{x.Run.ID, jsonBytes(x.Run), x.Tries, x.Error})
	}
	if err := d.DeliveryRunReadsKeep(q.ctx(), ids); err != nil {
		return err
	}
	if err := d.DeliveryRunReadsSave(q.ctx(), db.DeliveryRunReadsSaveParams{Reads: jsonBytes(reads), ProjectID: ciProject}); err != nil {
		return err
	}
	keys := map[string]bool{}
	for n := range st.CiTried {
		keys[n] = true
	}
	for n := range st.CiRetry {
		keys[n] = true
	}
	for n := range st.CiError {
		keys[n] = true
	}
	type lookup struct {
		N int64  `json:"n"`
		A int    `json:"a"`
		T string `json:"t"` // the next lookup (RFC 3339), "" for none
		E string `json:"e"`
	}
	prs := []lookup{}
	for n := range keys {
		pr, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			continue
		}
		next := ""
		if t, err := time.Parse(time.RFC3339, st.CiTried[n]); err == nil {
			next = t.Add(time.Hour).Format(time.RFC3339)
		}
		prs = append(prs, lookup{pr, st.CiRetry[n], next, st.CiError[n]})
	}
	return d.DeliveryPrRetrySave(q.ctx(), jsonBytes(prs))
}

func deliverySettingsOf(q *Request) (contract.DeliverySettings, error) {
	d, err := q.db().DeliverySettingsGet(q.ctx())
	if errors.Is(err, pgx.ErrNoRows) {
		return deliveryDefaults, nil
	}
	if err != nil {
		return deliveryDefaults, err
	}
	return contract.DeliverySettings{Ratio: d.Ratio, MinSamples: d.MinSamples, MinDeltaMs: d.MinDeltaMs, Baseline: d.Baseline}, nil
}

func deliverySettingsPut(q *Request, s contract.DeliverySettings) error {
	return q.db().DeliverySettingsPut(q.ctx(), db.DeliverySettingsPutParams{Ratio: s.Ratio, MinSamples: s.MinSamples, MinDeltaMs: s.MinDeltaMs,
		Baseline: s.Baseline, ProjectID: ciProject})
}

// ---- the pass ----

type dhPull struct {
	ghPull
	UpdatedAt string `json:"updated_at"`
	User      struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

var generatedWith = regexp.MustCompile(`(?i)generated with[^\n]*`)

// outsideMerge journals a merged pull request that a person, or an agent of theirs outside Fleet, made. The agent is the one
// that the request's own text names.
func outsideMerge(q *Request, project, repo string, p dhPull) error {
	change := repo + "#" + strconv.FormatInt(p.Number, 10)
	return audit(q, "outside-merge:"+change, "merged", nil, map[string]string{"author": p.User.Login, "title": p.Title,
		"agent": productOf(generatedWith.FindString(p.Body))}, auditExtra{ProjectID: &project, Change: change})
}

// dhRetry: a run whose jobs read failed, with the failures so far; it is dropped after dhRetries.
type dhRetry struct {
	Run   dhRun
	Tries int
	Error string // the last failed read
}

const dhRetries = 5

// dhBatch reads run at a time, dhWorkers of them at once: each gateway call mints and revokes a token (seconds), so
// the backfill's hundreds of reads run side by side, and each batch is stored before the next.
const dhBatch, dhWorkers = 32, 8

// dhParallel runs fn for 0..n-1, dhWorkers at a time (parallel, background.go), and returns the results and errors by index.
func dhParallel[T any](n int, fn func(i int) (T, error)) ([]T, []error) {
	return parallel(n, dhWorkers, fn)
}

type dhRun struct {
	ID         int64   `json:"id"`
	Attempt    int64   `json:"run_attempt"`
	Branch     string  `json:"head_branch"`
	Event      string  `json:"event"`
	HeadSHA    string  `json:"head_sha"`
	Status     string  `json:"status"`
	Conclusion *string `json:"conclusion"`
	CreatedAt  string  `json:"created_at"`
	StartedAt  string  `json:"run_started_at"`
	UpdatedAt  string  `json:"updated_at"`
	URL        string  `json:"html_url"`
	Title      string  `json:"display_title"`
	Actor      struct {
		Login string `json:"login"`
	} `json:"actor"`
}

func deliveryHistoryPass(ctx context.Context, a *App) error {
	var keyed bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		_, _, keyed, err = githubConnectionOf(q, ciOwner)
		return err
	}); err != nil {
		return err
	}
	return deliveryHistoryCollect(ctx, a, time.Now().UTC(), keyed, func(tool string, args map[string]string) ([]byte, error) {
		return githubReadKeyed(ctx, a, ciProject, tool, args)
	})
}

func deliveryHistoryCollect(ctx context.Context, a *App, now time.Time, keyed bool, forgeRead func(string, map[string]string) ([]byte, error)) error {
	var st dhState
	var cleanupBackfillRecorded bool
	var obs []db.DeliveryHostsSeenRow
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		if st, err = dhStateOf(q); err != nil {
			return err
		}
		cleanupBackfillRecorded, err = q.db().DeliveryCleanupBackfillRecorded(q.ctx())
		if err != nil {
			return err
		}
		obs, err = deliveryHostsSeen(q)
		return err
	}); err != nil {
		return err
	}
	save := func(fn func(q *Request) error) error {
		return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			if fn != nil {
				if err := fn(q); err != nil {
					return err
				}
			}
			return dhSave(q, st)
		})
	}
	if !keyed {
		// Keyless the backfill alone would take days of the 60 reads an hour, and Delivery's own pass needs them.
		st.Problem = "no github key: the delivery history is read through the github connection only"
		return save(nil)
	}
	read := func(into any, tool string, kv ...string) error {
		args := map[string]string{"owner": ciOwner, "repo": ciRepo}
		for i := 0; i+1 < len(kv); i += 2 {
			args[kv[i]] = kv[i+1]
		}
		b, err := forgeRead(tool, args)
		if err == nil {
			err = json.Unmarshal(b, into)
		}
		if err != nil {
			return fmt.Errorf("github %s %v: %w", tool, kv, err)
		}
		return nil
	}
	fail := func(err error) error {
		st.Problem = err.Error()
		if serr := save(nil); serr != nil {
			return fmt.Errorf("%w; saving the problem: %v", err, serr)
		}
		return err
	}
	// A refused read (the tool not granted, the key gone) says nothing about the item: stop instead of giving it up.
	// GitHub's own replies arrive as http-<status> codes; any other failure is the connection's or the gateway's.
	// GitHub's 429 says nothing about the item either: the pass stops and the next one goes on. A 403 may be the item's
	// own (not accessible), so it uses up a retry like any other GitHub error.
	refused := func(err error) bool {
		m := err.Error()
		return !strings.Contains(m, ": http-") || strings.Contains(m, ": http-429")
	}
	backfill := !st.Backfilled
	// Pull requests: the most recently updated first; after the backfill, until a page older than the last pass.
	var pulls []dhPull
	for page := 1; ; page++ {
		var ps []dhPull
		if err := read(&ps, "pulls_closed_page", "page", strconv.Itoa(page)); err != nil {
			return fail(err)
		}
		pulls = append(pulls, ps...)
		if len(ps) < 100 || !backfill && cleanupBackfillRecorded && st.PullsUpdated != "" && ps[len(ps)-1].UpdatedAt < st.PullsUpdated {
			break
		}
	}
	if err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		var merges []sessionMergeEvidence
		for _, p := range pulls {
			merges = appendSessionMerge(merges, ciProject, p.Head.Ref, p.Head.SHA, deref(p.MergedAt),
				strings.EqualFold(p.Head.Repo.FullName, ciOwner+"/"+ciRepo))
		}
		if err := recordSessionMerges(q, merges); err != nil {
			return err
		}
		if !cleanupBackfillRecorded {
			return q.db().DeliveryCleanupBackfillPut(q.ctx())
		}
		return nil
	}); err != nil {
		return fail(err)
	}
	var rels []ghRelease
	for page := 1; page <= 20; page++ {
		var rs []ghRelease
		if err := read(&rs, "releases_page", "page", strconv.Itoa(page)); err != nil {
			return fail(err)
		}
		rels = append(rels, rs...)
		// Normally one page. On recovery, read older pages as well so an
		// outage spanning more than one page keeps its release associations.
		if len(rs) < 100 || !backfill && (st.Problem == "" || strings.Contains(st.Problem, " reads failed, first: ")) {
			break
		}
	}
	// Merge-queue runs per UTC day (a run list query stops at 1,000 results): from the repository start once, then
	// yesterday and today.
	day := deliveryRepoStart
	if !backfill && st.Through != "" {
		t, _ := time.Parse("2006-01-02", st.Through)
		day = t.AddDate(0, 0, -1).Format("2006-01-02")
	}
	// ponytail: every pass loads and re-derives the whole history (hundreds of rows a week); load only the last weeks
	// once it is thousands.
	var prs []contract.DeliveryPr
	var stored []contract.DeliveryRun
	var releases []contract.DeliveryRelease
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		if prs, err = dhLoad[contract.DeliveryPr](q, "delivery-pr"); err != nil {
			return err
		}
		if stored, err = dhLoad[contract.DeliveryRun](q, "delivery-run"); err != nil {
			return err
		}
		releases, err = dhLoad[contract.DeliveryRelease](q, "delivery-release")
		return err
	}); err != nil {
		return err
	}
	// The check compares the last day with the 7 before it: read again, once, the runs of those days stored without
	// their jobs' reuse.
	reread := now.AddDate(0, 0, -8).Format(time.RFC3339)
	for _, r := range stored {
		if r.Created >= reread && len(r.Created) >= 10 && deliveryReuseUnread(r) {
			day = min(day, r.Created[:10])
		}
	}
	var runs []dhRun
	for d, _ := time.Parse("2006-01-02", day); !d.After(now); d = d.AddDate(0, 0, 1) {
		for page := 1; page <= 10; page++ {
			var r struct {
				Runs []dhRun `json:"workflow_runs"`
			}
			if err := read(&r, "workflow_runs_day", "workflow", deliveryWorkflow, "event", "merge_group", "date", d.Format("2006-01-02"), "page", strconv.Itoa(page)); err != nil {
				return fail(err)
			}
			runs = append(runs, r.Runs...)
			if len(r.Runs) < 100 {
				break
			}
		}
	}
	// What was stored, so the save writes only records that changed.
	before := map[string]string{}
	for _, p := range prs {
		before["delivery-pr:"+strconv.FormatInt(p.Number, 10)] = string(jsonBytes(p))
	}
	for _, r := range releases {
		before["delivery-release:"+r.Tag] = string(jsonBytes(r))
	}
	changed := func(id string, v any) bool { return before[id] != string(jsonBytes(v)) }
	outside := map[int64]dhPull{} // merges of this pass that no run of Fleet published
	putPulls := func(q *Request) error {
		for _, p := range prs {
			id := "delivery-pr:" + strconv.FormatInt(p.Number, 10)
			if !changed(id, p) {
				continue
			}
			if err := dhPut(q, "delivery-pr", id, p); err != nil {
				return err
			}
			if merged, ok := outside[p.Number]; ok && before[id] == "" { // with the record, so it is written once
				if err := outsideMerge(q, ciProject, ciOwner+"/"+ciRepo, merged); err != nil {
					return err
				}
			}
		}
		return nil
	}
	var changedRuns []contract.DeliveryRun
	// flush stores what was read so far: a deploy restarts the coordinator every few minutes, and the backfill's
	// hundreds of reads must survive it (stored runs and PR CI times are not read again).
	flush := func() error {
		err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			for _, r := range changedRuns {
				if err := dhPut(q, "delivery-run", "delivery-run:"+strconv.FormatInt(r.Id, 10), r); err != nil {
					return err
				}
			}
			if err := putPulls(q); err != nil {
				return err
			}
			return dhSave(q, st)
		})
		if err == nil {
			changedRuns = nil
			for _, p := range prs {
				before["delivery-pr:"+strconv.FormatInt(p.Number, 10)] = string(jsonBytes(p))
			}
		}
		return err
	}
	// Jobs of each finished run not stored yet (or re-run since).
	have := map[int64]contract.DeliveryRun{}
	for _, r := range stored {
		have[r.Id] = r
	}
	var skipped []string // single reads that failed; the pass keeps the rest
	// A run listed while still in progress is listed again: the window holds yesterday, so at least 24 hours.
	tries := map[int64]int{}
	old := now.AddDate(0, 0, -3).Format(time.RFC3339)
	for _, x := range st.RetryRuns {
		tries[x.Run.ID] = x.Tries
		if x.Tries < dhRetries && !slices.ContainsFunc(runs, func(r dhRun) bool { return r.ID == x.Run.ID }) {
			runs = append(runs, x.Run)
		}
	}
	// Given-up runs stay listed until they leave the window, so a re-listed one is not read again from zero tries.
	var keep []dhRetry
	for _, x := range st.RetryRuns {
		if x.Tries >= dhRetries && x.Run.CreatedAt >= old {
			keep = append(keep, x)
		}
	}
	retryNext := keep // st.RetryRuns stays whole until the loop ends, so a flush keeps the runs still to retry
	mergeAt := map[int64]string{}
	for _, p := range prs {
		mergeAt[p.Number] = p.Merged
	}
	for _, p := range pulls {
		if p.MergedAt != nil {
			mergeAt[p.Number] = *p.MergedAt
		}
	}
	var todo []dhRun
	queued := map[int64]bool{} // a run on two pages (the list moved between reads) is read once
	for _, r := range runs {
		o, ok := have[r.ID]
		unread := ok && o.Attempt == r.Attempt && r.CreatedAt >= reread && deliveryReuseUnread(o)
		if r.Status != "completed" || ok && !unread && queueAttemptCurrent(o, r) || tries[r.ID] >= dhRetries || queued[r.ID] {
			continue
		}
		if previous, ok := have[r.ID]; ok && previous.Pr != nil {
			retained, keep, changed := retainQueueAttempt(previous, r, mergeAt[*previous.Pr])
			if keep {
				if changed {
					have[r.ID] = retained
					changedRuns = append(changedRuns, retained)
				}
				continue
			}
		}
		queued[r.ID] = true
		todo = append(todo, r)
	}
	for c := range slices.Chunk(todo, dhBatch) {
		type jobs struct {
			Jobs []ciJob `json:"jobs"`
		}
		got, errs := dhParallel(len(c), func(i int) (jobs, error) {
			var js jobs
			r := c[i]
			if r.Attempt > 0 {
				return js, read(&js, "run_attempt_jobs", "run_id", strconv.FormatInt(r.ID, 10), "attempt", strconv.FormatInt(r.Attempt, 10))
			}
			return js, read(&js, "run_jobs", "run_id", strconv.FormatInt(r.ID, 10))
		})
		for i, r := range c {
			if err := errs[i]; err != nil {
				if refused(err) {
					return fail(errors.Join(err, flush())) // what this batch read before it stays stored
				}
				skipped = append(skipped, err.Error())
				retryNext = append(retryNext, dhRetry{r, tries[r.ID] + 1, err.Error()}) // read again next pass, outside the window too
				continue
			}
			dr := deliveryRunOf(r, got[i].Jobs)
			dr.UnplacedAttempts = queueUnplacedAttempts(have[r.ID], r)
			have[r.ID] = dr
			changedRuns = append(changedRuns, dr)
		}
		if err := flush(); err != nil {
			return fail(err)
		}
	}
	st.RetryRuns = retryNext
	byNum := map[int64]*contract.DeliveryPr{}
	for i := range prs {
		byNum[prs[i].Number] = &prs[i]
	}
	pullsUpdated := st.PullsUpdated
	for _, p := range pulls {
		if p.MergedAt == nil {
			continue
		}
		r := byNum[p.Number]
		if r == nil {
			if !backfill && p.User.Type != "Bot" {
				outside[p.Number] = p
			}
			r = &contract.DeliveryPr{Number: p.Number, Installed: map[string]string{}, Durations: map[string]int64{}}
			prs = append(prs, *r)
			r = &prs[len(prs)-1]
			// prs grew: the map's pointers may be stale, rebuild them
			for i := range prs {
				byNum[prs[i].Number] = &prs[i]
			}
		}
		if r.HeadSha != p.Head.SHA {
			r.PrCiDone, r.PrCiRetried = nil, nil
			r.PrCiRunId, r.PrCiAttempt, r.PrCiUrl = nil, nil, nil
		}
		r.Title, r.Url, r.HeadSha, r.MergeSha, r.Opened, r.Merged = p.Title, p.URL, p.Head.SHA, p.MergeSHA, p.CreatedAt, *p.MergedAt
		if r.AtOnce = nil; p.releasesAtOnce() {
			r.AtOnce = ptr(true)
		}
		if p.User.Login != "" {
			r.Author = ptr(p.User.Login)
		}
		if p.UpdatedAt > pullsUpdated {
			pullsUpdated = p.UpdatedAt // stored at the end: a flush mid-pass must not skip these pages next time
		}
	}
	// PR CI done: the first green pull_request run of the ci workflow on the merged head.
	// Refresh old green records lacking attempt evidence within the Live charts' seven-day window.
	recent, hour := now.Add(-48*time.Hour).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339)
	attemptFrom := now.Add(-7 * 24 * time.Hour).Format(time.RFC3339)
	tried := map[string]string{}
	for k, v := range st.CiTried {
		if v >= recent || backfill { // a resumed backfill keeps every marker
			tried[k] = v
		}
	}
	st.CiTried = tried
	var look []int
	for i := range prs {
		p := &prs[i]
		num := strconv.FormatInt(p.Number, 10)
		// Read once in the backfill (a resumed one skips what it looked up), then at most hourly for two days: a head
		// without a green run stays without one.
		retry := st.CiRetry[num] > 0
		attemptBackfill := p.PrCiDone != nil && p.PrCiRetried == nil && p.Merged >= attemptFrom
		if p.PrCiDone != nil && !attemptBackfill || p.HeadSha == "" ||
			backfill && tried[num] != "" && !retry || !backfill && !retry && (p.Merged < recent && !attemptBackfill || tried[num] >= hour) {
			continue
		}
		look = append(look, i)
	}
	for c := range slices.Chunk(look, dhBatch) {
		type ci struct {
			Total *int64  `json:"total_count"`
			Runs  []dhRun `json:"workflow_runs"`
		}
		got, errs := dhParallel(len(c), func(k int) (ci, error) {
			var r ci
			return r, read(&r, "workflow_runs_sha", "workflow", deliveryWorkflow, "event", "pull_request", "sha", prs[c[k]].HeadSha)
		})
		for k, i := range c {
			p := &prs[i]
			num := strconv.FormatInt(p.Number, 10)
			if err := errs[k]; err != nil {
				if refused(err) {
					return fail(errors.Join(err, flush())) // what this batch read before it stays stored
				}
				skipped = append(skipped, err.Error())
				if st.CiRetry == nil {
					st.CiRetry, st.CiError = map[string]int{}, map[string]string{}
				}
				st.CiError[num] = err.Error()
				if st.CiRetry[num]++; st.CiRetry[num] >= dhRetries {
					delete(st.CiRetry, num) // given up: the pull request keeps no PR CI time
					tried[num] = now.Format(time.RFC3339)
				}
				continue
			}
			delete(st.CiRetry, num)
			delete(st.CiError, num)
			tried[num] = now.Format(time.RFC3339)
			runs := got[k].Runs
			started := 0
			retried := false
			for _, run := range runs {
				if run.CreatedAt != "" && run.CreatedAt <= p.Merged {
					started++
					retried = retried || (run.Attempt > 1 && run.StartedAt != "" && run.StartedAt <= p.Merged)
				}
			}
			if retried || started > 1 {
				p.PrCiRetried = ptr(true)
			} else if started == 1 && len(runs) == 1 && runs[0].Attempt == 1 &&
				runs[0].UpdatedAt <= p.Merged && deref(runs[0].Conclusion) == "success" &&
				got[k].Total != nil && *got[k].Total == 1 {
				p.PrCiRetried = ptr(false)
			}

			for _, x := range got[k].Runs {
				if deref(x.Conclusion) != "success" {
					continue
				}
				if p.PrCiDone == nil || x.UpdatedAt < *p.PrCiDone {
					p.PrCiDone = ptr(x.UpdatedAt)
					p.PrCiRunId, p.PrCiAttempt, p.PrCiUrl = nil, nil, nil
				}
				if x.UpdatedAt == *p.PrCiDone && x.HeadSHA == p.HeadSha && x.UpdatedAt != "" && x.UpdatedAt <= p.Merged && x.ID > 0 && x.Attempt > 0 && x.URL != "" {
					p.PrCiRunId, p.PrCiAttempt, p.PrCiUrl = ptr(x.ID), ptr(x.Attempt), ptr(x.URL)
				}
			}
		}
		if err := flush(); err != nil {
			return fail(err)
		}
	}
	// Releases: new ones are added; installs and the UI on site are recorded for those published since installsFrom.
	relBy := map[string]*contract.DeliveryRelease{}
	for i := range releases {
		relBy[releases[i].Tag] = &releases[i]
	}
	for _, r := range rels {
		if r.Draft || r.Published == "" || relBy[r.Tag] != nil {
			continue
		}
		releases = append(releases, contract.DeliveryRelease{Tag: r.Tag, Published: r.Published, Target: r.Target, Installed: map[string]string{}})
		relBy = map[string]*contract.DeliveryRelease{}
		for i := range releases {
			relBy[releases[i].Tag] = &releases[i]
		}
	}
	releaseDays := map[string][]dhRun{} // release.yml runs by day, read once in the pass
	skipped = append(skipped, collectReleaseWorkflows(now, read, releaseDays, rels, relBy)...)
	if err := watchVulnCheck(ctx, a, now, read); err != nil {
		skipped = append(skipped, err.Error())
	}
	var site deliverySiteEvidence
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		site, err = readDeliverySiteEvidence(q)
		return err
	}); err != nil {
		return fail(err)
	}
	if st.InstallsFrom == "" {
		st.InstallsFrom = now.Format(time.RFC3339)
		if len(site.observations) != 0 {
			st.InstallsFrom = min(st.InstallsFrom, site.observations[0].FirstSeen.UTC().Format(time.RFC3339))
		}
	}
	hosts := deliveryHostVersions(obs, now)
	siteChanged := false
	for i := range releases {
		deliveryInstalls(&releases[i], st.InstallsFrom, hosts, now)
		r := &releases[i]
		beforeAvailability, beforeInstall, beforeUI := r.Available["coordinator"], r.Installed["coordinator"], deref(r.UiOnSite)
		beforeUnknown := isTrue(r.TimingUnknown)
		site.reconcile(r, st.InstallsFrom)
		siteChanged = siteChanged || beforeAvailability != r.Available["coordinator"] || beforeInstall != r.Installed["coordinator"] || beforeUI != deref(r.UiOnSite) || beforeUnknown != isTrue(r.TimingUnknown)
		deliveryUpdateObservations(&releases[i], obs)
	}
	runList := make([]contract.DeliveryRun, 0, len(have))
	for _, r := range have {
		runList = append(runList, r)
	}
	deliveryDerive(prs, runList, releases)
	if err := watchReleaseRuns(ctx, a, now, read, releaseDays, rels, prs); err != nil {
		skipped = append(skipped, err.Error())
	}
	newest, newestAt := "", ""
	for _, r := range releases {
		if deliveryReleaseTag(r.Tag) && r.Published > newestAt {
			newest, newestAt = r.Tag, r.Published
		}
	}
	if backfill {
		st.Backfilled, st.BackfilledFrom = true, deliveryRepoStart
	}
	st.Through, st.RefreshedAt, st.Problem, st.PullsUpdated = now.Format("2006-01-02"), now.Format(time.RFC3339), "", pullsUpdated
	if len(skipped) > 0 {
		st.Problem = fmt.Sprintf("%d reads failed, first: %s", len(skipped), skipped[0])
	}
	// Keep a check due if persisting the observations succeeds and the
	// separate regression transaction fails.
	if siteChanged {
		st.CheckedAt = ""
	}
	check := newest != st.CheckedRelease || st.CheckedAt < now.Add(-24*time.Hour).Format(time.RFC3339)
	err := save(func(q *Request) error {
		if err := putPulls(q); err != nil {
			return err
		}
		for _, r := range changedRuns {
			if err := dhPut(q, "delivery-run", "delivery-run:"+strconv.FormatInt(r.Id, 10), r); err != nil {
				return err
			}
		}
		for _, r := range releases {
			if id := "delivery-release:" + r.Tag; !changed(id, r) {
				continue
			} else if err := dhPut(q, "delivery-release", id, r); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	waits := watchWaitingRelease(ctx, a, now, read, releaseDays)
	if !check {
		return waits
	}
	// Its own transaction: a failed check must not undo the records just read; it counts as done only when it ran.
	return errors.Join(waits, a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		if _, err := deliveryCheck(q, prs, runList, now, site.pendingFrom(now, st.InstallsFrom)); err != nil {
			return err
		}
		st.CheckedRelease, st.CheckedAt = newest, now.Format(time.RFC3339)
		return dhSave(q, st)
	}))
}

// vulnWorkflow: the daily vulnerability check of main. No change waits for it, so a failed run reaches nobody by itself.
const vulnWorkflow = "vuln.yml"

// vulnQuiet: GitHub switches a schedule off without a word, so no finished run for this long is a Problem too.
const vulnQuiet = 48 * time.Hour

// watchVulnCheck keeps one Problem, on the coordinator's list: the latest finished run of the vulnerability check on main
// failed, or there is none. A successful run closes it at once.
func watchVulnCheck(ctx context.Context, a *App, now time.Time, read func(any, string, ...string) error) error {
	last, err := lastVulnRun(now, read)
	if err != nil {
		return fmt.Errorf("vulnerability check: %w", err)
	}
	const cause = "problem:vulnerability-check"
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		text, link := "", last.URL
		if last.ID == 0 {
			link = "https://github.com/" + githubPublicRepo + "/actions/workflows/" + vulnWorkflow
			text = "The daily vulnerability check of main (" + vulnWorkflow + ") has not finished a run for two days. GitHub may have switched its schedule off: " + link
		} else if conclusion := deref(last.Conclusion); conclusion != "success" {
			text = fmt.Sprintf("The daily vulnerability check of main (%s) failed (%s): %s", vulnWorkflow, strings.ReplaceAll(conclusion, "_", " "), link)
		} else {
			return problemClose(q, cause)
		}
		return problemsSync(q, "vulnerability-check", []Problem{{Cause: cause, Text: text, ProjectID: ciProject, RefreshText: true, Unowned: true,
			Data: linksProblemData{[]string{link}}}})
	})
}

type linksProblemData struct {
	Links []string `json:"links"`
}

// lastVulnRun: the newest run on main of the last two days that succeeded or failed; none when ID is 0. A cancelled or
// skipped run says nothing. It reads back from today and stops at the first day with such a run.
func lastVulnRun(now time.Time, read func(any, string, ...string) error) (last dhRun, err error) {
	since := now.Add(-vulnQuiet)
	for day := now; last.ID == 0 && day.Format(time.DateOnly) >= since.Format(time.DateOnly); day = day.AddDate(0, 0, -1) {
		for _, event := range []string{"schedule", "workflow_dispatch"} {
			var page struct {
				Runs []dhRun `json:"workflow_runs"`
			}
			if err := read(&page, "workflow_runs_day", "workflow", vulnWorkflow, "event", event, "date", day.Format(time.DateOnly), "page", "1"); err != nil {
				return last, err
			}
			for _, r := range page.Runs {
				if c := deref(r.Conclusion); r.Branch == "main" && r.Status == "completed" && (c == "success" || failedRequiredCI(c)) &&
					r.CreatedAt >= since.Format(time.RFC3339) && r.CreatedAt > last.CreatedAt {
					last = r
				}
			}
		}
	}
	return last, nil
}

func deliveryRunOf(r dhRun, jobs []ciJob) contract.DeliveryRun {
	out := contract.DeliveryRun{Id: r.ID, Attempt: r.Attempt, Url: r.URL, Sha: r.HeadSHA, Created: r.CreatedAt, Conclusion: deref(r.Conclusion), Jobs: []contract.DeliveryJob{}}
	if m := queueBranch.FindStringSubmatch(r.Branch); m != nil {
		n, _ := strconv.ParseInt(m[1], 10, 64)
		out.Pr = &n
	}
	if r.StartedAt != "" {
		out.Started = ptr(r.StartedAt)
	}
	out.Completed = ptr(r.UpdatedAt)
	if d := msBetween(out.Started, out.Completed); d != nil {
		out.WallMs = d
	}
	for _, j := range jobs {
		c := deref(j.Conclusion)
		if c == "skipped" || j.CompletedAt == nil {
			continue
		}
		runner, hosted := ciRunner(j)
		reused := slices.ContainsFunc(j.Steps, func(s releaseWorkflowStep) bool { return s.Name == ciReuseStep && s.Conclusion == "success" })
		dj := contract.DeliveryJob{Name: j.Name, Conclusion: c, Runner: runner, Hosted: hosted, Reused: &reused, Url: optStr(j.URL)}
		if j.ID > 0 {
			dj.Id = &j.ID
		}
		if d := msBetween(&j.StartedAt, j.CompletedAt); d != nil {
			dj.DurationMs = *d
		}
		if d := msBetween(&j.CreatedAt, &j.StartedAt); d != nil {
			dj.WaitMs = *d
		}
		out.Jobs = append(out.Jobs, dj)
	}
	return out
}

// deliveryReuseUnread: a run stored before its jobs' reuse was read.
func deliveryReuseUnread(r contract.DeliveryRun) bool {
	return slices.ContainsFunc(r.Jobs, func(j contract.DeliveryJob) bool { return j.Reused == nil })
}

// msBetween: b-a in ms when both parse and b is not before a.
func msBetween(a, b *string) *int64 {
	if a == nil || b == nil {
		return nil
	}
	x, e1 := time.Parse(time.RFC3339, *a)
	y, e2 := time.Parse(time.RFC3339, *b)
	if e1 != nil || e2 != nil || y.Before(x) {
		return nil
	}
	d := y.Sub(x).Milliseconds()
	return &d
}

// uiServed: the UI version the site serves now (the independently installed UI when it matches this backend, else the
// bundled one), as appRoutes picks it.
func uiServed() string {
	if _, m, ok := selectedUIRelease(); ok && m.Version != "" {
		return m.Version
	}
	return version
}

type hostVersion struct{ version, at string }

// deliveryProblemData: what a delivery regression's owner problem records besides its cause and text.
type deliveryProblemData struct {
	Key        string   `json:"key"`
	Metric     string   `json:"metric"`
	BaselineMs int64    `json:"baselineMs"`
	CurrentMs  int64    `json:"currentMs"`
	Links      []string `json:"links"`
}

// deliveryHostsSeen: every host's observation as the delivery reads it (last seen in ms, executor version, update).
func deliveryHostsSeen(q *Request) ([]db.DeliveryHostsSeenRow, error) {
	return q.db().DeliveryHostsSeen(q.ctx())
}

// deliveryHostVersions: each host seen in the last hour with its executor version and when it got it (the healthy
// update's time when it names that version, else now).
func deliveryHostVersions(obs []db.DeliveryHostsSeenRow, now time.Time) map[string]hostVersion {
	out := map[string]hostVersion{}
	for _, o := range obs {
		v := o.Version
		if o.ID == "coordinator" || v == "" || now.UnixMilli()-int64(o.LastSeenMs) > 3600_000 {
			continue
		}
		u, ok := decodeUpdate(json.RawMessage(o.Update))
		if !ok || u.Version != v || u.State != "ok" {
			continue
		}
		at := u.At
		if at == "" {
			at = now.Format(time.RFC3339)
		}
		out[o.ID] = hostVersion{v, at}
	}
	return out
}

// deliveryObservation distinguishes exact installation from availability of a change.
// An older observation cannot establish availability before publication.
func deliveryObservation(tag, published string, hv hostVersion, now time.Time) (at string, exact bool) {
	if strings.HasPrefix(tag, "ui-") || hv.version == "" || versionLess(hv.version, releaseVersionOf(tag)) {
		return "", false
	}
	at = hv.at
	if at == "" || at < published {
		at = now.Format(time.RFC3339)
	}
	return at, hv.version == releaseVersionOf(tag)
}

// deliveryInstalls keeps executor updates on their existing observation path.
func deliveryInstalls(r *contract.DeliveryRelease, installsFrom string, hosts map[string]hostVersion, now time.Time) {
	if !deliveryReleaseTag(r.Tag) {
		return
	}
	if r.Installed == nil {
		r.Installed = map[string]string{}
	}
	if r.InstalledVersions == nil {
		r.InstalledVersions = map[string]string{}
	}
	if r.Available == nil {
		r.Available = map[string]string{}
	}
	if r.AvailabilityVersions == nil {
		r.AvailabilityVersions = map[string]string{}
	}
	if installsFrom == "" || r.Published < installsFrom {
		return
	}
	for h, hv := range hosts {
		at, exact := deliveryObservation(r.Tag, r.Published, hv, now)
		if at == "" {
			continue
		}
		if r.Available[h] == "" {
			r.Available[h] = at
			r.AvailabilityVersions[h] = hv.version
		}
		// Never attach today's version to a timestamp retained from a legacy observation.
		if exact && r.Installed[h] == "" {
			r.Installed[h] = at
			r.InstalledVersions[h] = hv.version
		}
	}
}

// deliveryUpdateObservations retains actual version-specific updater results, including refusals.
func deliveryUpdateObservations(r *contract.DeliveryRelease, obs []db.DeliveryHostsSeenRow) {
	if strings.HasPrefix(r.Tag, "ui-") {
		return
	}
	for _, o := range obs {
		u, ok := decodeUpdate(json.RawMessage(o.Update))
		if !ok || u.Version != releaseVersionOf(r.Tag) || u.At == "" {
			continue
		}
		if r.UpdateObservations == nil {
			r.UpdateObservations = map[string]contract.UpdateResult{}
		}
		h := o.ID
		if old, ok := r.UpdateObservations[h]; !ok || old.At < u.At {
			r.UpdateObservations[h] = u
		}
	}
}

// releaseVersionOf: v1.2.5 is 1.2.5; ui-1.2.3-v1.2.5 (ui-<backend>-v<UI version>, release.yml) is its UI version 1.2.5.
func releaseVersionOf(tag string) string {
	if m := uiReleaseTag.FindStringSubmatch(tag); m != nil {
		return m[1]
	}
	return strings.TrimPrefix(tag, "v")
}

// uiReleaseTag: ui-<backend>-v<UI version> as release.yml names a UI-only release; the UI version is the match.
var uiReleaseTag = regexp.MustCompile(`^ui-\d+(?:\.\d+)*-v(\d+(?:\.\d+)*)$`)

// uiOnlyRelease: a ui-<backend>-v<UI version> tag, a release of the web app alone that no host installs. It is delivered
// when the site serves its UI or a newer one, which contains it (a later UI release or a later native release's bundled
// UI), so its pull requests have no install stage. watch-landing.sh's ui_ready is the exact case of that.
func uiOnlyRelease(tag string) bool { return uiReleaseTag.MatchString(tag) }

// deliveryReleaseTag: a tag that delivers the merges it covers, a native v<version> or a UI-only release; both share one
// version sequence (release.yml). Any other tag is no Fleet release.
func deliveryReleaseTag(tag string) bool { return strings.HasPrefix(tag, "v") || uiOnlyRelease(tag) }

func queueAttemptCurrent(previous contract.DeliveryRun, next dhRun) bool {
	return next.Attempt < previous.Attempt ||
		next.Attempt == previous.Attempt && (previous.Started != nil || next.StartedAt == "")
}

// Keep a completed attempt observed by merge when a newer attempt belongs to a
// later time or has no evidence of when it ran.
func retainQueueAttempt(previous contract.DeliveryRun, next dhRun, merged string) (contract.DeliveryRun, bool, bool) {
	if merged == "" || previous.Completed == nil || *previous.Completed > merged ||
		next.Attempt <= previous.Attempt || (next.StartedAt != "" && next.StartedAt <= merged) {
		return previous, false, false
	}
	unplaced := queueUnplacedAttempts(previous, next)
	changed := !slices.Equal(previous.UnplacedAttempts, unplaced)
	previous.UnplacedAttempts = unplaced
	return previous, true, changed
}

func queueUnplacedAttempts(previous contract.DeliveryRun, next dhRun) []int64 {
	out := previous.UnplacedAttempts
	if next.StartedAt != "" {
		return slices.DeleteFunc(slices.Clone(out), func(attempt int64) bool { return attempt == next.Attempt })
	}
	if next.Attempt > 1 && !slices.Contains(out, next.Attempt) {
		return append(slices.Clone(out), next.Attempt)
	}
	return out
}

// deliveryDerive fills each pull request's queue fields, release, installs and durations from the runs and releases.
func deliveryDerive(prs []contract.DeliveryPr, runs []contract.DeliveryRun, releases []contract.DeliveryRelease) {
	mergedAt := map[string]string{}
	for _, p := range prs {
		mergedAt[p.MergeSha] = p.Merged
	}
	type rel struct {
		r      contract.DeliveryRelease
		covers string
	}
	var vs []rel
	for _, r := range releases {
		// A ui-* release is the release of the merges it covers too: release.yml cuts one instead of a v* release when
		// only the web app changed since the last release.
		if c := mergedAt[r.Target]; deliveryReleaseTag(r.Tag) && c != "" {
			vs = append(vs, rel{r, c})
		}
	}
	sort.Slice(vs, func(i, j int) bool { return vs[i].r.Published < vs[j].r.Published })
	byPR := map[int64][]contract.DeliveryRun{}
	for _, r := range runs {
		if r.Pr != nil {
			byPR[*r.Pr] = append(byPR[*r.Pr], r)
		}
	}
	for i := range prs {
		p := &prs[i]
		p.Enqueued, p.MqCiDone, p.QueueRuns, p.QueueRemovals, p.Flakes = nil, nil, 0, 0, 0
		rs := byPR[p.Number]
		sort.Slice(rs, func(a, b int) bool { return rs[a].Created < rs[b].Created })
		var lastGreen *string
		for _, r := range rs {
			if r.Created > p.Merged {
				continue // a later queue entry of a reused number cannot belong to this merge
			}
			p.QueueRuns++
			if p.Enqueued == nil {
				p.Enqueued = ptr(r.Created)
			}
			if r.Attempt > 1 && (r.Started == nil || *r.Started > p.Merged) {
				continue // The final attempt may be a rerun after the merge, with no retained outcome for the earlier attempt.
			}
			switch r.Conclusion {
			case "success":
				lastGreen = r.Completed
				if r.Sha == p.MergeSha {
					p.MqCiDone = r.Completed
				}
			case "failure", "timed_out":
				p.QueueRemovals++
				if p.PrCiDone != nil && *p.PrCiDone < r.Created {
					p.Flakes++ // the head that landed had passed before this failure: no new commit was needed
				}
			}
		}
		if p.MqCiDone == nil {
			p.MqCiDone = lastGreen
		}
		p.InstalledVersions, p.Available, p.AvailabilityVersions = nil, nil, nil
		p.UpdateObservations, p.TimingUnknown = nil, nil
		p.ReleaseSlotOverlapMs = nil
		p.Release, p.Released, p.UiOnSite, p.Installed = nil, nil, nil, map[string]string{}
		for _, v := range vs {
			if v.covers >= p.Merged {
				p.Release, p.Released, p.UiOnSite = ptr(v.r.Tag), ptr(v.r.Published), v.r.UiOnSite
				p.ReleaseSlotOverlapMs = releaseSlotOverlap(p.Merged, v.r)
				maps.Copy(p.Installed, v.r.Installed)
				p.UpdateObservations = maps.Clone(v.r.UpdateObservations)
				p.TimingUnknown = v.r.TimingUnknown
				p.InstalledVersions = maps.Clone(v.r.InstalledVersions)
				p.Available = maps.Clone(v.r.Available)
				p.AvailabilityVersions = maps.Clone(v.r.AvailabilityVersions)
				break
			}
		}
		var installed *string
		if at := p.Installed["coordinator"]; at != "" && p.InstalledVersions["coordinator"] == releaseVersionOf(deref(p.Release)) {
			installed = &at
		}
		var available *string
		if at := p.Available["coordinator"]; at != "" {
			available = &at
		}
		// Delivered: on the PDS18 coordinator, or, for a UI-only release, when the site serves its UI (no install stage).
		// Every pass derives this again from the stored records, so records stored before UI-only releases counted get it too.
		// UI on site is ui for a native release (mostly its coordinator install and restart) and ui_install for a UI-only
		// one (its own install by the UI updater): two populations, two keys, so neither baseline moves with the mix.
		done, uiKey := installed, "ui"
		if uiOnlyRelease(deref(p.Release)) {
			done, uiKey = p.UiOnSite, "ui_install"
		}
		d := map[string]*int64{
			"availability": msBetween(p.Released, available), "time_to_available": msBetween(&p.Opened, available),
			"pr_ci": msBetween(&p.Opened, p.PrCiDone), "enqueue": msBetween(p.PrCiDone, p.Enqueued), "queue": msBetween(p.Enqueued, p.MqCiDone),
			"merge": msBetween(p.MqCiDone, &p.Merged), "release": msBetween(&p.Merged, p.Released), "install": msBetween(p.Released, installed),
			uiKey: msBetween(p.Released, p.UiOnSite), "lead": msBetween(&p.Opened, &p.Merged), "total": msBetween(&p.Opened, done),
		}
		p.Durations = map[string]int64{}
		for k, v := range d {
			if v != nil {
				p.Durations[k] = *v
			}
		}
	}
}

// ---- statistics ----

// pctl: nearest rank, half up (as scripts/delivery-latency.sh).
func pctl(sorted []int64, q float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[min(len(sorted)-1, int(q*float64(len(sorted)-1)+0.5))]
}

type deliverySeries map[string][]deliveryValue

type deliveryValue struct {
	at  string // merge time (stages) or run creation (runs, jobs)
	ms  int64
	pr  int64
	url string
}

// deliveryValues: every measured value in [from, until) per stat key.
func deliveryValues(prs []contract.DeliveryPr, runs []contract.DeliveryRun, from, until string) deliverySeries {
	out := deliverySeries{}
	for _, p := range prs {
		if p.Merged < from || p.Merged >= until {
			continue
		}
		for k, v := range p.Durations {
			out[k] = append(out[k], deliveryValue{p.Merged, v, p.Number, p.Url})
		}
	}
	for _, r := range runs {
		if r.Created < from || r.Created >= until || r.Conclusion != "success" {
			continue // a failed or cancelled run's times say how far it got, not how long a landing takes
		}
		pr := int64(0)
		if r.Pr != nil {
			pr = *r.Pr
		}
		// A reused job ends in seconds and a full one in minutes: one percentile over both follows the share of reuse.
		// A job stored without the mark is unknown, so no sample either.
		worked := func(j contract.DeliveryJob) bool { return j.Reused != nil && !*j.Reused }
		if r.WallMs != nil && !slices.ContainsFunc(r.Jobs, func(j contract.DeliveryJob) bool { return !worked(j) }) {
			out["run"] = append(out["run"], deliveryValue{r.Created, *r.WallMs, pr, r.Url})
		}
		for _, j := range r.Jobs {
			if worked(j) {
				out["job:"+j.Name] = append(out["job:"+j.Name], deliveryValue{r.Created, j.DurationMs, pr, r.Url})
			}
			out["wait:"+j.Name] = append(out["wait:"+j.Name], deliveryValue{r.Created, j.WaitMs, pr, r.Url})
		}
	}
	for k := range out {
		sort.Slice(out[k], func(i, j int) bool { return out[k][i].at < out[k][j].at })
	}
	return out
}

// deliveryPending adds waits for release publication and for landings covered by site observations.
func deliveryPending(s deliverySeries, prs []contract.DeliveryPr, from, now, pendingFrom string) {
	add := func(k string, p contract.DeliveryPr, since string) {
		if d := msBetween(&since, &now); d != nil {
			s[k] = append(s[k], deliveryValue{p.Merged, *d, p.Number, p.Url})
		}
	}
	for _, p := range prs {
		if p.Merged < from || p.Merged >= now {
			continue
		}
		switch {
		case p.Released == nil:
			add("release", p, p.Merged)
		case pendingFrom != "" && *p.Released >= pendingFrom && p.Available["coordinator"] == "" && strings.HasPrefix(deref(p.Release), "v"):
			add("availability_wait", p, *p.Released)
		case pendingFrom != "" && *p.Released >= pendingFrom && p.UiOnSite == nil && uiOnlyRelease(deref(p.Release)):
			add("ui_wait", p, *p.Released) // a UI-only release not on the site yet, compared with ui_install
		}
	}
	for k := range s {
		sort.Slice(s[k], func(i, j int) bool { return s[k][i].at < s[k][j].at })
	}
}

func statKeyOrder(k string) string {
	if i := slices.Index(deliveryStageKeys, k); i >= 0 {
		return fmt.Sprintf("0%02d", i)
	}
	if k == "run" {
		return "1"
	}
	return "2" + k
}

func (s deliverySeries) stats() []contract.DeliveryStat {
	out := []contract.DeliveryStat{}
	for k, vs := range s {
		ms := make([]int64, len(vs))
		for i, v := range vs {
			ms[i] = v.ms
		}
		slices.Sort(ms)
		out = append(out, contract.DeliveryStat{Key: k, N: int64(len(ms)), P50Ms: pctl(ms, .5), P90Ms: pctl(ms, .9)})
	}
	sort.Slice(out, func(i, j int) bool { return statKeyOrder(out[i].Key) < statKeyOrder(out[j].Key) })
	return out
}

// deliveryAutomated: the first day of automatic releases and the merge queue as they run now; earlier days (manual
// releases, no queue) are history but never part of a baseline.
var deliveryAutomated = time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)

func init() {
	if t, err := time.Parse("2006-01-02", os.Getenv("FLEET_DELIVERY_BASELINE_FROM")); err == nil {
		deliveryAutomated = t // tests seed history days before the real start
	}
}

func baselineFrom(t time.Time) time.Time {
	if t.Before(deliveryAutomated) {
		return deliveryAutomated
	}
	return t
}

func deliveryWindow(prs []contract.DeliveryPr, runs []contract.DeliveryRun, from, until time.Time) contract.DeliveryBaseline {
	f, u := from.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339)
	b := contract.DeliveryBaseline{MetricBasis: ptr(deliveryBasis), From: f, Until: u, Stats: deliveryValues(prs, runs, f, u).stats(),
		QueueCi: &contract.DeliveryQueueCI{}}
	byPR := map[int64][]contract.DeliveryRun{}
	for _, r := range runs {
		if r.Pr != nil {
			byPR[*r.Pr] = append(byPR[*r.Pr], r)
		}
		if r.Created >= f && r.Created < u {
			b.Counts.Runs++
			if r.Conclusion == "failure" || r.Conclusion == "timed_out" {
				b.Counts.Removals++
			}
		}
	}
	for _, p := range prs {
		if p.Merged >= f && p.Merged < u {
			b.Counts.Prs++
			b.Counts.Flakes += p.Flakes
			if _, timed := p.Durations["queue"]; timed {
				reused := deliveryQueueReuse(queuePeakRun(p, byPR[p.Number]))
				switch {
				case reused == nil:
					b.QueueCi.Unknown++
				case *reused:
					b.QueueCi.Reused++
				default:
					b.QueueCi.Full++
				}
			}
		}
	}
	return b
}

func deliveryQueueReuse(run *contract.DeliveryRun) *bool {
	if run != nil {
		for _, job := range run.Jobs {
			if job.Name == "ui-stability" && job.Conclusion == "success" {
				return job.Reused
			}
		}
	}
	return nil
}

// ---- regression check ----

func deliveryRegressionCause(key string, metric contract.DeliveryMetric) string {
	return "problem:delivery:" + key + ":" + string(metric)
}

// deliveryCompare returns regressions and the causes whose percentiles could be compared in this check.
func deliveryCompare(prs []contract.DeliveryPr, cur deliverySeries, base contract.DeliveryBaseline, s contract.DeliverySettings) ([]contract.DeliveryRegression, map[string]bool) {
	bs := map[string]contract.DeliveryStat{}
	for _, b := range base.Stats {
		if ok := deliveryBasisStat(b.Key); ok != nil && !slices.Contains(ok, deref(base.MetricBasis)) {
			continue
		}
		bs[b.Key] = b
	}
	merged := slices.Clone(prs)
	sort.Slice(merged, func(i, j int) bool { return merged[i].Merged < merged[j].Merged })
	byNum := map[int64]contract.DeliveryPr{}
	for _, p := range prs {
		byNum[p.Number] = p
	}
	out := []contract.DeliveryRegression{}
	evaluated := map[string]bool{}
	for _, c := range cur.stats() {
		baselineKey := c.Key
		switch c.Key {
		case "availability_wait":
			baselineKey = "availability"
		case "ui_wait":
			baselineKey = "ui_install"
		}
		b, ok := bs[baselineKey]
		if !ok || c.N < s.MinSamples || b.N < s.MinSamples {
			continue
		}
		for _, m := range []struct {
			metric contract.DeliveryMetric
			cv, bv int64
		}{{contract.DeliveryMetricP50, c.P50Ms, b.P50Ms}, {contract.DeliveryMetricP90, c.P90Ms, b.P90Ms}} {
			evaluated[deliveryRegressionCause(c.Key, m.metric)] = true
			if float64(m.cv) <= float64(m.bv)*s.Ratio || m.cv-m.bv < s.MinDeltaMs {
				continue
			}
			r := contract.DeliveryRegression{Key: c.Key, Metric: m.metric, BaselineMs: m.bv, CurrentMs: m.cv, N: c.N, Links: []string{}}
			if m.bv > 0 {
				r.Ratio = math.Round(float64(m.cv)/float64(m.bv)*100) / 100
			}
			for _, v := range cur[c.Key] {
				if float64(v.ms) > float64(m.bv)*s.Ratio {
					if v.pr > 0 {
						r.FirstPr = ptr(v.pr)
					}
					r.Links = append(r.Links, v.url)
					break
				}
			}
			fpn := int64(-1)
			if r.FirstPr != nil {
				fpn = *r.FirstPr
			}
			if fp, ok := byNum[fpn]; ok {
				var good *contract.DeliveryPr
				for i := range merged {
					if merged[i].Merged < fp.Merged {
						good = &merged[i]
					}
				}
				last := merged[len(merged)-1] // not empty: fp is one of them
				if good != nil {
					r.LastGoodPr = ptr(good.Number)
					r.CompareUrl = ptr("https://github.com/" + ciOwner + "/" + ciRepo + "/compare/" + good.MergeSha + "..." + last.MergeSha)
					r.Links = append(r.Links, *r.CompareUrl)
				}
				if fp.Url != "" && !slices.Contains(r.Links, fp.Url) {
					r.Links = append(r.Links, fp.Url)
				}
			}
			out = append(out, r)
		}
	}
	return out, evaluated
}

func fmtMs(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%.1fh", d.Hours())
	case d >= time.Minute:
		return fmt.Sprintf("%.1fm", d.Minutes())
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

func deliveryQueueCIText(mix *contract.DeliveryQueueCI) string {
	if mix == nil {
		return "unavailable"
	}
	return fmt.Sprintf("%d reused, %d full, %d unknown", mix.Reused, mix.Full, mix.Unknown)
}

func deliveryRegressionText(r contract.DeliveryRegression, current, baseline contract.DeliveryBaseline) string {
	times := ""
	if r.Ratio > 0 {
		times = fmt.Sprintf("×%.1f, ", r.Ratio)
	}
	text := fmt.Sprintf("Delivery got slower: %s %s is %s over the last 24 h, baseline %s (%s%d values).", r.Key, strings.ToUpper(string(r.Metric)), fmtMs(r.CurrentMs), fmtMs(r.BaselineMs), times, r.N)
	if r.Key == "queue" {
		text += fmt.Sprintf(" Queue CI for timed PRs was %s (baseline %s).", deliveryQueueCIText(current.QueueCi), deliveryQueueCIText(baseline.QueueCi))
	}
	if r.FirstPr != nil {
		text += fmt.Sprintf(" First over the threshold: #%d", *r.FirstPr)
		if r.LastGoodPr != nil {
			text += fmt.Sprintf(", after #%d", *r.LastGoodPr)
		}
		text += "."
	}
	return text
}

// deliveryCheck compares the last 24 h with the named snapshot or the preceding 7 days.
// Only comparable checks can clear an open regression.
func deliveryCheck(q *Request, prs []contract.DeliveryPr, runs []contract.DeliveryRun, now time.Time, pendingFrom string) (contract.DeliveryRegressionsReply, error) {
	s, err := deliverySettingsOf(q)
	if err != nil {
		return contract.DeliveryRegressionsReply{}, err
	}
	day := now.Add(-24 * time.Hour)
	base := deliveryWindow(prs, runs, baselineFrom(day.AddDate(0, 0, -7)), day)
	if s.Baseline != "" {
		snaps, err := dhLoad[contract.DeliveryBaseline](q, "delivery-baseline")
		if err != nil {
			return contract.DeliveryRegressionsReply{}, err
		}
		for _, b := range snaps {
			if deref(b.Name) == s.Baseline {
				base = b
			}
		}
	}
	f, u := day.Format(time.RFC3339), now.Format(time.RFC3339)
	cur := deliveryValues(prs, runs, f, u)
	deliveryPending(cur, prs, f, u, pendingFrom)
	current := deliveryWindow(prs, runs, day, now)
	current.Stats = cur.stats() // with the pending waits the comparison uses
	regs, evaluated := deliveryCompare(prs, cur, base, s)
	var ps []Problem
	for _, r := range regs {
		// The pull request and compare links stay in the problem's data (links), never in its words (OR-38).
		ps = append(ps, Problem{Cause: deliveryRegressionCause(r.Key, r.Metric), Text: deliveryRegressionText(r, current, base), Rule: "delivery-regression", ProjectID: ciProject,
			Data: deliveryProblemData{r.Key, string(r.Metric), r.BaselineMs, r.CurrentMs, r.Links}})
	}
	if err := problemsSyncExcept(q, "delivery", ps, func(cause string) (*Problem, bool) {
		return nil, !evaluated[cause]
	}); err != nil {
		return contract.DeliveryRegressionsReply{}, err
	}
	// An open problem shows the latest numbers and range, not those of the check that opened it.
	for _, p := range ps {
		if err := q.db().DeliveryProblemRefresh(q.ctx(), db.DeliveryProblemRefreshParams{Cause: p.Cause, Text: p.Text, Data: jsonBytes(p.Data)}); err != nil {
			return contract.DeliveryRegressionsReply{}, err
		}
	}
	out := contract.DeliveryRegressionsReply{CheckedAt: ptr(u), Baseline: &base, Current: &current, Regressions: regs, Settings: s}
	return out, dhPut(q, "delivery-check", "delivery-check", out)
}

// ---- operations ----

func deliveryMay(q *Request) error {
	if q.person != nil && !mayAccessProjectID(q.person, ciProject) {
		return fail(404, "Unknown project")
	}
	return nil
}

func deliveryTime(s string, def time.Time) (string, error) {
	if s == "" {
		return def.UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(time.RFC3339), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Format(time.RFC3339), nil
	}
	return "", fail(400, "time: RFC 3339 or YYYY-MM-DD: "+s)
}

func deliveryHistory(q *Request, r *contract.DeliveryHistoryRequest) (contract.DeliveryHistoryReply, error) {
	out := contract.DeliveryHistoryReply{Repo: ciOwner + "/" + ciRepo, Prs: []contract.DeliveryPr{}, Runs: []contract.DeliveryRun{}, Releases: []contract.DeliveryRelease{}}
	if err := deliveryMay(q); err != nil {
		return out, err
	}
	// The history holds one repository: a number of another project would name an unrelated pull request.
	if project, _ := jsonText(r.Rest["projectId"]); project != "" && project != ciProject {
		return out, fail(400, "delivery_history holds only "+out.Repo+"; read publishing_status with projectId "+project+" instead")
	}
	now := time.Now()
	from, err := deliveryTime(deref(r.Since), now.AddDate(0, 0, -7))
	if err != nil {
		return out, err
	}
	until, err := deliveryTime(deref(r.Until), now.Add(time.Hour))
	if err != nil {
		return out, err
	}
	st, err := dhStateOf(q)
	if err != nil {
		return out, err
	}
	out.RefreshedAt, out.BackfilledFrom, out.InstallsFrom, out.Problem = optStr(st.RefreshedAt), optStr(st.BackfilledFrom), optStr(st.InstallsFrom), optStr(st.Problem)
	prs, err := dhLoad[contract.DeliveryPr](q, "delivery-pr")
	if err != nil {
		return out, err
	}
	runs, err := dhLoad[contract.DeliveryRun](q, "delivery-run")
	if err != nil {
		return out, err
	}
	rels, err := dhLoad[contract.DeliveryRelease](q, "delivery-release")
	if err != nil {
		return out, err
	}
	tag := deref(r.Release)
	releasePRs := map[int64]bool{}
	for _, p := range prs {
		byDate := tag == "" && r.Number == nil && p.Merged >= from && p.Merged < until
		if r.Number != nil && p.Number == *r.Number || tag != "" && deref(p.Release) == tag || byDate {
			releasePRs[p.Number] = true
			out.Prs = append(out.Prs, p)
		}
	}
	for _, x := range runs {
		if r.Number != nil && x.Pr != nil && *x.Pr == *r.Number || tag != "" && x.Pr != nil && releasePRs[*x.Pr] || tag == "" && r.Number == nil && x.Created >= from && x.Created < until {
			out.Runs = append(out.Runs, x)
		}
	}
	for _, x := range rels {
		if tag != "" && x.Tag == tag || tag == "" && r.Number == nil && x.Published >= from && x.Published < until || r.Number != nil && slices.ContainsFunc(out.Prs, func(p contract.DeliveryPr) bool { return deref(p.Release) == x.Tag }) {
			if x.Workflow == nil && deliveryReleaseTag(x.Tag) {
				x.Workflow = &contract.DeliveryReleaseWorkflow{Status: "unknown"}
			}
			out.Releases = append(out.Releases, x)
		}
	}
	sortDeliveryEvents(out.Prs, out.Runs)
	sort.Slice(out.Releases, func(i, j int) bool { return out.Releases[i].Published < out.Releases[j].Published })
	return out, nil
}

func sortDeliveryEvents(prs []contract.DeliveryPr, runs []contract.DeliveryRun) {
	sort.Slice(prs, func(i, j int) bool { return prs[i].Merged < prs[j].Merged })
	sort.Slice(runs, func(i, j int) bool { return runs[i].Created < runs[j].Created })
}

func deliveryBaselineReply(q *Request, days int64) (contract.DeliveryBaselineReply, error) {
	out := contract.DeliveryBaselineReply{Snapshots: []contract.DeliveryBaseline{}, Trend: []contract.DeliveryTrendDay{}}
	if days <= 0 {
		days = 7
	}
	days = min(days, 60)
	prs, err := dhLoad[contract.DeliveryPr](q, "delivery-pr")
	if err != nil {
		return out, err
	}
	runs, err := dhLoad[contract.DeliveryRun](q, "delivery-run")
	if err != nil {
		return out, err
	}
	now := time.Now().UTC()
	out.Rolling = deliveryWindow(prs, runs, baselineFrom(now.AddDate(0, 0, -7)), now) // the baseline is 7 days whatever the trend's length
	if out.Snapshots, err = dhLoad[contract.DeliveryBaseline](q, "delivery-baseline"); err != nil {
		return out, err
	}
	sort.Slice(out.Snapshots, func(i, j int) bool { return deref(out.Snapshots[i].At) < deref(out.Snapshots[j].At) })
	today := now.Truncate(24 * time.Hour)
	for d := today.AddDate(0, 0, -int(days)+1); !d.After(today); d = d.AddDate(0, 0, 1) {
		var st []contract.DeliveryStat
		for _, s := range deliveryWindow(prs, runs, d, d.AddDate(0, 0, 1)).Stats {
			if !strings.Contains(s.Key, ":") { // stages and run; jobs are in rolling and history
				st = append(st, s)
			}
		}
		if st == nil {
			st = []contract.DeliveryStat{}
		}
		out.Trend = append(out.Trend, contract.DeliveryTrendDay{Day: d.Format("2006-01-02"), Stats: st})
	}
	out.Settings, err = deliverySettingsOf(q)
	return out, err
}

func deliveryBaseline(q *Request, r *contract.DeliveryBaselineRequest) (contract.DeliveryBaselineReply, error) {
	if err := deliveryMay(q); err != nil {
		return contract.DeliveryBaselineReply{}, err
	}
	days := int64(7)
	if r.Days != nil {
		days = *r.Days
	}
	return deliveryBaselineReply(q, days)
}

func deliveryBaselineSet(q *Request, r *contract.DeliveryBaselineSetRequest) (contract.DeliveryBaselineReply, error) {
	if !fullAccess(q.person) {
		return contract.DeliveryBaselineReply{}, fail(403, "Only the owner or full access sets the delivery baseline")
	}
	if name := strings.TrimSpace(deref(r.Snapshot)); r.Snapshot != nil {
		if name == "" || len(name) > 120 {
			return contract.DeliveryBaselineReply{}, fail(400, "snapshot: a name of 1 to 120 characters")
		}
		b, err := deliveryBaselineReply(q, 7)
		if err != nil {
			return b, err
		}
		snap := b.Rolling
		snap.Name, snap.At = ptr(name), ptr(time.Now().UTC().Format(time.RFC3339))
		if err := dhPut(q, "delivery-baseline", "delivery-baseline:"+name, snap); err != nil {
			return b, err
		}
	}
	if r.Remove != nil {
		name := strings.TrimSpace(*r.Remove)
		if err := q.db().DeliveryBaselineDelete(q.ctx(), name); err != nil {
			return contract.DeliveryBaselineReply{}, err
		}
		// The check must not compare with a snapshot that is gone while the settings still name it.
		if s, err := deliverySettingsOf(q); err != nil {
			return contract.DeliveryBaselineReply{}, err
		} else if s.Baseline == name {
			s.Baseline = ""
			if err := deliverySettingsPut(q, s); err != nil {
				return contract.DeliveryBaselineReply{}, err
			}
		}
	}
	if s := r.Settings; s != nil {
		s.Baseline = strings.TrimSpace(s.Baseline)
		if s.Ratio <= 1 || s.MinSamples < 1 || s.MinDeltaMs < 0 {
			return contract.DeliveryBaselineReply{}, fail(400, "settings: ratio above 1, minSamples at least 1, minDeltaMs not negative")
		}
		if s.Baseline != "" {
			known, err := q.db().DeliveryBaselineExists(q.ctx(), s.Baseline)
			if err != nil {
				return contract.DeliveryBaselineReply{}, err
			}
			if !known {
				return contract.DeliveryBaselineReply{}, fail(404, "Unknown baseline snapshot "+s.Baseline)
			}
		}
		if err := deliverySettingsPut(q, *s); err != nil {
			return contract.DeliveryBaselineReply{}, err
		}
	}
	return deliveryBaselineReply(q, 7)
}

func deliveryRegressionsOp(q *Request, r *contract.DeliveryRegressionsRequest) (contract.DeliveryRegressionsReply, error) {
	if err := deliveryMay(q); err != nil {
		return contract.DeliveryRegressionsReply{}, err
	}
	if r.Check != nil && *r.Check {
		if !fullAccess(q.person) {
			return contract.DeliveryRegressionsReply{}, fail(403, "Only the owner or full access runs the check")
		}
		var c contract.DeliveryRegressionsReply
		// The check writes questions: a read operation's transaction cannot, so it runs in its own.
		err := q.app.store.Write(q.ctx(), nil, []string{GLOBAL}, func(w *Request) error {
			prs, err := dhLoad[contract.DeliveryPr](w, "delivery-pr")
			if err != nil {
				return err
			}
			runs, err := dhLoad[contract.DeliveryRun](w, "delivery-run")
			if err != nil {
				return err
			}
			st, err := dhStateOf(w)
			if err != nil {
				return err
			}
			releases, err := dhLoad[contract.DeliveryRelease](w, "delivery-release")
			if err != nil {
				return err
			}
			site, err := readDeliverySiteEvidence(w)
			if err != nil {
				return err
			}
			// Sightings can be newer than the retained PR history when a forge read fails.
			for i := range releases {
				site.reconcile(&releases[i], st.InstallsFrom)
			}
			deliveryDerive(prs, runs, releases)
			now := time.Now().UTC()
			c, err = deliveryCheck(w, prs, runs, now, site.pendingFrom(now, st.InstallsFrom))
			return err
		})
		return c, err
	}
	d, err := q.db().DeliveryCheckPayload(q.ctx())
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return contract.DeliveryRegressionsReply{}, err
	}
	if err == nil {
		var c contract.DeliveryRegressionsReply
		if json.Unmarshal(d, &c) == nil {
			return c, nil
		}
	}
	s, err := deliverySettingsOf(q)
	return contract.DeliveryRegressionsReply{Regressions: []contract.DeliveryRegression{}, Settings: s}, err
}
