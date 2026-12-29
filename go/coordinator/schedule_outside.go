package main

// schedule_outside (docs/designs/fleet-triggers.md "Schedule"): the entries that run outside Fleet, read from where
// they run when somebody asks. Nothing polls it, and schedule_view stays on the database. A source that does not
// answer in time gives one row that says so.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"fleet/contract"
)

func init() { op("schedule_outside", scheduleOutside) }

// scheduleOutsideLimit: how long one source (GitHub, one server) may take.
const scheduleOutsideLimit = 8 * time.Second

// scheduledWorkflows: the workflows of Fleet's repository that GitHub starts by time, with their times in words
// (.github/workflows).
var scheduledWorkflows = [][2]string{{"pins.yml", "Every day 03:43 UTC"}, {"release.yml", "Every 20 minutes"}, {"vuln.yml", "Every day 04:17 UTC"}}

func scheduleOutside(q *Request, r *contract.ScheduleOutsideRequest) (contract.ScheduleOutsideReply, error) {
	out := contract.ScheduleOutsideReply{Rows: []contract.ScheduleRow{}}
	now := time.Now().UTC()
	row := func(id, name, does, when string) contract.ScheduleRow {
		return contract.ScheduleRow{Id: id, Group: contract.ScheduleGroupOutside, Name: name, Does: does, When: when, State: contract.ScheduleStateUnknown}
	}
	unread := func(id, source string, err error) contract.ScheduleRow {
		u := row(id, source+" could not be read", "Its entries are not shown", "")
		u.LastAt, u.Evidence = formatTimeOpt(&now), ptr(err.Error())
		return u
	}
	want := deref(r.ProjectId)
	if (want == "" || want == ciProject) && mayAccessProjectID(q.person, ciProject) {
		ctx, cancel := context.WithTimeout(q.ctx(), scheduleOutsideLimit)
		for _, w := range scheduledWorkflows {
			last, err := lastScheduledRun(ctx, q.app, w[0], now)
			if err != nil {
				out.Rows = append(out.Rows, unread("github", "GitHub", err))
				break
			}
			wf := row("workflow:"+w[0], w[0], "GitHub runs this workflow of "+ciOwner+"/"+ciRepo, w[1])
			wf.ProjectId, wf.Evidence = ptr(ciProject), ptr("No scheduled run today or yesterday.")
			if at, err := time.Parse(time.RFC3339, last.CreatedAt); err == nil {
				wf.LastAt, wf.State, wf.Evidence = formatTimeOpt(&at), contract.ScheduleStateOk, ptr(last.URL)
				if failedRequiredCI(deref(last.Conclusion)) {
					wf.State = contract.ScheduleStateFailed
				}
			}
			out.Rows = append(out.Rows, wf)
		}
		cancel()
	}
	if want != "" {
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
		rows, err := serverTimerRows(ctx, q, id, servers[id].connection, servers[id].project, row)
		cancel()
		if err != nil {
			rows = []contract.ScheduleRow{unread("server:"+id, "Server "+id, err)}
		}
		out.Rows = append(out.Rows, rows...)
	}
	return out, nil
}

// lastScheduledRun: the newest finished run that GitHub started by time, today or yesterday; none: a zero run.
func lastScheduledRun(ctx context.Context, a *App, workflow string, now time.Time) (last dhRun, err error) {
	for day := 0; day < 2 && last.ID == 0; day++ {
		raw, err := githubReadKeyed(ctx, a, ciProject, "workflow_runs_day", map[string]string{"owner": ciOwner, "repo": ciRepo,
			"workflow": workflow, "event": "schedule", "date": now.AddDate(0, 0, -day).Format(time.DateOnly), "page": "1"})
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

func serverTimerRows(ctx context.Context, q *Request, server, connection, project string, row func(id, name, does, when string) contract.ScheduleRow) ([]contract.ScheduleRow, error) {
	token, release, err := readTokenForPerson(ctx, q.app, connection, project, q.person.Email)
	if err != nil {
		return nil, err
	}
	defer release()
	line := gatewayCall(ctx, token, connection, "server_timers", json.RawMessage(`{}`), true)
	if line.Outcome != contract.CallOutcomeOk {
		return nil, errors.New(firstString(deref(line.ErrorCode), string(line.Outcome)))
	}
	var reply struct {
		Timers []struct {
			Timer        string     `json:"timer"`
			NextAt       *time.Time `json:"next"`
			LastAt       *time.Time `json:"last"`
			ServiceState struct {
				State string `json:"state"`
			} `json:"serviceState"`
		} `json:"timers"`
	}
	if err := json.Unmarshal(line.Output, &reply); err != nil {
		return nil, err
	}
	rows := []contract.ScheduleRow{}
	for _, t := range reply.Timers {
		if t.Timer == "" { // an entry of a user's service, which has no timer
			continue
		}
		r := row("timer:"+server+"/"+t.Timer, strings.TrimSuffix(t.Timer, ".timer"), "Timer on server "+server, "Set on the server")
		r.NextAt, r.LastAt = formatTimeOpt(t.NextAt), formatTimeOpt(t.LastAt)
		if slices.Contains(systemTimers, r.Name) {
			r.System = ptr(true)
		}
		switch {
		case t.ServiceState.State == "failed":
			r.State = contract.ScheduleStateFailed
		case t.NextAt != nil || t.LastAt != nil:
			r.State = contract.ScheduleStateOk
		}
		rows = append(rows, r)
	}
	return rows, nil
}
