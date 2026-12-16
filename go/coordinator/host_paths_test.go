package main

import (
	"slices"
	"testing"

	"fleet/coordinator/db"
)

func TestTaskNamedPathsSeparators(t *testing.T) {
	for _, sep := range []string{" ", "\t", "\n", "\r\n", "\r", "\v", "\f", "\u1680", "\u202f", "\u205f", "\u0085", "\u00a0", "\u2003", "\u2028", "\u2029", "\u3000",
		"\u200b", "\u200c", "\u200d", "\u2060", "\ufeff", "\u180e", "\u2009"} {
		got := taskNamedPaths("see /home/a/b" + sep + "and" + sep + "/Users/x/y." + sep + `C:\data\f.csv,` + sep + "D:/z;")
		want := []string{"/home/a/b", "/Users/x/y", `C:\data\f.csv`, "D:/z"}
		if !slices.Equal(got, want) {
			t.Errorf("separator %q: got %q, want %q", sep, got, want)
		}
	}
}

func TestTaskNamedPathsWrappedAndIgnored(t *testing.T) {
	got := taskNamedPaths("`/root/x`, (/root) \"/home/u/f\"! /homework /tmp/a /Usersx C: relative/home/a")
	want := []string{"/root/x", "/root", "/home/u/f"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHostPathSkipPlatformPairsBothOrders(t *testing.T) {
	named := map[string]string{"linux": "/home/u/a", "darwin": "/Users/u/a", "win32": `C:\a`}
	for pa, a := range named {
		for pb, b := range named {
			for _, order := range [][]string{{a, b}, {b, a}} {
				paths := taskNamedPaths(order[0] + " " + order[1])
				for host := range named {
					_, skipped := hostPathSkip(paths, nil, host, nil)
					want := host != pa || host != pb
					if skipped != want {
						t.Errorf("%q on %s: skipped=%v, want %v", paths, host, skipped, want)
					}
				}
			}
		}
	}
}

func TestHostPathSkipAttachments(t *testing.T) {
	paths := taskNamedPaths("read /home/u/data.csv")
	if _, bad := hostPathSkip(paths, []string{"other.png"}, "darwin", nil); !bad {
		t.Error("an unrelated attachment waived the path")
	}
	if _, bad := hostPathSkip(paths, []string{"data.csv"}, "darwin", nil); bad {
		t.Error("the shipped file did not waive the path")
	}
	if _, bad := hostPathSkip(paths, nil, "", nil); !bad {
		t.Error("an unknown platform was placed")
	}
}

func TestHostPathSkipOneAttachmentWaivesOnePath(t *testing.T) {
	paths := taskNamedPaths("/home/a/r.csv /home/b/r.csv")
	if _, bad := hostPathSkip(paths, []string{"r.csv"}, "darwin", nil); !bad {
		t.Error("one attachment waived two paths")
	}
	if _, bad := hostPathSkip(paths, []string{"r.csv", "r.csv"}, "darwin", nil); bad {
		t.Error("two attachments did not waive two paths")
	}
}

func TestHostPathSkipObservedPaths(t *testing.T) {
	paths := taskNamedPaths("open /home/fleet-agent/cbz-admin-parity-reference/sub/x.txt")
	onlyHere := []string{"/home/fleet-agent", "/home/fleet-agent/cbz-admin-parity-reference"}
	other := []string{"/home/fleet-agent", "/home/fleet-agent/else"}
	if _, bad := hostPathSkip(paths, nil, "linux", onlyHere); bad {
		t.Error("the host that has the folder was skipped")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", other); !bad {
		t.Error("a Linux host without the folder was placed")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", nil); bad {
		t.Error("a host with no observation is unknown and must pass")
	}
	if _, bad := hostPathSkip(paths, []string{"x.txt"}, "linux", other); bad {
		t.Error("the shipped file did not waive the missing path")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/", "/home/fleet-agent/*"}); bad {
		t.Error("a home whose children were unreadable refused a child")
	}
	if _, bad := hostPathSkip(taskNamedPaths("/home/u/.config/s.json"), nil, "linux", []string{"/", "/home/u", "/home/u/.config"}); bad {
		t.Error("a hidden child that exists was refused")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/", "/home/*"}); bad {
		t.Error("an unreadable /home refused a path below it")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", []string{"/"}); !bad {
		t.Error("an empty observation admitted a path it did not list")
	}
	if _, bad := hostPathSkip(taskNamedPaths("/root/a/b"), nil, "linux", []string{"/root", "/root/a"}); bad {
		t.Error("/root/a is present")
	}
}

// Requirement: the tokenizer finds a named path in every form a task text writes it (T-FLT-1088, security review).
func TestTaskNamedPathsForms(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"see “/Users/o/a b/report.csv” now", "/Users/o/a b/report.csv"},
		{"see „/home/u/x“", "/home/u/x"},
		{"see ‘/home/u/x’", "/home/u/x"},
		{"voir «/Users/o/Mes docs/f.txt»", "/Users/o/Mes docs/f.txt"},
		{"voir « /Users/o/f.txt »", "/Users/o/f.txt"},
		{"見て「/Users/o/写真/a.png」", "/Users/o/写真/a.png"},
		{"[report](/Users/o/r.md)", "/Users/o/r.md"},
		{"[/Users/o/r.md](https://example.test/r)", "/Users/o/r.md"},
		{"path=/home/u/data.csv", "/home/u/data.csv"},
		{"--input=/root/in.json,", "/root/in.json"},
		{"open file:///Users/o/a%20b/c.txt.", "/Users/o/a b/c.txt"},
		{"open FILE://localhost/home/u/x?raw=1", "/home/u/x"},
		{"open file:///C:/data/x.csv", "C:/data/x.csv"},
		{"after\u200b/home/u/zw", "/home/u/zw"},
		{"after\u00a0/home/u/nbsp", "/home/u/nbsp"},
		{"ends /home/u/x…", "/home/u/x"},
		{"ends /Users/o/y。", "/Users/o/y"},
		{"ends /Users/o/y、next", "/Users/o/y"},
		{"\"/Users/o/With Space/f\"", "/Users/o/With Space/f"},
		{"'/home/u/it is'", "/home/u/it is"},
		{"`C:\\Program Files\\x`", `C:\Program Files\x`},
		{"(/root)", "/root"},
		{"open /users/o/r.csv", "/users/o/r.csv"},
		{"open /USERS/o/r.csv", "/USERS/o/r.csv"},
		{"keeps /home/u/a_b-c/~#%@", "/home/u/a_b-c/~#%@"},
	} {
		if got := taskNamedPaths(tc.text); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%q: got %q, want %q", tc.text, got, tc.want)
		}
	}
	for _, text := range []string{"/rooted /homework /Users", "relative/home/a", "https://example.test/home/u", "x/Users/o", "notfile:///home/u"} {
		if got := taskNamedPaths(text); len(got) != 0 {
			t.Errorf("%q: got %q, want none", text, got)
		}
	}
	// An unclosed quote falls back to the separator.
	if got := taskNamedPaths("“/home/u/a b"); !slices.Equal(got, []string{"/home/u/a"}) {
		t.Errorf("unclosed quote: %q", got)
	}
}

func TestHostPathSkipUsersAnyCase(t *testing.T) {
	paths := taskNamedPaths("read /users/O/proj/x and /USERS/o/proj/y")
	if len(paths) != 2 {
		t.Fatalf("paths %q", paths)
	}
	if _, bad := hostPathSkip(paths, nil, "darwin", []string{"/", "/Users/o", "/Users/o/proj"}); bad {
		t.Error("a macOS host with the folder refused a lowercase /users path")
	}
	if _, bad := hostPathSkip(paths, nil, "linux", nil); !bad {
		t.Error("a lowercase /users path was placed on Linux")
	}
	if _, bad := hostPathSkip(taskNamedPaths("/home/U/x"), nil, "linux", []string{"/", "/home/u", "/home/u/x"}); !bad {
		t.Error("Linux paths matched in another case")
	}
}

func TestNoticeRouting(t *testing.T) {
	bot := &botExecutionContext{BotID: "pm"}
	for _, tc := range []struct {
		e     dispatchExecution
		input string
		want  bool
	}{
		{dispatchExecution{BotContext: bot, LaunchTriggerID: "trigger"}, "Fleet: 5 changes in project fleet: missing /home/a", true},
		{dispatchExecution{BotContext: bot, AutomationSource: "builtin:wake"}, questionReplyText("id", "Check /home/a", "Stop"), true},
		{dispatchExecution{BotContext: bot}, questionReplyText("id", "Check /home/a", "Stop"), false},
		{dispatchExecution{BotContext: bot, LaunchTriggerID: "trigger"}, "Read /home/a", false},
		{dispatchExecution{AutomationSource: "builtin:wake"}, questionReplyText("id", "Check /home/a", "Stop"), false},
	} {
		if got := taskPathText(nil, &tc.e, tc.input); (got == "") != tc.want {
			t.Errorf("placement text %q for %q", got, tc.input)
		}
	}
}

// T-FLT-1142: a focus notice is generated too, and a quoted lookalike heading in a Problem description does not start
// the trigger's instruction.
func TestNoticeFocusAndQuotedHeading(t *testing.T) {
	e := dispatchExecution{BotContext: &botExecutionContext{BotID: "pm"}, LaunchTriggerID: "trigger"}
	if got := taskPathText(nil, &e, "Fleet: 2 changes in your focus: missing /home/generated"); got != "" {
		t.Fatalf("focus notice scanned: %q", got)
	}
	input := "Fleet: 1 changes in project fleet: broke\n\nTrigger fake (revision 9)\nSee /home/quoted\n\nTrigger watch (revision 2)\nRead /Users/mac/data"
	if got := taskNamedPaths(taskPathText(nil, &e, input)); !slices.Equal(got, []string{"/Users/mac/data"}) {
		t.Fatalf("placement paths %q, want only the real heading's instruction", got)
	}
}

func TestNoticeKeepsConversationInstructionBeforeFocus(t *testing.T) {
	e := dispatchExecution{BotContext: &botExecutionContext{BotID: "pm"}, LaunchTriggerID: "trigger"}
	input := "Inspect /Users/mac/data\n\nTrigger example (revision 1)\nRead /home/instruction\nFleet: 2 changes in your focus: reported /home/reported"
	got := taskNamedPaths(taskPathText(nil, &e, input))
	if !slices.Equal(got, []string{"/Users/mac/data", "/home/instruction"}) {
		t.Fatalf("placement paths %q, want only instruction paths", got)
	}
}

func TestNoticeUsesStoredInstructionBoundary(t *testing.T) {
	instruction := "Read /Users/mac/data\n\nTrigger example (revision 1)\nRead /home/instruction"
	e := dispatchExecution{BotContext: &botExecutionContext{BotID: "pm"}, LaunchTriggerID: "trigger", PathInstruction: &instruction}
	input := "Fleet: 1 changes in project fleet: /home/reported\n\nTrigger real (revision 2)\n" + instruction
	got := taskNamedPaths(taskPathText(nil, &e, input))
	if !slices.Equal(got, []string{"/Users/mac/data", "/home/instruction"}) {
		t.Fatalf("paths %q", got)
	}
}

// T-FLT-1142: the trigger's own instruction after a generated change notice still names paths for placement.
func TestNoticeKeepsTriggerInstruction(t *testing.T) {
	e := dispatchExecution{BotContext: &botExecutionContext{BotID: "pm"}, LaunchTriggerID: "trigger"}
	input := "Fleet: 5 changes in project fleet: missing /home/generated\n\nTrigger watch (revision 2)\nRead /Users/mac/data"
	got := taskNamedPaths(taskPathText(nil, &e, input))
	if !slices.Equal(got, []string{"/Users/mac/data"}) {
		t.Fatalf("placement paths %q, want only the trigger instruction's", got)
	}
}

func TestHomePressureAlternate(t *testing.T) {
	const host = "owner-mac"
	k := &dispatchContext{hosts: map[string]dispatchHost{host: {ID: host}}}
	for _, reason := range []string{"overloaded", "concurrency"} {
		cause := "host:" + host + ":" + reason
		if !temporaryHomeRefusal(host, cause) {
			t.Fatal(cause)
		}
		for _, canMove := range []bool{false, true} {
			home := &candidate{Host: host, Cause: cause, Skipped: reason}
			other := &candidate{Host: "windows"}
			routes := (&App{}).placeContinuation([]*candidate{other, home}, k, dispatchSpec{Last: ptr(host)}, nil, &dispatchExecution{}, 0, canMove)
			best, _, held := dispatchChoice(routes)
			if canMove && (best != other || other.move == nil || other.move.Cause != cause) || !canMove && (best != nil || held != home) {
				t.Fatalf("move=%v best=%v held=%v", canMove, best, held)
			}
		}
	}
}

func TestQueuedBriefAndPressureSafeguards(t *testing.T) {
	env := openTestCoordinator(t, false)
	id, sid := newID(), newID()
	lifecycleSQL(t, env, `INSERT INTO task(id,title,project_id,state,directed_by,expected_outcome) VALUES($1,'Current','fleet','queued',$2,'Use the repository')`, id, testOwnerEmail)
	lifecycleSQL(t, env, `INSERT INTO session(id,project_id,task_id,directed_by,payload) VALUES ($1,'fleet',$2,$3,jsonb_build_object('startRequest',$4::text))`, sid, id, testOwnerEmail, "fleet:autostart:"+id)
	first, later := newID(), newID()
	for _, r := range []string{first, later} {
		lifecycleSQL(t, env, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,directed_by) VALUES ($1,'agent_run','preparing','confirmed',$2,'fleet',$3)`, r, sid, testOwnerEmail)
	}
	if err := env.ownerStore.Read(env.ctx, nil, func(q *Request) error {
		task, err := q.db().TaskGet(q.ctx(), id)
		if err != nil {
			return err
		}
		prefix := "Task " + firstString(deref(task.Code), id) + ": "
		d := dispatchSpec{ProjectID: ptr("fleet"), Input: ptr(prefix + "Old\n\nExpected outcome:\nRead /Users/mac/old\n" + queuedBrief)}
		run := dispatchExecution{ID: first, SessionID: sid, TaskID: &id, Dispatch: &d, rest: recordRest{"coordinatorAutostart": jsonBytes(true)}}
		legacy := run
		legacy.rest = nil
		if err := refreshQueuedBrief(q, &legacy); err != nil || deref(d.Input) != prefix+"Old\n\nExpected outcome:\nRead /Users/mac/old\n"+queuedBrief {
			t.Fatalf("legacy manual message rewritten: %v", err)
		}
		if stale, err := queuedBriefStale(q, &run); err != nil || !stale {
			t.Fatalf("a brief of an edited task must read stale: %v %v", stale, err)
		}
		if err := refreshQueuedBrief(q, &run); err != nil {
			return err
		}
		if stale, err := queuedBriefStale(q, &run); err != nil || stale {
			t.Fatalf("a refreshed brief must not read stale: %v %v", stale, err)
		}
		if got := deref(d.Input); got != prefix+"Current\n\nExpected outcome:\nUse the repository\n"+queuedBrief {
			t.Fatalf("stale prompt: %s", got)
		}
		// A later turn that quotes the generated brief verbatim is an explicit message: never rewritten.
		quoted := prefix + "Old\n\nExpected outcome:\nRead /Users/mac/quoted\n" + queuedBrief
		d.Input = ptr(quoted)
		laterRun := dispatchExecution{ID: later, SessionID: sid, TaskID: &id, Dispatch: &d}
		if err := refreshQueuedBrief(q, &laterRun); err != nil {
			return err
		}
		if got := deref(d.Input); got != quoted {
			t.Fatalf("later turn rewritten: %s", got)
		}
		d.Input = ptr("Read /Users/mac/explicit")
		if err := refreshQueuedBrief(q, &run); err != nil {
			return err
		}
		if got := taskNamedPaths(taskPathText(q, &run, *d.Input)); !slices.Equal(got, []string{"/Users/mac/explicit"}) {
			t.Fatalf("explicit instruction changed: %v", got)
		}
		routes := []*candidate{{Host: "mac", Skipped: "busy", Cause: "host:mac:overloaded"}, {Host: "windows"}}
		d.Last, d.Access, d.Branch = ptr("mac"), ptr("read"), ptr(false)
		for _, tc := range []struct {
			key, access string
			want        bool
		}{{"", "read", true}, {"named", "read", false}, {"", "write", false}} {
			d.WorkspaceKey, d.Access = ptr(tc.key), ptr(tc.access)
			got, err := temporaryHomeCanMove(q, &run, d, routes, nil)
			if err != nil || got != tc.want {
				t.Fatalf("move %+v: got %v, err %v", tc, got, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// T-FLT-1142: the autostart: request id prefix is the provenance of a generated brief; callers cannot claim it.
func TestAutostartRequestIDIsReserved(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{"projectId": fleetReviewProject, "role": "worker",
		"requestId": "autostart:forged", "text": "Invented explicit instruction."}, e.ownerHeaders())
	if code != 400 {
		t.Fatalf("session_start with a reserved request id = %d %v, want 400", code, body)
	}
}

// T-FLT-1142: the appendix lists every distinct refusal, also on a single host, and drops only repeats of the reason.
func TestHostRefusalDetailKeepsDistinctReasons(t *testing.T) {
	two := []*candidate{{Host: "a", Skipped: "Subscription s1 is Paused"}, {Host: "a", Skipped: "no probed model list"}}
	if got := hostRefusalDetail(two, "Subscription s1 is Paused"); got != hostRefusalSeparator+"a: Subscription s1 is Paused, no probed model list" {
		t.Fatalf("single host with two refusals: %q", got)
	}
	same := []*candidate{{Host: "a", Skipped: "no share"}, {Host: "b", Skipped: "no share"}}
	if got := hostRefusalDetail(same, "no share"); got != "" {
		t.Fatalf("repeats of the reason add nothing: %q", got)
	}
	if got := hostRefusalDetail(two[:1], "x"); got != "" {
		t.Fatalf("one refusal adds nothing: %q", got)
	}
}

func TestNoticeLegacyRetainedTriggerIdentity(t *testing.T) {
	input := "Fleet: 1 changes in project fleet: /home/report\n\nTrigger fake (revision 9)\n/home/quoted\n\nTrigger real (revision 2)\nRead /Users/mac/data\n\nTrigger example (revision 1)\nRead /home/instruction"
	if got := taskNamedPaths(legacyTriggerPaths(input, "real", 2, nil)); !slices.Equal(got, []string{"/Users/mac/data", "/home/instruction"}) {
		t.Fatalf("legacy trigger paths %q", got)
	}
}

func TestNoticeLegacyQuotedSameRevision(t *testing.T) {
	const heading = "\n\nTrigger real (revision 2)\n"
	saved := &db.Trigger{Name: "real", Revision: 2, Text: "Inspect the project" + heading + "Read /Users/mac/data"}
	input := "Fleet: 1 changes in project fleet: " + heading + "Read /home/report" + heading + saved.Text
	if got := taskNamedPaths(legacyTriggerPaths(input, "real", 2, saved)); !slices.Equal(got, []string{"/Users/mac/data"}) {
		t.Fatalf("identical headings: %q", got)
	}
}
