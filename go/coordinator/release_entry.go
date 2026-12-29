// When Fleet's own server release starts (docs/designs/fleet-delivery-pipeline.md, "When a release starts"): the first
// merge that somebody waits for starts an hour, then one release takes everything. The Schedule entry "Fleet release"
// looks every five minutes. It stores nothing: each look reads the merges, the tasks and GitHub's runs again.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

const (
	releasePatience = time.Hour        // how long somebody may wait while changes gather
	releaseRetry    = 20 * time.Minute // after a run that failed
	releaseOverdue  = 2 * time.Hour    // from then on a Problem says that nothing starts
	releaseLookGap  = 5 * time.Minute
)

type releaseMerge struct {
	at     time.Time
	atOnce bool // its label says so: release:now or security
}

// releaseQueue: the merges of Fleet's repository that no release contains, from the recorded delivery history. The last
// delivery read (deliveryLast) does not serve here: it holds one page of closed requests, which an hour can overflow.
type releaseQueue struct {
	waited     []releaseMerge // an open task waits for the installation, or the label says at once; oldest first
	riding     []releaseMerge // nobody waits: they go along with the next release; oldest first
	readAt     time.Time      // the start of the history pass that read GitHub
	badInstall bool           // the last installation of the server was refused, rolled back or failed
}

func readReleaseQueue(q *Request) (releaseQueue, error) {
	var out releaseQueue
	state, err := q.db().DeliveryHistoryState(q.ctx())
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.readAt = forgeTime(state.RefreshedAt)
	merges, err := q.db().UnreleasedMerges(q.ctx(), db.UnreleasedMergesParams{ProjectID: ciProject, Target: "publishing:" + githubPublicRepo})
	if err != nil {
		return out, err
	}
	for _, row := range merges {
		m := releaseMerge{forgeTime(row.Merged), row.AtOnce}
		waits := m.atOnce
		if !waits && row.TaskID != "" {
			t, err := q.db().TaskGet(q.ctx(), row.TaskID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return out, err
			}
			if openTask[string(t.State)] {
				if waits, err = taskAwaitsDelivery(q, t); err != nil {
					return out, err
				}
			}
		}
		if waits {
			out.waited = append(out.waited, m)
		} else {
			out.riding = append(out.riding, m)
		}
	}
	if host := pds18Host(); host != "" {
		out.badInstall, err = q.db().ProblemBadInstall(q.ctx(), "update:"+host+":")
	}
	return out, err
}

// starts: when the next release is due; false: nobody waits. After a bad installation there is no hour, so changes go
// one at a time until one installation was clean.
func (r releaseQueue) starts() (time.Time, bool) {
	if len(r.waited) == 0 {
		return time.Time{}, false
	}
	oldest := r.waited[0].at
	if r.badInstall || slices.ContainsFunc(r.waited, func(m releaseMerge) bool { return m.atOnce }) {
		return oldest, true
	}
	return oldest.Add(releasePatience), true
}

// after leaves out the merges that a run has already found to hold nothing to release.
func (r releaseQueue) after(looked time.Time) releaseQueue {
	r.waited = slices.DeleteFunc(slices.Clone(r.waited), func(m releaseMerge) bool { return !m.at.After(looked) })
	return r
}

// evidence is the line of the entry on the Schedule page.
func (r releaseQueue) evidence(now time.Time) string {
	text := "Nobody waits for a merged change."
	if at, ok := r.starts(); ok {
		switch text = counted(len(r.waited), "merged change that somebody waits for", "merged changes that somebody waits for"); {
		case now.Before(at):
			text += ": gathering into one version until " + at.UTC().Format("15:04 UTC") + "."
		case r.badInstall:
			text += ": no gathering until an installation is clean."
		default:
			text += ": due for a release."
		}
	}
	if n := len(r.riding); n > 0 {
		text += " " + counted(n, "other goes", "others go") + " along with the next release, the oldest merged " + r.riding[0].at.UTC().Format("2 Jan 15:04 UTC") + "."
	}
	return text
}

func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// releaseRuns: what GitHub's runs of today and yesterday say about a start now.
type releaseRuns struct {
	busy   bool      // one has not finished
	ended  time.Time // the newest end of one
	failed time.Time // the newest failure; a later run for the web alone may have released nothing
	paused time.Time // the newest start that the pause stopped
	looked time.Time // the newest start by Fleet that found nothing to release
}

func readReleaseRuns(read func(any, string, ...string) error, days map[string][]dhRun, now time.Time) (releaseRuns, error) {
	var out releaseRuns
	var started dhRun
	runs, err := releaseWorkflowRuns(read, days, now.UTC())
	if err != nil {
		return out, err
	}
	for _, r := range runs {
		switch {
		case r.Branch != "main":
			continue
		case r.Status != "completed":
			out.busy = true
			continue
		}
		out.ended = later(out.ended, forgeTime(r.UpdatedAt))
		if deref(r.Conclusion) != "success" {
			out.failed = later(out.failed, forgeTime(r.UpdatedAt))
		}
		if r.Title == projectpublisher.ReleasePausedTitle {
			out.paused = later(out.paused, forgeTime(r.CreatedAt))
		} else if r.Actor.Login == projectpublisher.Actor && deref(r.Conclusion) == "success" && r.CreatedAt > started.CreatedAt {
			started = r
		}
	}
	if started.ID == 0 {
		return out, nil
	}
	var result struct {
		Jobs []releaseWorkflowJob `json:"jobs"`
	}
	if err := read(&result, "run_jobs", "run_id", fmt.Sprint(started.ID)); err != nil {
		return out, err
	}
	// The gate said "nothing to release". A run that ends unpublished because main changed a workflow did qualify.
	if slices.ContainsFunc(result.Jobs, func(j releaseWorkflowJob) bool {
		return j.Name == "qualify" && deref(j.Conclusion) == "skipped"
	}) {
		out.looked = forgeTime(started.CreatedAt)
	}
	return out, nil
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// releaseLook is one look of the entry; "" when it starts nothing.
func releaseLook(q *Request, now time.Time, read func(any, string, ...string) error, start func(*Request) (contract.PublishingReleaseStartReply, error)) (string, error) {
	var queue releaseQueue
	if err := q.app.store.Read(q.ctx(), nil, func(r *Request) (err error) {
		queue, err = readReleaseQueue(r)
		return err
	}); err != nil {
		return "", err
	}
	if at, ok := queue.starts(); !ok || now.Before(at) {
		return "", nil
	}
	runs, err := readReleaseRuns(read, map[string][]dhRun{}, now)
	if err != nil {
		return "", &opWait{now.Add(releaseLookGap), "GitHub's release runs could not be read: " + err.Error()}
	}
	if runs.busy || runs.ended.After(queue.readAt) || // what that run released is not read yet
		now.Sub(runs.failed) < releaseRetry ||
		now.Sub(runs.paused) < releasePatience {
		return "", nil
	}
	queue = queue.after(runs.looked)
	if at, ok := queue.starts(); !ok || now.Before(at) {
		return "", nil
	}
	out, err := start(q)
	switch {
	case err != nil:
		return "", err
	case out.State == contract.PublishingReleaseStartStateStarted:
		return "Started a release for " + counted(len(queue.waited), "change", "changes") + " that somebody waits for: " + deref(out.Url), nil
	case out.State == contract.PublishingReleaseStartStatePaused:
		return "Releases are paused (FLEET_RELEASE_PAUSE): " + deref(out.Url), nil
	}
	return "", nil
}

// watchWaitingRelease keeps one Problem while a merge that somebody waits for has had no release for two hours. It covers
// what the entry cannot report itself: the entry is paused, deleted or looks and starts nothing. A pause on purpose
// moves the start of the two hours; failed runs have their own Problem. It runs after the history pass has stored what it read.
func watchWaitingRelease(ctx context.Context, a *App, now time.Time, read func(any, string, ...string) error, days map[string][]dhRun) error {
	runs, err := readReleaseRuns(read, days, now)
	if err != nil {
		return fmt.Errorf("release runs: %w", err)
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		queue, err := readReleaseQueue(q)
		if err != nil {
			return err
		}
		failing, err := q.db().ProblemIsOpen(q.ctx(), "problem:release-runs")
		if err != nil {
			return err
		}
		queue = queue.after(runs.looked)
		var current []Problem
		if !failing && len(queue.waited) > 0 && now.Sub(later(queue.waited[0].at, runs.paused)) >= releaseOverdue {
			current = []Problem{{Cause: "problem:release-waits", ProjectID: ciProject, RefreshText: true, Unowned: true,
				Text: fmt.Sprintf("No release has taken %s since %s. See the entry \"Fleet release\" in Schedule; publishing_release_start starts one now.",
					counted(len(queue.waited), "merged change that somebody waits for", "merged changes that somebody waits for"), queue.waited[0].at.UTC().Format("2 Jan 15:04 UTC"))}}
		}
		return problemsSync(q, "release-waits", current)
	})
}

// githubFleetRead reads Fleet's own repository through the github connection, as the delivery history does.
func githubFleetRead(ctx context.Context, a *App) func(any, string, ...string) error {
	return func(into any, tool string, kv ...string) error {
		args := map[string]string{"owner": ciOwner, "repo": ciRepo}
		for i := 0; i+1 < len(kv); i += 2 {
			args[kv[i]] = kv[i+1]
		}
		b, err := githubReadKeyed(ctx, a, ciProject, tool, args)
		if err == nil {
			err = json.Unmarshal(b, into)
		}
		return err
	}
}
