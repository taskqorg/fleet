package main

// Claude Code takes a user message written to stdin while a turn runs (--input-format stream-json): after the next tool
// result it joins that turn; once the answer is already streaming, it gets a turn of its own in the same process. The
// CLI takes every line it read before EOF and says so with command_lifecycle "started" (seen on 2.1.326 and 2.1.357).

import (
	"io"
	"sync"
)

// claudeUserLine: one stream-json user message. The CLI drops a uuid it has already seen in the conversation.
func claudeUserLine(text, uuid string) []byte {
	line := M{"type": "user", "message": M{"role": "user", "content": []any{M{"type": "text", "text": text}}}, "parent_tool_use_id": nil}
	if uuid != "" {
		line["uuid"] = uuid
	}
	return []byte(enc(line) + "\n")
}

// claudeInput: the open stdin of one Claude run and the steers written to it that the CLI has not yet taken.
type claudeInput struct {
	mu      sync.Mutex
	stdin   io.WriteCloser    // nil once closed
	pending map[string]string // message uuid -> command
	usage   any               // of the results that did not end the run
	turns   any
}

// steer writes text into the run; false once its result closed stdin.
func (c *claudeInput) steer(text, command string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stdin == nil {
		return false
	}
	id := newUUID()
	if _, err := c.stdin.Write(claudeUserLine(text, id)); err != nil {
		return false
	}
	if c.pending == nil {
		c.pending = map[string]string{}
	}
	c.pending[id] = command
	return true
}

// observe answers the command of a steer the CLI has just taken. A result after an earlier one gets that one's usage and
// turns added: Fleet reads a run's totals from its last result, and Claude reports them per turn.
func (c *claudeInput) observe(event M) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch event["type"] {
	case "command_lifecycle":
		id, _ := event["command_uuid"].(string)
		if command, ok := c.pending[id]; ok && event["state"] == "started" {
			delete(c.pending, id)
			return command
		}
	case "result":
		if typed[harnessEvent](event).notificationResult() {
			return ""
		}
		if c.usage != nil {
			event["usage"] = addCounts(c.usage, event["usage"])
		}
		if c.turns != nil {
			event["num_turns"] = addCounts(c.turns, event["num_turns"])
		}
		c.usage, c.turns = event["usage"], event["num_turns"]
	}
	return ""
}

// turnEnded closes stdin at a result, so the CLI exits once it has run what it read. false: a steer is still to run.
func (c *claudeInput) turnEnded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.close()
	return len(c.pending) == 0
}

// drain closes stdin and answers the commands of the steers the CLI never took.
func (c *claudeInput) drain() (commands []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.close()
	for _, command := range c.pending {
		commands = append(commands, command)
	}
	c.pending = nil
	return commands
}

func (c *claudeInput) close() {
	if c.stdin != nil {
		_ = c.stdin.Close()
		c.stdin = nil
	}
}

// addCounts sums two usage reports: numbers add, objects add by key, anything else keeps the later value.
func addCounts(earlier, later any) any {
	if later == nil {
		return earlier
	}
	// Decoded numbers are json.Number; a sum made here is a float64.
	if a, ok := num(earlier); ok {
		if b, ok := num(later); ok {
			return a + b
		}
	}
	switch b := later.(type) {
	case M:
		if a, ok := earlier.(M); ok {
			out := M{}
			for k, v := range a {
				out[k] = v
			}
			for k, v := range b {
				out[k] = addCounts(a[k], v)
			}
			return out
		}
	}
	return later
}
