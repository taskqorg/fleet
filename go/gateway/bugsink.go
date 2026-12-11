package main

import (
	"context"
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strconv"
)

const bugsinkConnection = "bugsink"

type bugsinkProject struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (g *gateway) scopedBugsinkCall(ctx context.Context, q *request, args map[string]json.RawMessage) *answer {
	path, err := fillPath(q.t, maps.Clone(args))
	if err != nil {
		return refusal(400, "error", "bad-request", err.Error())
	}
	projects, result := g.scopedBugsinkProjects(ctx, q)
	if result.outcome != "ok" || q.tool == "projects" {
		return result
	}
	allowed := func(id int64) bool {
		return slices.ContainsFunc(projects, func(project bugsinkProject) bool { return project.ID == id })
	}
	denied := func() *answer {
		return refusal(403, "error", "project-mismatch", "the Bugsink resource is outside the worker's project scope")
	}
	switch q.tool {
	case "issues":
		var id string
		if json.Unmarshal(args["project"], &id) != nil {
			id = string(args["project"]) // fillPath also accepts whole JSON numbers
		}
		n, _ := strconv.ParseInt(id, 10, 64)
		if !allowed(n) {
			return denied()
		}
	case "issue_get", "issue_events", "event_get", "event_stacktrace":
		lookup := "issue_get"
		if q.tool == "event_get" || q.tool == "event_stacktrace" {
			lookup = "event_get"
		}
		t, ok := q.p.Tools[lookup]
		if !ok {
			return refusal(502, "error", "bugsink-scope-unavailable", "Bugsink does not offer a resource lookup")
		}
		detailPath, err := fillPath(t, args)
		if err != nil {
			return refusal(400, "error", "bad-request", err.Error())
		}
		detail := g.call(ctx, q.connection, q.c, q.p, t, detailPath, body{})
		if detail.status == 404 {
			return denied()
		}
		if detail.outcome != "ok" {
			return detail
		}
		var resource struct {
			Project int64 `json:"project"`
		}
		if json.Unmarshal(detail.body, &resource) != nil || !allowed(resource.Project) {
			return denied()
		}
		if q.tool == lookup {
			return detail
		}
	default:
		return refusal(403, "error", "not-granted", "the worker grant only permits scoped Bugsink reads")
	}
	return g.call(ctx, q.connection, q.c, q.p, q.t, path, body{})
}

// Resolve provider IDs with the service credential but return only mapped project records.
func (g *gateway) scopedBugsinkProjects(ctx context.Context, q *request) ([]bugsinkProject, *answer) {
	t, ok := q.p.Tools["projects"]
	if !ok {
		return nil, refusal(502, "error", "bugsink-scope-unavailable", "Bugsink does not offer a project lookup")
	}
	path := t.Path
	seenCursors := map[string]bool{}
	seenProjects := map[string]int64{}
	projects := []bugsinkProject{}
	visible := []json.RawMessage{}
	for {
		a := g.call(ctx, q.connection, q.c, q.p, t, path, body{})
		if a.outcome != "ok" {
			return nil, a
		}
		var page struct {
			Results []json.RawMessage `json:"results"`
			Next    string            `json:"next"`
		}
		if json.Unmarshal(a.body, &page) != nil || page.Results == nil {
			return nil, refusal(502, "error", "bugsink-scope-unavailable", "Bugsink returned an invalid project list")
		}
		for _, row := range page.Results {
			var project bugsinkProject
			if json.Unmarshal(row, &project) == nil && project.ID > 0 && slices.Contains(q.run.BugsinkProjects, project.Name) {
				if prior := seenProjects[project.Name]; prior != 0 {
					if prior != project.ID {
						return nil, refusal(403, "error", "bugsink-scope-ambiguous", "a mapped Bugsink project name matches multiple projects")
					}
					continue
				}
				seenProjects[project.Name] = project.ID
				projects = append(projects, project)
				visible = append(visible, row)
			}
		}
		if page.Next == "" {
			a.body, _ = json.Marshal(struct {
				Results  []json.RawMessage `json:"results"`
				Next     *string           `json:"next"`
				Previous *string           `json:"previous"`
			}{Results: visible})
			return projects, a
		}
		next, err := url.Parse(page.Next)
		if err != nil {
			return nil, refusal(502, "error", "bugsink-scope-unavailable", "Bugsink returned an invalid project cursor")
		}
		cursor := next.Query().Get("cursor")
		if cursor == "" || seenCursors[cursor] {
			return nil, refusal(502, "error", "bugsink-scope-unavailable", "Bugsink returned an invalid project cursor")
		}
		seenCursors[cursor] = true
		path = t.Path + "?cursor=" + url.QueryEscape(cursor)
	}
}
