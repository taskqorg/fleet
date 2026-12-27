package main

import (
	"crypto/sha256"
	"fmt"
	"math"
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
		BeforeSeq: math.MaxInt64,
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
			args.BeforeSeq = position
		}
		args.OnlyFailures, args.Detail, args.RowLimit = failures, true, ptr(int32(page+1))
	}
	rows, err := q.db().LiveHostActivity(q.ctx(), args)
	if err != nil {
		return nil, err
	}
	if args.Detail && len(rows) > page {
		rows = rows[:page]
		out.Next = ptr(pin + "." + strconv.FormatInt(rows[page-1].Seq, 10))
	}
	trackIndex := map[string]int{"task": 0, "session": 1, "job": 2}
	bucketIndex := func(at time.Time, track string) int {
		return int(at.Sub(from)/time.Hour)*3 + trackIndex[track]
	}
	if !args.Detail {
		for at := from; at.Before(to); at = at.Add(time.Hour) {
			for _, track := range []string{"task", "session", "job"} {
				out.Tracks = append(out.Tracks, contract.LiveHostActivityCount{
					HourMs: at.UnixMilli(), Track: track, Coverage: "complete",
				})
			}
		}
	}
	for _, row := range rows {
		if !args.Detail {
			bucket := &out.Tracks[bucketIndex(row.Bucket.Time, row.Track)]
			bucket.Total, bucket.Failures, bucket.Starts = row.Total, row.Failures, row.Starts
			bucket.FailedStarts, bucket.Untimed = row.FailedStarts, row.Untimed
			if row.Track == "job" || !row.Timed || row.StartedAt == nil {
				continue
			}
			end := to
			if row.EndedAt != nil && row.EndedAt.Before(to) {
				end = *row.EndedAt
			}
			start := row.StartedAt.Truncate(time.Hour)
			if start.Before(from) {
				start = from
			}
			for at := start; at.Before(end); at = at.Add(time.Hour) {
				out.Tracks[bucketIndex(at, row.Track)].Overlaps++
			}
		}
		out.Rows = append(out.Rows, contract.LiveHostActivityRow{
			Id: row.ID, Kind: row.Kind, State: contract.ExecutionState(row.State), Track: row.Track, Timed: row.Timed,
			StartedAt: activityMillis(row.StartedAt), EndedAt: activityMillis(row.EndedAt),
			TaskId: row.TaskID, TaskCode: row.TaskCode, TaskTitle: row.TaskTitle,
			SessionId: row.SessionID, SessionCode: row.SessionCode, SessionTitle: row.SessionTitle,
		})
	}
	for i := range out.Tracks {
		bucket := &out.Tracks[i]
		if bucket.Untimed == 0 {
			continue
		}
		bucket.Coverage = "partial"
		if bucket.Track == "job" && bucket.Starts == 0 || bucket.Track != "job" && bucket.Overlaps == 0 {
			bucket.Coverage = "missing"
		}
	}
	return out, nil
}

func activityMillis(at *time.Time) *int64 {
	if at == nil {
		return nil
	}
	return ptr(at.UnixMilli())
}
