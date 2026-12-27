package main

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func readLiveHostActivity(q *Request, req *contract.LiveHostHistoryRequest, window db.LiveHostStartsParams) (*contract.LiveHostActivity, error) {
	from, to := window.FromAt.Time, window.UntilAt.Time
	out := &contract.LiveHostActivity{
		HostId: window.Hosts[0], FromMs: from.UnixMilli(), ToMs: to.UnixMilli(),
		Tracks: []contract.LiveHostActivityCount{}, Rows: []contract.LiveHostActivityRow{},
	}
	args := db.LiveHostActivityParams{
		Host: out.HostId, Focus: window.Focus, Ignored: window.Ignored, AgentProjects: q.seriesProjects,
		FromAt: window.FromAt, UntilAt: window.UntilAt,
		// SQL emits at most 12 marks in each run/session bucket and one example in each jobs bucket.
		RowLimit: int32(to.Sub(from)/time.Hour) * 25,
	}
	failures := isTrue(req.ActivityFailures)
	if failures && req.ActivityHourMs != nil || req.ActivityAfter != nil && !failures && req.ActivityHourMs == nil {
		return nil, fail(400, "Choose an activity hour or the failures detail")
	}
	if req.ActivityHourMs != nil {
		hour := time.UnixMilli(*req.ActivityHourMs).UTC()
		if hour.Before(from) || !hour.Before(to) || !hour.Equal(hour.Truncate(time.Hour)) {
			return nil, fail(400, "activityHourMs must start an hour inside the history window")
		}
		args.FromAt, args.UntilAt = tstz(hour), tstz(hour.Add(time.Hour))
	}
	var pin string
	const page = 50
	if failures || req.ActivityHourMs != nil {
		// The sequence is only a position. The scoped query still authorizes every row.
		pin = fmt.Sprintf("%x", sha256.Sum256(jsonBytes([]any{out.HostId, out.FromMs, out.ToMs, req.ActivityHourMs, failures,
			q.person.Email, args.Focus, args.Ignored, args.AgentProjects})))
		if req.ActivityAfter != nil {
			prefix, value, _ := strings.Cut(*req.ActivityAfter, ".")
			position, err := strconv.ParseInt(value, 10, 64)
			if err != nil || prefix != pin || position <= 0 {
				return nil, fail(400, "Activity page does not match the host, window, detail and scope")
			}
			args.AfterSeq = position
		}
		args.OnlyFailures, args.Detail, args.RowLimit = failures, true, page+1
	}
	rows, err := q.db().LiveHostActivity(q.ctx(), args)
	if err != nil {
		return nil, err
	}
	if args.Detail && len(rows) > page {
		rows = rows[:page]
		out.Next = ptr(pin + "." + strconv.FormatInt(rows[page-1].Seq, 10))
	}
	type bucket struct {
		at    int64
		track string
	}
	seen := make(map[bucket]bool)
	for _, row := range rows {
		key := bucket{row.Bucket.Time.UnixMilli(), row.Track}
		if !args.Detail && !seen[key] {
			out.Tracks = append(out.Tracks, contract.LiveHostActivityCount{
				HourMs: key.at, Track: key.track, Total: row.Total, Failures: row.Failures,
				Starts: row.Starts, FailedStarts: row.FailedStarts, Untimed: row.Untimed,
			})
			seen[key] = true
		}
		out.Rows = append(out.Rows, contract.LiveHostActivityRow{
			Id: row.ID, Kind: row.Kind, State: contract.ExecutionState(row.State), Track: row.Track, Timed: row.Timed,
			StartedAt: activityMillis(row.StartedAt), EndedAt: activityMillis(row.EndedAt),
			TaskId: row.TaskID, TaskCode: row.TaskCode, TaskTitle: row.TaskTitle,
			SessionId: row.SessionID, SessionCode: row.SessionCode, SessionTitle: row.SessionTitle,
		})
	}
	return out, nil
}

func activityMillis(at *time.Time) *int64 {
	if at == nil {
		return nil
	}
	return ptr(at.UnixMilli())
}
