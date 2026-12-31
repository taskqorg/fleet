// Command executor is the Fleet host executor: it polls the coordinator, runs harness sessions and lab scripts,
// keeps its journal in SQLite and delivers receipts and events through a durable outbox.
// Behaviour reference: crates/executor (Rust) at origin/main.
package main

import (
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fleet/errtrack"
	"fleet/obs"
	"fleet/projectpublisher"

	_ "modernc.org/sqlite"
)

// JSON values are decoded with encoding/json into any (map[string]any, []any, string, float64, bool, nil), the Go form of
// serde_json::Value in the Rust executor.

// Session is one native stdin/stdout protocol conversation (codex app-server, ACP). The executor writes Initialize()
// first (through writeFrame, which journals the bytes before the pipe write), then feeds every stdout line to Receive: it
// returns frames to write back, an optional event to journal, and done when the turn reached a terminal outcome (ACP).
// An error means the outcome is unconfirmed; the executor never replays.
type Session interface {
	Initialize() map[string]any
	Receive(frame map[string]any) (requests []map[string]any, event map[string]any, done bool, err error)
	// Steer returns the frame for a `steer` command, or nil when this session cannot steer now (codex: turn/steer with
	// expectedTurnId; other harnesses return nil). The answer arrives later as an event {type: "steer.result", commandId, ok}.
	Steer(text, commandID string) map[string]any
}

// Harness is one agent harness (codex, claude, antigravity, acp). Part E2
// implements it and registers each in Harnesses from init(). Order of calls in run():
//
//	cmd, stdin := h.Command(dir, native, p)   // codex without account: the exec form
//	... the executor appends env, cwd, profile flags, codex -c/--disable flags ...
//	h.WireMCP(cmd, p, servers, extra)         // claude: --mcp-config/--allowedTools; codex: -c mcp_servers.* flags; ACP: no-op
//	cmd, s := h.Protocol(cmd, root, native, p, servers) // codex: codex::command (app-server, keeps -c/--enable/--disable) + Session
//	                                          // (fork from p.fork.nativeSessionId when native == ""); ACP: cmd + Session; claude: cmd, nil
//	every stdout event: h.Normalize(event)    // claude rate_limit_event -> limit_reading; others: unchanged
type Harness interface {
	Command(dir, native string, p map[string]any) (cmd *exec.Cmd, stdin []byte, err error)
	// servers: name -> {"command": string, "args": []any, "tools": []string (codex enabled_tools; nil = all), "env": []string
	// (codex env_vars)}. "fleet" is the executor's own delegation server; others are profile and connection servers.
	WireMCP(cmd *exec.Cmd, p map[string]any, servers map[string]any, extraTools []string) error
	Protocol(cmd *exec.Cmd, root, native string, p map[string]any, servers map[string]any) (*exec.Cmd, Session)
	Normalize(event map[string]any) map[string]any
}

// Blocks is the transcript block state of one execution (harness::Blocks): Project returns the normalized projection
// (session, completed, blocks, ...) of one event; at is the record time in ms.
type Blocks interface {
	Project(harness string, event map[string]any, at uint64) map[string]any
}

// Filled by part E2: Harnesses keyed by harness name ("codex", "claude", "antigravity", "acp"), NewBlocks, and runMCP
// (the `mcp` subcommand).
var (
	Harnesses = map[string]Harness{}
	NewBlocks func() Blocks
	runMCP    = func([]string) error { return fmt.Errorf("mcp: not built") }
)

//go:embed journal.sql
var journalSQL string

// journalSynchronous is the journal's fsync level. A variable only so the test binary can skip fsync: no test can
// observe a lost power, and fsync was most of the time of the tests that open a journal.
var journalSynchronous = "FULL"

// openJournal opens the journal with the Rust executor's file format and pragmas and applies the journal.sql sections
// above its user_version. A behind journal is migrated under BEGIN IMMEDIATE, the version read again inside the lock, so
// two processes opening one journal never run a section twice.
func openJournal(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous("+journalSynchronous+")&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := migrateJournal(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// openJournalReader: a read-only handle for the host report. WAL readers never wait for the writer, so a long
// transaction or a slow fsync on the main handle cannot hold the report back.
func openJournalReader(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(1000)&_pragma=query_only(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	return db, nil
}

// journalSections: journal.sql split at its "-- version N" lines, numbers strictly increasing from 1; a header written any
// other way is an error, never silently part of the previous section.
func journalSections() ([]string, error) {
	var out []string
	for _, line := range strings.Split(journalSQL, "\n") {
		if n, ok := strings.CutPrefix(line, "-- version "); ok {
			if v, err := strconv.Atoi(n); err != nil || v != len(out)+1 {
				return nil, fmt.Errorf("journal.sql: header %q, want version %d", line, len(out)+1)
			}
			out = append(out, "")
			continue
		}
		if l := strings.ToLower(strings.TrimSpace(line)); strings.HasPrefix(l, "--") && strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(l, "--")), "version") {
			return nil, fmt.Errorf("journal.sql: malformed header %q", line)
		}
		if len(out) > 0 {
			out[len(out)-1] += line + "\n"
		}
	}
	return out, nil
}

func migrateJournal(db *sql.DB) (err error) {
	sections, err := journalSections()
	if err != nil {
		return err
	}
	var have int
	if err := db.QueryRow("PRAGMA user_version").Scan(&have); err != nil {
		return err
	}
	if have >= len(sections) {
		return nil // current: no write lock
	}
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			db.Exec("ROLLBACK")
		}
	}()
	if err := db.QueryRow("PRAGMA user_version").Scan(&have); err != nil {
		return err
	}
	for i := have; i < len(sections); i++ {
		if _, err := db.Exec(sections[i]); err != nil {
			return fmt.Errorf("journal version %d: %w", i+1, err)
		}
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version=%d", i+1)); err != nil {
			return err
		}
	}
	_, err = db.Exec("COMMIT")
	return err
}

// subcommands: argv[1] -> handler. No argument runs the executor loop.
var subcommands = map[string]func(args []string) error{
	"design-capture-client":    captureBrokerCLI,
	"health-reporter":          runHealthReporter,
	"heavy-command-run":        runHeavyCommand,
	"scoped-browser-readiness": runScopedBrowserReadiness,
	"heavy-local":              runHeavyLocal,
	"heavy-browser":            runHeavyBrowser,
	"owner-heavy-browser":      runOwnerHeavyBrowser,
	"project-publisher":        func([]string) error { return projectpublisher.Serve() },

	"mcp":                 func(args []string) error { return runMCP(args) }, // part E2
	"mcp-guardian":        mcpGuardian,
	"code-shell":          codeShellGuardian,
	"shell-guard":         shellGuardCLI,
	"scene-chromium":      runSceneChromium,
	"run-worker":          runWorker,
	"zoom-replay-worker":  runZoomReplayWorker,
	"zoom-transport":      runZoomTransport,
	"private-preview-job": runPrivatePreviewJob,
	"reproject":           func([]string) error { return reproject() },
	"selftest":            selftest,
	"connection":          connectionCLI, // connection call <connection> <tool> [spec file]
	"site-pass":           sitePassCLI,   // site-pass <project> <target> --out <file> [--curl] [--renew]
	"local-agent":         localAgentCLI, // local-agent <claude|codex|antigravity> <token name> [< token]

	"worker-scope-probe": workerScopeProbe,
}

// childSpans: a subcommand is a child of the executor; its spans join the executor's staged file, which the executor
// sends. Without that folder (a sandbox, another user) it records nothing. The publisher has its own sink.
func childSpans(subcommand string) {
	underRun(os.Getenv(runTraceEnv))
	if subcommand == "project-publisher" {
		return // its own service user: it keeps its spans in memory until the executor takes them
	}
	joinSpool(envOr("FLEET_DATA_DIR", defaultDataDir()))
}

// joinSpool sends this process's spans to the staged file of the executor whose data folder is data.
func joinSpool(data string) bool {
	dir := filepath.Join(data, "spans")
	host, err := os.ReadFile(filepath.Join(dir, spanHostFile))
	if err != nil {
		return false
	}
	spanDir, obs.HostID = dir, strings.TrimSpace(string(host))
	obs.SetSink(appendSpan)
	return true
}

func main() {
	obs.Main("executor", version)
	if goToolexecInvocation() {
		if err := runGoToolexec(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "fleet-go-toolexec:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 {
		childSpans(os.Args[1])
	}
	run := runExecutor
	if heavyGoInvocation() {
		run = func() error { return runHeavyGo(os.Args[1:]) }
	} else if mcpDependencyInvocation() {
		run = mcpOwnedCommand
	} else if len(os.Args) > 1 {
		h, ok := subcommands[os.Args[1]]
		if !ok {
			fmt.Fprintf(os.Stderr, "executor: unknown subcommand %q\n", os.Args[1])
			os.Exit(2)
		}
		run = func() error { return h(os.Args[2:]) }
	}
	// Error tracking runs only once the executor itself started it (startTelemetry); elsewhere these are no-ops.
	defer func() {
		if p := recover(); p != nil {
			errtrack.Panic(p, map[string]string{"span": "main"})
			panic(p)
		}
	}()
	if err := run(); err != nil {
		errtrack.Capture(err, map[string]string{"span": "main"})
		errtrack.Flush(2 * time.Second)
		fmt.Fprintln(os.Stderr, "executor:", err)
		os.Exit(1)
	}
}
