package main

import (
	"testing"

	"fleet/coordinator/db"
)

const (
	ytTestBot      = "1-2"
	ytTestReviewer = "1-3"
	ytTestOther    = "1-4"
	ytTestFirst    = "2-10"
)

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
