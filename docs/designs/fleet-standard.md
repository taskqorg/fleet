# Fleet standard: one way per layer

Status: stages 0–11 and closing S1–S10 cleanups merged, 2026-11-21; see [What remains](#what-remains). Owner decision:
refactor every layer onto these standards first, with no new tests; tests come after, only where a check earns its
place.

## Why

A read-only review of origin/main (go/coordinator 49.7k lines, go/executor 15.2k, gateway 2.8k, update 1.9k,
app 6k, packages/ui 5k) found the same jobs done many ways:

| Concern | Variants today |
|---|---|
| Data storage | ~45 record kinds in one JSONB `document` table next to ~45 typed tables |
| Database access | 15 helper patterns, 737 raw SQL statements, 4147 `map[string]any` accessor uses |
| Transactions / locks | 7 entry points / 5 lock mechanisms; every write takes GLOBAL |
| Soft delete | 7 schemes |
| Change feed / wake | 6 mechanisms |
| Row-level security | one expression copy-pasted 23 times, 26 SECURITY DEFINER escapes |
| Operations | 179 ops via 9 registration helpers; ~96 typed, ~70 re-parsed maps, 13 raw |
| Authorization | ~10 owner/role variants, 404 vs 403 inconsistent, agent tools skip the guard on one path |
| Retries / claims | coordinator 7 + 7, executor 6 delivery schemes |
| State writers | execution.state written by 13 files, no forward-only check on 2 paths |
| Problems for the owner | 6 open/close mechanisms with opposite dedupe rules |
| MCP servers | written by hand 8 times |
| Host protocol | generated types, ~970 untyped lookups in the executor |
| App data fetching | 7 ways, ~40 hand-written invalidation predicates |

Each variant is a choice an agent must make, and each pair of variants is a place where two rules disagree.
The goal is one way per concern, written once, checked mechanically, so an agent has no choice to make.

Language and platform stay: Go, PostgreSQL, TypeScript/React. Experiment 2 (2026-11-20) showed a durable
workflow framework (DBOS) made agent work worse on this code, sqlc was neutral for agents and cut hand SQL
in `connections.go` from 56 to 4, and executable invariants caught a real defect before commit.

## The standards

**S1 Schema.** Every entity is a typed table with real columns and foreign keys with `ON DELETE` rules.
JSONB only for genuinely open payloads, in a column named `payload`. The `document` table and the `data`
mirror columns of `execution`/`task`/`question` go away. Delete = `deleted_at` column plus one generated
`live` policy; `archived_at` and similar are their own columns. Visibility = one SQL function
`fleet_visible(project_id)` used by every policy; scope changes only through one Store helper that
restores it. Migrations (`go/coordinator/migrations/`, one file each) only change tables; functions, triggers and policies live in idempotent
files under `go/coordinator/schema/`, so each has exactly one current definition. The
[migration runner](../../go/coordinator/migrations/README.md#startup) checks their recorded hashes at startup.

**S2 Queries.** Only sqlc (pgx/v5) from `go/coordinator/queries/<area>.sql` into package `fleet/coordinator/db`.
No SQL string literals in Go, no `map[string]any` read from the database, no `doc{}`/`astr`/`num` accessors.

**S3 Transactions.** Two entry points: `store.Read(ctx, q, fn)` and `store.Write(ctx, q, locks, fn)`.
Locks are entity keys declared by the caller (GLOBAL only by name, where truly global). Effects after
commit or rollback only through `afterCommit(q, fn)` and `afterRollback(q, fn)` (`onEnd` stays internal to
`store.go` and `tx.go`). The auth cache is fenced and cleared only by writes holding `GLOBAL` (which all
person, grant, initial-member and host writes hold). A background pass holds `GLOBAL` or `DISPATCH` for one
unit of its work (one placement, one step), never for its whole queue: every write that needs them waits only that long.
Declared GLOBAL and DISPATCH locks are tried under local write admission. On a miss, admission rolls back any partial
acquisition and releases its local write slots before waiting for the busy lock on its own. One wait per shared key
uses a database connection at a time in each coordinator process. The write starts in a fresh transaction after it
acquires the full declared set in canonical order. Writers retrying the GLOBAL and DISPATCH pair take turns re-entering
once the shared-lock wait finishes. Waiting for a busy database lock never holds the pair's retry slot.
Host holder authorization reads live grants in the caller's transaction, temporarily widening row scope only for that
read. It must not check out another connection while the caller holds one.

Coordinator pool checkout, statements and idle transactions have independent timeouts described in the
[coordinator settings](../coordinator-build.md#run). The PostgreSQL idle timeout closes the backend even if the
transaction's Go caller is still blocked. The caller releases the checkout when it unwinds.

**S4 Operations.** The contract (`contracts/ops-*.schema.json`) fully declares an operation: request,
reply, `read`, `long`, `errors`, `auth` (`person` | `project:<path>` | `holder:<kind>` | `architect` |
`owner` | `system`), `agent` (`no` | `tool` | `bound:<binder>`), `description`, optional `audit`.
Go registers each with one line `op("name", handler)` where the handler is
`func(q *Request, r *contract.XRequest) (contract.XReply, error)`. One dispatcher `runOp` serves
`/api/ops`, every MCP surface and nothing else; REST aliases are removed. Fixed rules: object not visible
→ 404; visible but role missing → 403; no person → refused unless `auth: system`. Audit through one
`audit(q, target, field, prev, next)` helper.

**S5 State machines.** Each machine (execution, task, question, experiment, command, artifact copy,
store, pipeline step, resource build/repair) has one transition table `map[from][]to` and one
`<x>Transition(q, id, event)` function, the only writer of its state column, which also runs the side
effects (totals, ended events, command stop).

**S6 Background work.** The work kit owns durable item retries. Registered queues keep `attempts`,
`next_attempt_at` and `last_error` columns, their own period and one wake channel.
Periodic passes re-observe current eligibility on the existing schedule through `every()` or `everyWake()`
in `background.go`. See [coordinator passes](fleet-telemetry.md#coordinator-passes) for item isolation.
No `go func`, `time.Sleep`, tickers or
mutex maps elsewhere except HTTP/stream plumbing. Problems for the owner only through `problems.go`
(condition rules via `problemsSync`, one dedupe rule). Wakes only through `wake_outbox` or `afterCommit`.

**S7 Host protocol and executor.** `contracts/host-protocol.schema.json` gets a route map
(route → request, reply, long) and a typed `Command` union and `Capability` enum; one capability gate in
`go/contract`. Executor: one durable outbox for everything leaving the host, one HTTP client factory,
one outcome classifier, one `supervise.Spawn` for child processes, one goroutine helper that recovers
and reports. Files between processes (gateway snapshot, spool, update files) come from a schema.

**S8 MCP.** One `go/mcpserve` package (JSON-RPC loop, initialize, tools from the contract) used by all
eight servers.

**S2a Query cost.** Measure a query as the app runs it. For a screen, call `db_explain {view, args}` (owner or full
access): it runs the view as the caller under RLS, records its statements and answers each one's EXPLAIN (ANALYZE,
BUFFERS), with no shell on the database host. For any other query, as role `fleet_app` with RLS
(`SET ROLE fleet_app; SELECT set_config('fleet.project_ids','*',false), set_config('fleet.person','<email>',false);
SET statement_timeout='20s'; EXPLAIN (ANALYZE) …`). As postgres, RLS is bypassed and the plan can be 3-5 times faster
than the app's (runners, 2026-11-26). Under RLS an index serves a user condition only when its functions are
leakproof. Plain comparisons of timestamps, numbers and text, and `IS NULL`, are leakproof. Regular expressions, most
casts and enum comparisons are not. So a screen query chooses its rows by such columns (or reads an index-only
summary such as `execution_spend`), and only then joins and builds what it returns. Sums that a screen rereads are
kept by a pass or at ingest (`runner_call_hour`), not recomputed per read ([data layer](fleet-data-layer.md)).
The whole condition must be leakproof. A key compared with a value taken from another row's JSON
(`t.id = c.payload->>'runToken'`), cut out of a text or built from another row's number
(`a.target = 'problem:P-' || p.seq`) is not, and each call then reads the whole table (`run_token`,
`execution`, 2026-12-23). Compute the value first (a parameter, a scalar subquery or a `MATERIALIZED` step), then
compare the key with the finished value.

*Two-role plan check.* The go-test job plans every sqlc statement that a change adds or alters, as `fleet_app` and as a
role that bypasses RLS (`checkStatementPlans` in `go/coordinator/plan_check_test.go`, run by `TestSQLRules`). A key used
only in the second plan is a CI warning with the statement, the table and the lost key. It never stops a merge: weigh
the size of the table and how often the statement runs. When the schema or a migration changes, it plans all statements
and lists the losses in a notice that may name old ones, because there is no base schema to compare with. It does not
see SQL inside functions and triggers, nor SQL written by hand outside `queries/`. It shows neither time nor table size.
EXPLAIN through the read connection (`sql_query`) shows a false good plan: its role bypasses RLS, and it showed an index
scan for a statement that read all of `execution` in the app.

**S9 App.** A screen reads one view operation (`view: true` in its contract) through `useView(name, request)`.
Other reads use `useOp(name, request)`: the cache key is the operation and its canonical request, and invalidation
comes from server-sent `touches`. Lists stay on `useListPage`. Screens never reread on focus or visibility, and a
hidden tab reads nothing. View replies carry no stored blobs. No raw `op()` reads
in views, no `any`. Contract list rows are closed types. One JSON source for presets, view grammar and harness
lists. See [data layer](fleet-data-layer.md).

**S10 Enforcement.** `go/coordinator/DESIGN_RULES.md` lists S1–S11; `design_rules_test.go` scans the
coordinator source (go/parser) and fails on SQL literals (`R-SQL`) and non-S3 transaction and `onEnd` calls (`R-TX`)
outside the files that own them. One goroutine rule covers the coordinator, the executor, the gateway and the updater
(`TestGoroutineRule` in `go/errtrack`): a `go` statement goes through `errtrack.Go`, and in the coordinator goroutines,
sleeps and tickers stay in the owned loops. `TestDesignTransactions` checks the work kit rule: `background.go` keeps
periodic passes and background helpers in its named functions, passes are registered at startup only, and the kit's
areas schedule nothing and open no transaction. The executor's HTTP clients come only from `httpclient.go` (`E-HTTP`)
and the gateway starts no child process (`G-PROC`). State-column writes outside the owner
and transition tables are checked by `TestDesignStateWrites` and `TestDesignTransitions` across all declared state machines
(`resource_build`, `resource_project_summary`, `resource_metadata_repair`, `command`, `execution`, `pipeline step`,
`task`, `question`, `experiment`, `host`, `connection_key`, `artifact_copy`, `store`, `question.cause` and `audit_log`).

**S11 External resource lifecycle.** Every resource Fleet creates outside PostgreSQL has one owning
Fleet entity, a symmetrical close or retire operation, and a level-triggered idempotent reconciler.
This includes forge pull and merge requests, managed remote branches, host worktrees and SQLite
journal state. The owner records the desired state. A work kit queue or an `every()` pass compares
that state with the external observation and keeps reconciling until they agree, including after
restart or partial completion. A one-shot cleanup callback cannot satisfy this rule.

### Actor-kind refusals

Fleet supports, observes and guides authorized work. A refusal must use one of the four grounds under [Question answer authority](fleet-people-access.md#question-answer-authority). The same grounds apply to operation access. Person, service credential and agent run are actor kinds. They confer no independent permission or refusal. Review checks a new refusal against these grounds.

## Engineering principles

The owner's standing engineering principles. They bind every attempt, beside the standards above; briefs do not
restate them. UI principles: [the principles card](../design-system/owner-rules.md#principles-card).

1. **Agentic first.** Apply [R7](../../fleet.md#principles). For a new operation, align its catalogue and applicable native and outside MCP exposure with the server's authorization checks (S4, S8). Use the existing Questions route for a missing decision and verify the result through the operation's normal read path.
2. **Help, not block.** No new CI gate for its own sake and no invented limits. A limit is a setting with a
   permissive owner default; agents get precise information, instructions and tools instead.
3. **Fix as a class.** Fix the cause for every case of its kind, never field by field. Requirements come first, then
   entities and storage, with the fewest that serve (Occam's razor). Ops mechanics (updates, host preparation,
   access) follow one written procedure, designed and approved before code.
4. **Verify at the right level.** Query cost is measured with `EXPLAIN (ANALYZE)` as the app role under RLS (S2a),
   and the change is checked live on production; no large inherited test matrices.
5. **Fleet onboards accounts.** Keys and subscriptions are connected through Fleet onboarding and its status view,
   never through a manual checklist for the owner.
6. **No low-stakes questions.** Decide numbers and mechanical options yourself and report the choice in one line;
   ask the owner only for real product decisions.
7. **Legacy data may go.** Data the system no longer supports may be deleted in a migration: count the rows and
   check the backup first; no compatibility layer for it.
8. **One home per definition.** Agents, pipelines and the catalogue change by a pull request to the repository, even
   after a hotfix save in Fleet; projects, bots and settings change in Fleet. Never copy a change by hand between the
   repository and the store ([one home per kind](fleet-definition-editors.md#one-home-per-kind)).

## How the work runs

- One stage = one pull request to `main`, merged within the stage. A stage that cannot finish is reverted,
  never left half-done.
- One worker per stage, a second only on files the first does not touch.
- Workers do not add tests. They run: build, `go vet`, the design-rules scan, and the one or two outside
  test files named in the stage. The full suite runs in CI only.
- Each worker brief has a stop condition: the stage's "done" list below.
- Owner gets one line per merged stage.

## Stages

| # | Stage | Done when | Merged |
|---|---|---|---|
| 0 | Ground: merge the silent-skip test fix (55 PG tests no longer skip), this document, DESIGN_RULES.md with S10 scan + legacy allowlist | merged; scan passes with allowlist | #675 |
| 1 | Foundations: sqlc toolchain + `db` package, `store.Read/Write`, `afterCommit`, `fleet_visible()`, schema functions split, `op[Req,Rep]` + `auth`/`agent` in the contract generator, single `runOp`, `mcpserve`, generalized work kit | new primitives used by at least one area each; old ones untouched | #676, #677 |
| 2 | Operations: every op on `op[Req,Rep]` with schema `auth`/`agent`; delete `gatedOp`, `gatedObjOp`, `shaped`, `agentOps`, `architectOps`, REST aliases | no raw/shaped ops; agent tools guarded | #679 |
| 3 | Executions, tasks, questions, artifacts, definitions, experiments on sqlc; transition owners; drop `data` mirrors | these files off the allowlist | #681, #691, #693 |
| 4 | Conversations: session, message, event, command, handoff into tables | `document` no longer holds them | #682, #692 |
| 5 | Hosts, accounts, connections, tokens into tables (reuse exp2/C); typed host protocol on the coordinator side | allowlist shrinks by these files | #687 |
| 6 | Pipelines and Lab onto the kit and transitions; delete advance goroutines and lock maps | no `go func` in these files | #689 |
| 7 | Resource projection onto the kit (reuse exp2/B), analytics on sqlc | resource files off the allowlist | #678 |
| 8 | Delivery, audit, uploads and small kinds; delete `document`; cleanup reference map from foreign keys | `document` table dropped | #694, #697, #698, #699 |
| 9 | Executor: typed commands, single outbox, `supervise.Spawn`, `mcpserve`; gateway/update error tracking | executor `jStr` count 0 | #680, #688, #696 |
| 10 | App: `useOp`, closed row types, single preset/harness source | no raw `op()` reads or `any` in views | #686 |
| 11 | Tests: delete tests of removed internals, keep invariant checks; full suite green | CI green on main | this stage's pull request |

## What remains

S1–S10 enforcement is complete. S11 adds the external lifecycle requirement. Resource owners must still account for any teardown paths that lack level-triggered reconciliation.

The remaining items from Stage 11 and post-Stage 11 cleanups are all resolved:
- **Executor:** `jStr`, `jObj` and `jBoolOr` are gone from non-test code; all five stdio MCP servers serve through `go/mcpserve`.
- **Schema:** `command.execution_id` (migration 85) and `person_setting.email` (migration 86) both carry their foreign keys again; people reload upserts and prunes removed people instead of deleting every row.
- **Coordinator S3/S5/S6/S10:** `task`, `artifact_copy` (`artifact_states.go`) and `store` (`artifact_states.go`) transition tables and write ownership are enforced by `TestDesignStateWrites` and `TestDesignTransitions`; `background.go` scheduling helpers are verified by `TestDesignTransactions`; `onEnd` is internal to `store.go` and `tx.go` (`R-TX`) with callers on `afterCommit` / `afterRollback`; and `Store.txLocks` fences and invalidates the auth cache only on writes holding `GLOBAL`.
- **Stage 11 fixes:** a coordinator read token is revoked when the last read of an ended token releases it (the 10 s pass stays as the backstop), a start with `"harness": null` fails as an unknown harness instead of starting codex, and a host poll answers a pending command whose stored row is unchanged from the reply it prepared before (`pollPrepared`, `host_poll.go`) instead of decoding it again.
