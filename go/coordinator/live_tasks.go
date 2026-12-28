package main

import (
	"slices"
	"time"

	"fleet/contract"
)

func init() { op("live_tasks", liveTasks) }

func liveTasks(q *Request, r *contract.LiveTasksRequest) (contract.LiveTasksReply, error) {
	var out contract.LiveTasksReply
	if err := excludeCheck(r.ExcludeProjectIds); err != nil {
		return out, err
	}
	tz := time.UTC
	if r.Timezone != nil {
		var err error
		tz, err = time.LoadLocation(*r.Timezone)
		if err != nil {
			return out, fail(400, "Use an IANA timezone")
		}
	}
	projects, outside := projectSplit(r.ProjectIds)
	filter := rowFilter{
		HasProjects: len(r.ProjectIds) > 0, Projects: projects, ProjectsNull: outside,
		HasExclude: len(r.ExcludeProjectIds) > 0, Exclude: r.ExcludeProjectIds,
		States: slices.DeleteFunc(slices.Clone(listStates), func(state string) bool { return state != "held" && !openTask[state] }),
	}
	// Both lists and their group facts share the operation's repeatable-read snapshot.
	sql, args, err := sqlTaskPage(filter, taskGroups["project"], "-"+taskSorts["changed"], nil, 0)
	if out.Open, err = taskListRows(q, sql, args, err); err != nil {
		return out, err
	}
	if err = liveWaits(q, out.Open); err != nil {
		return out, err
	}
	if _, out.Groups, err = taskSummary(q, filter, ptr("project"), true); err != nil {
		return out, err
	}
	now := time.Now().In(tz)
	from := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, tz)
	if rolling := now.Add(-24 * time.Hour); rolling.Before(from) {
		from = rolling
	}
	filter.States = []string{"completed"}
	filter.ChangedSince = &from
	sql, args, err = sqlTaskPage(filter, taskGroups["none"], "-"+taskSorts["changed"], nil, 0)
	out.Completed, err = taskListRows(q, sql, args, err)
	return out, err
}
