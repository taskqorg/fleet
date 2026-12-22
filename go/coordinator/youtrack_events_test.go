package main

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
)

const (
	ytTestProject     = "0-44"
	ytTestBot         = "1-2"
	ytTestReviewer    = "1-3"
	ytTestOther       = "1-4"
	ytTestFirst       = "2-10"
	ytTestRemoteOther = "2-12"
	ytTestSecret      = "invented-Fleet-test-webhook-token-0123456789"
)

func ytTestIssue(id, project, assignee string, at int64) youtrackIssue {
	raw := map[string]any{"id": id, "idReadable": "FLT-" + strings.TrimPrefix(id, "2-"), "project": map[string]string{"id": project},
		"updated": at, "customFields": []map[string]any{{"name": "Assignee", "value": map[string]string{"id": assignee}}}}
	issue, _ := jsonAs[youtrackIssue](jsonBytes(raw))
	return issue
}

func ytTestAssignment(issue, event, actor, assignee string, at int64) youtrackActivity {
	e := youtrackActivity{ID: event, Type: "CustomFieldActivityItem", At: at, Author: youtrackRef{ID: actor}}
	e.Target.ID, e.Field.Name = issue, "Assignee"
	e.Added = jsonBytes([]youtrackRef{{ID: assignee}})
	return e
}

func ytTestComment(issue, event, comment, actor string, at int64) youtrackActivity {
	e := youtrackActivity{ID: event, Type: "CommentActivityItem", At: at, Author: youtrackRef{ID: actor}}
	e.Target.ID, e.Target.Issue.ID = comment, issue
	e.Added = jsonBytes([]youtrackRef{{ID: comment}})
	return e
}

func TestYoutrackHandoffSelection(t *testing.T) {
	b := db.YoutrackBinding{ReviewerUserID: ytTestReviewer, BotUserID: ytTestBot}
	first := ytTestAssignment(ytTestFirst, "assign.1", ytTestReviewer, ytTestBot, 100)
	later := ytTestAssignment(ytTestFirst, "assign.2", ytTestOther, ytTestBot, 110)
	echo := ytTestComment(ytTestFirst, "comment.1", "4-1", ytTestBot, 150)
	human := ytTestComment(ytTestFirst, "comment.2", "4-2", ytTestReviewer, 200)
	hint := youtrackSignal{IssueID: ytTestFirst, Signal: "comment", Revision: 200, EventRef: "4-2"}
	link := db.YoutrackTask{TaskID: strPtr("task"), AssignmentAuthorized: true, DecisionMs: 100, AssignmentMs: 100}
	for _, tc := range []struct {
		name   string
		link   db.YoutrackTask
		events []youtrackActivity
		hint   *youtrackSignal
		want   string
	}{
		{"assignment enables a new task", db.YoutrackTask{}, []youtrackActivity{first}, nil, first.ID},
		{"comment alone creates no task", db.YoutrackTask{}, []youtrackActivity{human}, nil, ""},
		{"bot-authored echo", link, []youtrackActivity{echo}, nil, ""},
		{"reviewer comment on active handoff", link, []youtrackActivity{first, human}, &hint, human.ID},
		{"later assignment by an unapproved actor supersedes", link, []youtrackActivity{later, human, first}, nil, ""},
		{"older assignment cannot rearm superseded handoff", db.YoutrackTask{TaskID: link.TaskID, DecisionMs: 100, AssignmentMs: 110}, []youtrackActivity{first, human}, nil, ""},
		{"replayed assignment", link, []youtrackActivity{first}, nil, ""},
		{"newer assignment covers older comment", link, []youtrackActivity{human, ytTestAssignment(ytTestFirst, "assign.3", ytTestReviewer, ytTestBot, 210)}, &hint, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ambiguous := youtrackLatestAssignment(b, tc.events)
			if ambiguous {
				t.Fatal("unexpected ambiguity")
			}
			got := ""
			if choice := youtrackChoose(b, tc.link, e, tc.events, tc.hint); choice != nil {
				got = choice.ID
			}
			if got != tc.want {
				t.Fatalf("action %q, want %q", got, tc.want)
			}
		})
	}
	first.At = later.At
	if _, ambiguous := youtrackLatestAssignment(b, []youtrackActivity{first, later}); !ambiguous {
		t.Fatal("same-time conflicting actor observations authorized a wake")
	}
}

type ytTestProvider struct {
	mu            sync.Mutex
	issues        map[string]youtrackIssue
	events        map[string][]youtrackActivity
	outage        bool
	hideComment   bool
	commentTexts  []string
	postRefusals  []string
	confirmPosts  bool
	resolveCalls  int
	deferResolve  bool
	activityReads int
}

func (f *ytTestProvider) open(_ context.Context, _ *App, _ string) (youtrackCall, func(), error) {
	return f.call, func() {}, nil
}

func (f *ytTestProvider) call(_ context.Context, tool string, args any) contract.CallLine {
	f.mu.Lock()
	defer f.mu.Unlock()
	ok := func(v any) contract.CallLine {
		return contract.CallLine{Outcome: contract.CallOutcomeOk, Output: jsonBytes(v)}
	}
	switch tool {
	case "handoff_identity":
		return ok(youtrackRef{ID: ytTestBot})
	case "handoff_reviewer":
		return ok(map[string]any{"id": ytTestReviewer, "login": "invented-reviewer"})
	case "handoff_project":
		m := args.(map[string]string)
		return ok(map[string]any{"id": m["project"], "shortName": "FLT", "archived": false})
	case "handoff_issue":
		m := args.(map[string]string)
		if issue, exists := f.issues[m["issue"]]; exists {
			return ok(issue)
		}
		for _, issue := range f.issues {
			if issue.Key == m["issue"] {
				return ok(issue)
			}
		}
		return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 404, ErrorCode: strPtr("http-404")}
	case "handoff_issue_events", "handoff_project_events", "handoff_issue_events_next", "handoff_project_events_next":
		f.activityReads++
		if f.outage {
			return contract.CallLine{Outcome: contract.CallOutcomeError, Status: 503}
		}
		m := args.(map[string]string)
		start, _ := strconv.ParseInt(m["start"], 10, 64)
		end, _ := strconv.ParseInt(m["end"], 10, 64)
		page := []youtrackActivity{}
		for issue, list := range f.events {
			if m["issue"] != "" && issue != m["issue"] {
				continue
			}
			for _, event := range list {
				if event.At >= start && event.At <= end {
					page = append(page, event)
				}
			}
		}
		const firstPage = 2
		hasAfter := false
		if m["cursor"] == "next:page" {
			page = page[firstPage:]
		} else if len(page) > firstPage {
			page, hasAfter = page[:firstPage], true
		}
		return ok(map[string]any{"activities": page, "hasAfter": hasAfter, "afterCursor": "next:page"})
	case "handoff_post_comment":
		if len(f.postRefusals) > 0 {
			code := f.postRefusals[0]
			f.postRefusals = f.postRefusals[1:]
			return contract.CallLine{Outcome: contract.CallOutcomeError, ErrorCode: &code}
		}
		f.commentTexts = append(f.commentTexts, args.(map[string]string)["text"])
		if f.confirmPosts {
			return ok(youtrackPosted{ID: "4-" + strconv.Itoa(len(f.commentTexts)), Created: nowMs()})
		}
		return contract.CallLine{Outcome: contract.CallOutcomeUnknown, Status: 502}
	case "handoff_resolve":
		f.resolveCalls++
		if !f.deferResolve {
			id := args.(map[string]string)["issue"]
			issue := f.issues[id]
			issue.Resolved = ptr(nowMs())
			f.issues[id] = issue
		}
		return ok(nil)
	case "handoff_own_comments":
		page := []map[string]any{}
		if !f.hideComment {
			for i, text := range f.commentTexts {
				page = append(page, map[string]any{"author": youtrackRef{ID: ytTestBot},
					"target": map[string]any{"id": "4-" + strconv.Itoa(i+1), "text": text, "created": nowMs()}})
			}
		}
		return ok(map[string]any{"activities": page, "hasAfter": false})
	}
	return contract.CallLine{Outcome: contract.CallOutcomeError}
}

func TestYoutrackAgentHandoffSelection(t *testing.T) {
	off := db.YoutrackBinding{ReviewerUserID: ytTestReviewer, BotUserID: ytTestBot}
	on := off
	on.AgentHandoff = true
	agent := ytTestAssignment(ytTestFirst, "assign.agent", ytTestBot, ytTestBot, 100)
	reviewer := ytTestAssignment(ytTestFirst, "assign.reviewer", ytTestReviewer, ytTestBot, 100)
	back := ytTestAssignment(ytTestFirst, "assign.back", ytTestBot, ytTestReviewer, 300)
	again := ytTestAssignment(ytTestFirst, "assign.again", ytTestBot, ytTestBot, 310)
	early := ytTestComment(ytTestFirst, "comment.early", "4-1", ytTestReviewer, 305)
	reply := ytTestComment(ytTestFirst, "comment.reply", "4-2", ytTestReviewer, 320)
	echo := ytTestComment(ytTestFirst, "comment.echo", "4-3", ytTestBot, 330)
	started := db.YoutrackTask{TaskID: strPtr("task"), AssignmentAuthorized: true, DecisionMs: 100, AssignmentMs: 100}
	returned := db.YoutrackTask{TaskID: started.TaskID, DecisionMs: 100, AssignmentMs: 300}
	for _, tc := range []struct {
		name   string
		b      db.YoutrackBinding
		link   db.YoutrackTask
		events []youtrackActivity
		want   string
	}{
		{"off: the connection's own assignment starts nothing", off, db.YoutrackTask{}, []youtrackActivity{agent}, ""},
		{"on: the connection's own assignment starts the task", on, db.YoutrackTask{}, []youtrackActivity{agent}, agent.ID},
		{"on: another actor still starts nothing", on, db.YoutrackTask{}, []youtrackActivity{ytTestAssignment(ytTestFirst, "assign.other", ytTestOther, ytTestBot, 100)}, ""},
		{"on: reviewer assignment unchanged", on, db.YoutrackTask{}, []youtrackActivity{reviewer}, reviewer.ID},
		{"on: replay of the starting assignment", on, started, []youtrackActivity{agent}, ""},
		{"on: bot echo on an agent-started task", on, started, []youtrackActivity{agent, echo}, ""},
		{"on: reviewer comment on an agent-started task", on, started, []youtrackActivity{agent, reply}, reply.ID},
		{"on: bot assigns back to the reviewer, who does nothing", on, started, []youtrackActivity{agent, back}, ""},
		{"on: bot takes the issue back itself", on, returned, []youtrackActivity{back, again}, ""},
		{"on: bot takes the issue back before its return is observed", on, started, []youtrackActivity{agent, back, again}, ""},
		{"on: reviewer comment seen together with the bot's own re-assignment", on, returned, []youtrackActivity{back, again, reply}, reply.ID},
		{"off: the same re-assignment supersedes the handoff", off, returned, []youtrackActivity{back, again, reply}, ""},
		{"on: a comment from before the bot's own re-assignment", on, started, []youtrackActivity{back, early, again}, ""},
		{"on: reviewer assigns the issue back", on, returned, []youtrackActivity{back, ytTestAssignment(ytTestFirst, "assign.return", ytTestReviewer, ytTestBot, 320)}, "assign.return"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ambiguous := youtrackLatestAssignment(tc.b, tc.events)
			if ambiguous {
				t.Fatal("unexpected ambiguity")
			}
			got := ""
			if choice := youtrackChoose(tc.b, tc.link, e, tc.events, nil); choice != nil {
				got = choice.ID
			}
			if got != tc.want {
				t.Fatalf("action %q, want %q", got, tc.want)
			}
		})
	}
	if _, ambiguous := youtrackLatestAssignment(on, []youtrackActivity{agent, ytTestAssignment(ytTestFirst, "assign.tie", ytTestBot, ytTestReviewer, 100)}); !ambiguous {
		t.Fatal("same-time conflicting assignee observations authorized a wake")
	}
}
