package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: fleet.md#persistent-bots: a fresh native thread gets the bot's memory body once; a resumed thread gets
// instructions no memory save changes, a pointer to bot_get and the memory revision ahead of its request.
// Risk: a bot that saves its memory on every run has its whole instructions appended to the resumed thread on every
// wake (the executor appends instructions whose text changed), or a resumed bot cannot tell its memory moved on.
func TestBotMemoryBodyOnlyOnFreshThread(t *testing.T) {
	bc := func(rev int64, memory string) *botExecutionContext {
		return &botExecutionContext{BotID: "b-1", BotRevision: 3, MemoryRevision: rev, ProjectID: "dam", Name: "PM", Instructions: "Manage.", Memory: memory}
	}
	start := func(native string, c *botExecutionContext) *contract.StartPayload {
		p := &contract.StartPayload{Instructions: ptr("Project rules."), Text: ptr("Wake."), NativeSessionId: strPtr(native)}
		applyBotContext(p, c)
		return p
	}

	fresh := start("", bc(7, "processed comment 41"))
	if got := *fresh.Instructions; !strings.Contains(got, "processed comment 41") || !strings.Contains(got, "revision 7") || !strings.Contains(got, `bot_get {"botId":"b-1"}`) {
		t.Fatalf("fresh thread instructions: %q", got)
	}
	if *fresh.Text != "Wake." {
		t.Fatalf("fresh thread request: %q", *fresh.Text)
	}

	resumed, later := start("thread-1", bc(7, "processed comment 41")), start("thread-1", bc(8, "processed comments 41, 42"))
	if *resumed.Instructions != *later.Instructions {
		t.Fatalf("resumed instructions change with the memory revision:\n%q\n%q", *resumed.Instructions, *later.Instructions)
	}
	if got := *resumed.Instructions; strings.Contains(got, "processed comment") || !strings.Contains(got, "Manage.") || !strings.Contains(got, `bot_get {"botId":"b-1"}`) {
		t.Fatalf("resumed thread instructions: %q", got)
	}
	if *resumed.Text != "[Fleet: bot memory is at revision 7.]\n\nWake." || *later.Text != "[Fleet: bot memory is at revision 8.]\n\nWake." {
		t.Fatalf("resumed thread requests: %q, %q", *resumed.Text, *later.Text)
	}
}
