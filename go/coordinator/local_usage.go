package main

// Daily local Claude and Codex token counts (T-FLT-1982): one Schedule fleet-job queues a read-only pass on personal
// macOS executors for up to 7 missing closed UTC days; the host receipt replaces (host, harness, day) atomically.

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

const localUsageMaxDays = 7

func localUsageClosedDays(from, to, now time.Time) []string {
	if !from.Before(to) {
		return nil
	}
	today, start := now.UTC().Truncate(24*time.Hour), from.UTC().Truncate(24*time.Hour)
	end := to.Add(-time.Nanosecond).UTC().Truncate(24 * time.Hour)
	if !end.Before(today) {
		end = today.AddDate(0, 0, -1)
	}
	var out []string
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format(time.DateOnly))
	}
	return out
}

func queueLocalUsage(q *Request, now time.Time) (string, error) {
	var queued []string
	err := q.app.store.Write(q.ctx(), nil, []string{GLOBAL}, func(w *Request) error {
		hosts, err := hostsLive(w)
		if err != nil {
			return err
		}
		obsRows, err := w.db().HostObservations(w.ctx())
		if err != nil {
			return err
		}
		obsByHost := make(map[string]hostSeen, len(obsRows))
		for _, r := range obsRows {
			var o hostSeen
			if lenientDecode(r.Payload, &o) == nil {
				obsByHost[r.ID] = o
			}
		}
		today := now.UTC().Truncate(24 * time.Hour)
		allDays := localUsageClosedDays(today.AddDate(0, 0, -localUsageMaxDays), today, now)
		fromDay, toDay, email := allDays[0], allDays[len(allDays)-1], ownerEmail(w)
		for _, h := range hosts {
			o := obsByHost[h.ID]
			if !h.executes() || o.Platform != string(contract.PlatformDarwin) || !contract.HasCapability(o.Capabilities, string(contract.CapabilityLocalUsageV1)) {
				continue
			}
			reportedRows, err := w.db().LocalUsageReportedHarnesses(w.ctx(), db.LocalUsageReportedHarnessesParams{HostID: h.ID, FromDay: fromDay, ToDay: toDay})
			if err != nil {
				return err
			}
			have := map[string]map[string]bool{}
			for _, r := range reportedRows {
				if have[r.Day] == nil {
					have[r.Day] = map[string]bool{}
				}
				have[r.Day][r.Harness] = true
			}
			var days []string
			for _, d := range allDays {
				if !(have[d]["claude"] && have[d]["codex"]) {
					days = append(days, d)
				}
			}
			if len(days) == 0 {
				days = []string{toDay}
			}
			pending, err := w.db().LocalUsagePendingCommands(w.ctx(), h.ID)
			if err != nil {
				return err
			}
			for _, cid := range pending {
				old, err := commandGet(w, cid)
				if err != nil {
					return err
				}
				old.Status, old.StopDetail = "stopped", "superseded"
				if err := commandPut(w, &old); err != nil {
					return err
				}
				if oldEx, err := getExecution(w, old.ExecutionID); err == nil && !oldEx.terminal() {
					oldEx.State, oldEx.StopDetail, oldEx.FinishedAt = "cancelled", "superseded", jsonBytes(nowMs())
					if err := executionPut(w, &oldEx); err != nil {
						return err
					}
				}
			}
			id := newID()
			e := agentExecution{ID: id, ExecutionID: id, HostID: &h.ID, State: "preparing", Actor: "program-worker", CreatedAt: nowMs(), DirectedBy: email}
			if err := executionStart(w, fleetFor(w, fleetHostJob), &e); err != nil {
				return err
			}
			c := agentCommand{ID: newID(), ExecutionID: id, HostID: h.ID, Kind: string(contract.CommandKindLocalUsage), Status: "pending", HandedOut: ptr(false),
				Payload: jsonBytes(contract.LocalUsagePayload{Days: days})}
			if err := commandPut(w, &c); err != nil {
				return err
			}
			queued = append(queued, fmt.Sprintf("%s (%s)", h.ID, strings.Join(days, ",")))
		}
		return nil
	})
	if err != nil || len(queued) == 0 {
		return "", err
	}
	return "queued " + strings.Join(queued, "; "), nil
}

func settleLocalUsage(q *Request, hostID string, rows []contract.LocalUsageRow) error {
	type key struct{ harness, day string }
	var order []key
	groups := map[key][]contract.LocalUsageRow{}
	for _, r := range rows {
		if (r.Harness != "claude" && r.Harness != "codex") || r.InputTokens < 0 || r.CacheReadTokens < 0 || r.CacheWriteTokens < 0 || r.OutputTokens < 0 {
			return fail(400, "Invalid local usage row")
		}
		if _, err := time.Parse(time.DateOnly, r.Day); err != nil {
			return fail(400, "Invalid local usage day")
		}
		k := key{r.Harness, r.Day}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	for _, k := range order {
		if err := q.db().LocalUsageDeleteDay(q.ctx(), db.LocalUsageDeleteDayParams{HostID: hostID, Harness: k.harness, Day: k.day}); err != nil {
			return err
		}
		seenModel := map[string]bool{}
		for _, r := range groups[k] {
			if seenModel[r.Model] {
				continue
			}
			seenModel[r.Model] = true
			if err := q.db().LocalUsageInsert(q.ctx(), db.LocalUsageInsertParams{
				HostID: hostID, Harness: r.Harness, Day: r.Day, Model: r.Model,
				InputTokens: r.InputTokens, CacheReadTokens: r.CacheReadTokens, CacheWriteTokens: r.CacheWriteTokens, OutputTokens: r.OutputTokens,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func readLocalUsage(q *Request, from, to, now time.Time) (*contract.WorkReportLocalUsage, error) {
	days := localUsageClosedDays(from, to, now)
	if len(days) == 0 {
		return &contract.WorkReportLocalUsage{Rows: []contract.WorkReportLocalRow{}, MissingDays: []string{}}, nil
	}
	rows, err := q.db().LocalUsageRange(q.ctx(), db.LocalUsageRangeParams{FromDay: days[0], ToDay: days[len(days)-1]})
	if err != nil {
		return nil, err
	}
	return buildWorkReportLocalUsage(days, rows), nil
}

func buildWorkReportLocalUsage(days []string, rows []db.LocalUsageRangeRow) *contract.WorkReportLocalUsage {
	out := &contract.WorkReportLocalUsage{Rows: []contract.WorkReportLocalRow{}, MissingDays: []string{}}
	seen := map[string]map[string]bool{}
	for _, r := range rows {
		if seen[r.Day] == nil {
			seen[r.Day] = map[string]bool{}
		}
		seen[r.Day][r.Harness] = true
		out.InputTokens += r.InputTokens
		out.CacheReadTokens += r.CacheReadTokens
		out.CacheWriteTokens += r.CacheWriteTokens
		out.OutputTokens += r.OutputTokens
		if r.Model != "" || r.InputTokens > 0 || r.CacheReadTokens > 0 || r.CacheWriteTokens > 0 || r.OutputTokens > 0 {
			out.Rows = append(out.Rows, contract.WorkReportLocalRow{
				HostId: r.HostID, Harness: r.Harness, Day: r.Day, Model: r.Model,
				InputTokens: r.InputTokens, CacheReadTokens: r.CacheReadTokens, CacheWriteTokens: r.CacheWriteTokens, OutputTokens: r.OutputTokens,
			})
		}
	}
	for _, d := range days {
		if !(seen[d]["claude"] && seen[d]["codex"]) {
			out.MissingDays = append(out.MissingDays, d)
		}
	}
	slices.Sort(out.MissingDays)
	return out
}

func formatShortTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatDailyWorkLine(flow db.WorkReportTaskFlowRow, lu *contract.WorkReportLocalUsage) string {
	tasks := fmt.Sprintf("Tasks: %d opened, %d closed, %d open", flow.Opened, flow.Closed, flow.OpenAtEnd)
	if lu == nil || (len(lu.Rows) == 0 && len(lu.MissingDays) > 0 && lu.InputTokens == 0 && lu.CacheReadTokens == 0 && lu.CacheWriteTokens == 0 && lu.OutputTokens == 0) {
		return tasks + " · local tokens unknown"
	}
	local := fmt.Sprintf("local tokens: %s in / %s out (%s cache read)", formatShortTokens(lu.InputTokens), formatShortTokens(lu.OutputTokens), formatShortTokens(lu.CacheReadTokens))
	if len(lu.MissingDays) > 0 {
		local += " (missing " + strings.Join(lu.MissingDays, ", ") + ")"
	}
	return tasks + " · " + local
}
