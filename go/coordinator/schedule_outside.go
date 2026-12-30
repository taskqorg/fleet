package main

// schedule_outside (docs/designs/fleet-triggers.md "Schedule"): the entries that run outside Fleet, read from where
// they run when somebody asks. Nothing polls it, and schedule_view stays on the database. Failed server reads
// are reported separately from schedules.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

func init() { op("schedule_outside", scheduleOutside) }

// scheduleOutsideLimit: how long one source (GitHub, one server) may take.
const scheduleOutsideLimit = 8 * time.Second

// The fixed workflow sources in Fleet's repository (.github/workflows).
var scheduleWorkflows = []struct{ file, scheduledCadence string }{
	{"pins.yml", "Every day 03:43 UTC"},
	{"vuln.yml", "Every day 04:17 UTC"},
	{deliveryReleaseWorkflowFile, ""},
}

func scheduleOutside(q *Request, r *contract.ScheduleOutsideRequest) (contract.ScheduleOutsideReply, error) {
	out := contract.ScheduleOutsideReply{Rows: []contract.ScheduleRow{}}
	now := time.Now().UTC()
	row := func(id, name, does, when string) contract.ScheduleRow {
		return contract.ScheduleRow{Id: id, Group: contract.ScheduleGroupOutside, Name: name, Does: does, When: when, State: contract.ScheduleStateUnknown}
	}
	want := deref(r.ProjectId)
	entry := deref(r.EntryId)
	if (want == "" || want == ciProject) && mayAccessProjectID(q.person, ciProject) {
		ctx, cancel := context.WithTimeout(q.ctx(), scheduleOutsideLimit)
		for _, w := range scheduleWorkflows {
			if entry != "" && entry != "workflow:"+w.file {
				continue
			}
			wf := row("workflow:"+w.file, w.file, "GitHub runs this workflow of "+ciOwner+"/"+ciRepo, "Trigger unknown")
			wf.ProjectId, wf.Source, wf.Target, wf.HasHistory = ptr(ciProject), ptr("GitHub"), ptr(ciOwner+"/"+ciRepo), ptr(true)
			if entry != "" {
				out.History = scheduleWorkflowHistory(ctx, q.app, w.file, deref(r.RunId), now)
				out.Rows = append(out.Rows, wf)
				break
			}
			last, err := lastScheduleWorkflowRun(ctx, q.app, w.file, now)
			if err != nil {
				wf.Reason = scheduleOutsideReason(now, contract.ScheduleReasonKindUnavailable, "GitHub could not be read")
			} else if at, err := time.Parse(time.RFC3339, last.CreatedAt); err == nil {
				run := scheduleGitHubRun(last)
				wf.Group, wf.When = scheduleWorkflowTrigger(last.Event, w.file, w.scheduledCadence)
				wf.LastAt, wf.State, wf.LastResult, wf.Open = formatTimeOpt(&at), contract.ScheduleStateOk, &run, run.Open
				if failedRequiredCI(deref(last.Conclusion)) {
					wf.State = contract.ScheduleStateFailed
					wf.Reason = scheduleOutsideReason(now, contract.ScheduleReasonKindFailure, "Last workflow run failed")
				}
			} else {
				wf.Reason = scheduleOutsideReason(now, contract.ScheduleReasonKindUnavailable, "No run reported in two days")
			}
			out.Rows = append(out.Rows, wf)
		}
		cancel()
	}
	if want != "" || entry != "" {
		return out, nil // a server serves several projects; its timers are not one project's
	}
	// An agent's run carries its director's rights, not narrowed to the run's project, while its own server_timers
	// covers only the servers open to that project: here it would read more than it may.
	if byAgent(q) {
		out.Note = ptr("An agent reads server timers with server_timers, for the servers of its own project.")
		return out, nil
	}
	if !fullAccess(q.person) {
		out.Note = ptr("Server timers show to a person with full access only.")
		return out, nil
	}
	type source struct {
		connection, project string
		whole               bool
	}
	servers, order := map[string]source{}, []string{}
	// A long read runs outside a transaction: the connections and their grants are one short read of their own.
	if err := q.app.store.Read(q.ctx(), q, func(q *Request) error {
		conns, err := apiConnectionAll(q)
		if err != nil {
			return err
		}
		for _, c := range conns {
			if c.Intake != "all" || c.Provider != serverCommandsProvider {
				continue
			}
			g, err := accessGrantServing(q, c.Name)
			if err != nil {
				return err
			}
			if g == nil {
				continue
			}
			have, known := servers[g.ServerID]
			if !known {
				order = append(order, g.ServerID)
			} else if have.whole || !serverWholeHost(g.Scope) {
				continue // the grant of the whole host lists every timer
			}
			servers[g.ServerID] = source{c.Name, g.ProjectID, serverWholeHost(g.Scope)}
		}
		return nil
	}); err != nil {
		return out, err
	}
	for _, id := range order {
		ctx, cancel := context.WithTimeout(q.ctx(), scheduleOutsideLimit)
		rows, cause := serverTimerRows(ctx, q, id, servers[id].connection, servers[id].project, row)
		cancel()
		if cause != "" {
			out.UnavailableSources = append(out.UnavailableSources, contract.ScheduleUnavailableSource{
				Source: id, Cause: cause, ObservedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
		out.Rows = append(out.Rows, rows...)
	}
	return out, nil
}

func scheduleWorkflowTrigger(event, workflow, scheduledCadence string) (contract.ScheduleGroup, string) {
	switch event {
	case "schedule":
		return contract.ScheduleGroupRepeating, firstString(scheduledCadence, "Scheduled")
	case "workflow_dispatch":
		return contract.ScheduleGroupNotify, "On " + strings.TrimSuffix(workflow, ".yml") + " dispatch"
	case "":
		return contract.ScheduleGroupOutside, "Trigger unknown"
	default:
		return contract.ScheduleGroupNotify, "On event · " + strings.ReplaceAll(event, "_", " ")
	}
}

func scheduleOutsideReason(at time.Time, kind contract.ScheduleReasonKind, text string) *contract.ScheduleReason {
	return &contract.ScheduleReason{Kind: kind, Text: text, ObservedAt: *formatTimeOpt(&at)}
}

func scheduleGitHubRun(run dhRun) contract.ScheduleRun {
	id := strconv.FormatInt(run.ID, 10)
	link := fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d", ciOwner, ciRepo, run.ID)
	if run.Attempt > 0 {
		link += "/attempts/" + strconv.FormatInt(run.Attempt, 10)
	}
	row := contract.ScheduleRun{
		Id: id + ":" + strconv.FormatInt(run.Attempt, 10), At: run.CreatedAt,
		State: firstString(deref(run.Conclusion), run.Status), Open: &link, Attempt: ptr(run.Attempt),
	}
	if run.Status == "completed" {
		row.EndedAt = optStr(run.UpdatedAt) // GitHub reports the last run update, not an execution end timestamp.
	}
	return row
}

func scheduleWorkflowHistory(ctx context.Context, a *App, workflow, runID string, now time.Time) *contract.ScheduleHistory {
	first := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -6)
	out := &contract.ScheduleHistory{
		From: first.Format(time.DateOnly), Through: *formatTimeOpt(&now), Complete: true, Runs: []contract.ScheduleRun{},
	}
	read := func(dst any, tool string, args ...string) error {
		params := map[string]string{"owner": ciOwner, "repo": ciRepo}
		for i := 0; i < len(args); i += 2 {
			params[args[i]] = args[i+1]
		}
		raw, err := githubReadKeyed(ctx, a, ciProject, tool, params)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, dst)
	}
	if runID != "" {
		out.JobsUnavailable = ptr(true)
	}
	seen := map[string]bool{}
	for day := now.UTC(); day.Format(time.DateOnly) >= out.From; day = day.AddDate(0, 0, -1) {
		for page := 1; page <= 10; page++ { // GitHub caps a filtered listing at 1,000 runs.
			var result struct {
				Runs []dhRun `json:"workflow_runs"`
			}
			if err := read(&result, "schedule_workflow_runs_day", "workflow", workflow,
				"date", day.Format(time.DateOnly), "page", strconv.Itoa(page)); err != nil {
				out.Complete = false
				break
			}
			for _, run := range result.Runs {
				at, err := time.Parse(time.RFC3339, run.CreatedAt)
				if run.ID <= 0 || err != nil || at.Before(first) || at.After(now) {
					continue
				}
				row := scheduleGitHubRun(run)
				if !seen[row.Id] {
					out.Runs, seen[row.Id] = append(out.Runs, row), true
				}
				if runID == row.Id && run.Attempt > 0 {
					var jobs struct {
						Total int     `json:"total_count"`
						Jobs  []ciJob `json:"jobs"`
					}
					err := read(&jobs, "run_attempt_jobs", "run_id", strconv.FormatInt(run.ID, 10), "attempt", strconv.FormatInt(run.Attempt, 10))
					out.JobsUnavailable = ptr(err != nil || jobs.Total != len(jobs.Jobs))
					for _, job := range jobs.Jobs {
						if job.ID > 0 && job.RunID == run.ID && job.RunAttempt == run.Attempt {
							link := fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d/job/%d", ciOwner, ciRepo, run.ID, job.ID)
							out.Jobs = append(out.Jobs, contract.ScheduleJob{Name: job.Name, State: firstString(deref(job.Conclusion), job.Status), Open: &link})
						} else {
							out.JobsUnavailable = ptr(true)
						}
					}
				}
			}
			if len(result.Runs) < 100 {
				break
			}
			if page == 10 {
				out.Complete = false
			}
		}
	}
	slices.SortFunc(out.Runs, func(a, b contract.ScheduleRun) int { return strings.Compare(b.At, a.At) })
	return out
}

// lastScheduleWorkflowRun reads the newest finished run today or yesterday, regardless of its event.
func lastScheduleWorkflowRun(ctx context.Context, a *App, workflow string, now time.Time) (last dhRun, err error) {
	for day := 0; day < 2 && last.ID == 0; day++ {
		raw, err := githubReadKeyed(ctx, a, ciProject, "schedule_workflow_runs_day", map[string]string{"owner": ciOwner, "repo": ciRepo,
			"workflow": workflow, "date": now.AddDate(0, 0, -day).Format(time.DateOnly), "page": "1"})
		if err != nil {
			return last, err
		}
		var page struct {
			Runs []dhRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return last, err
		}
		for _, run := range page.Runs {
			if run.Status == "completed" && run.CreatedAt > last.CreatedAt {
				last = run
			}
		}
	}
	return last, nil
}

// serverTimerRows reads a server's timers with the fixed read command of server_timers, through the gateway, on a
// read pass issued for this person: the pass names the person as its director, so the gateway's record of the call
// does too. No other command and no change is possible on this path.
// systemTimers: timers the operating system ships, by name. The page folds them into one closed line. A name that is not
// here counts as ours, so a backup or a check can never be folded away by mistake.
var systemTimers = []string{"apt-daily", "apt-daily-upgrade", "atop-rotate", "dpkg-db-backup", "e2scrub_all", "fstrim", "fwupd-refresh",
	"logrotate", "man-db", "mdcheck_continue", "mdcheck_start", "mdmonitor-oneshot", "motd-news", "plocate-updatedb", "sysstat-collect",
	"sysstat-rotate", "sysstat-summary", "systemd-tmpfiles-clean", "ua-timer", "update-notifier-download", "update-notifier-motd"}

func serverTimerRows(ctx context.Context, q *Request, server, connection, project string, row func(id, name, does, when string) contract.ScheduleRow) ([]contract.ScheduleRow, contract.ScheduleSourceCause) {
	token, release, err := readTokenForPerson(ctx, q.app, connection, project, q.person.Email)
	if err != nil {
		var denied *HTTPError
		if errors.Is(err, errConnUnavailable) || errors.As(err, &denied) && denied.Code == 403 {
			return nil, contract.ScheduleSourceCauseAuthorization
		}
		return nil, contract.ScheduleSourceCauseUnavailable
	}
	defer release()
	line := gatewayCall(ctx, token, connection, "server_timers", json.RawMessage(`{}`), true)
	return scheduleTimerReply(server, line, row)
}

func scheduleTimerReply(server string, line contract.CallLine, row func(id, name, does, when string) contract.ScheduleRow) ([]contract.ScheduleRow, contract.ScheduleSourceCause) {
	if line.Outcome != contract.CallOutcomeOk {
		if line.Status == 401 || line.Status == 403 {
			return nil, contract.ScheduleSourceCauseAuthorization
		}
		if deref(line.ErrorCode) == "invalid-response" {
			return nil, contract.ScheduleSourceCauseUnreadable
		}
		return nil, contract.ScheduleSourceCauseUnavailable
	}
	var reply struct {
		Timers []struct {
			Timer        string     `json:"timer"`
			Service      string     `json:"service"`
			NextAt       *time.Time `json:"next"`
			LastAt       *time.Time `json:"last"`
			ServiceState struct {
				State string `json:"state"`
			} `json:"serviceState"`
		} `json:"timers"`
	}
	if err := json.Unmarshal(line.Output, &reply); err != nil || reply.Timers == nil {
		return nil, contract.ScheduleSourceCauseUnreadable
	}
	rows := []contract.ScheduleRow{}
	for _, t := range reply.Timers {
		if t.Timer == "" {
			if t.Service == "" {
				return nil, contract.ScheduleSourceCauseUnreadable
			}
			continue
		}
		r := row("timer:"+server+"/"+t.Timer, strings.TrimSuffix(t.Timer, ".timer"), "Timer on server "+server, "Set on the server")
		r.NextAt, r.LastAt = formatTimeOpt(t.NextAt), formatTimeOpt(t.LastAt)
		r.Source, r.Target = ptr("Server timer"), &server
		if slices.Contains(systemTimers, r.Name) {
			r.System = ptr(true)
		}
		switch {
		case t.ServiceState.State == "failed":
			r.State = contract.ScheduleStateFailed
			r.Reason = scheduleOutsideReason(time.Now(), contract.ScheduleReasonKindFailure, "Timer service failed")
		case t.NextAt != nil || t.LastAt != nil:
			r.State = contract.ScheduleStateOk
		default:
			r.Reason = scheduleOutsideReason(time.Now(), contract.ScheduleReasonKindUnavailable, "Timer times unavailable")
		}
		rows = append(rows, r)
	}
	return rows, ""
}
