# Observability

## Overview

`obs` builds trace spans, propagates W3C trace context, instruments HTTP handlers and transports, and brings spans to ClickHouse through a store on disk.

## Interface

- `Start`, `StartAt`, `From`, `WithRun`, `RunOf`, `WithRemote`, and `Traceparent` create and propagate execution context.
- `Span.StartTime` returns the local start used for elapsed timings. `Span.Set`, `Fail`, and `End` record attributes, error class, timing, and completion.
- `Handler` and `Transport` wrap HTTP server and client paths. `Recorder` captures response status and access-refusal state; `MarkRefused` marks an access refusal.
- The doors (`doors.go`): `Main` names a program; `Client`, `Command`, `Child` and `Wait` record outbound calls, child programs and waits; `(*Span).Statement` adds a database statement to a span and its parents. `Spool` and `BatchFiles` (`files.go`) keep the spans of programs that do not send them themselves.
- `SetFailHook` receives a recovered panic of `Handler` or `Pass` (before it is re-raised) and a failed `Pass`, with the span name; `errtrack` sets it.
- `RunGoProfiles` samples CPU, block and mutex time in one service process and sends ranked function readings through its installed span sink. See [Go profiles](../../docs/designs/fleet-telemetry.md#go-profiles).
- `QueryObservedRows` decodes ClickHouse JSONEachRow directly into typed rows and traces the exchange and decode separately.
- `ClickHouse` migrates, inserts, queries and runs row-less statements (`Exec`, the purge's lightweight `DELETE`) over HTTP. `Writer` moves spans from memory to the store and sends them in `Run` ([store on the coordinator's disk](../../docs/designs/fleet-telemetry.md#store-on-the-coordinators-disk)). `AddBatch` stores a host's rows under a key, `Remove` deletes the rows of executions, `Waiting` and `Loss` report what waits and what is lost. The program links the `sqlite` driver. `PayloadStorageWrites` copies bounded, process-local timestamps for the coordinator's payload-storage roots.

## Invariants

- Trace IDs and span IDs are fixed-width lowercase hexadecimal values; invalid traceparent input is not propagated ([obs.go](obs.go)).
- A span ends once. `Valid` identifies complete spans, while `Classify` gives stable error classes ([obs.go](obs.go)).
- `Writer.Add` never waits: a full channel drops and counts. A stored group is saved before its insert and repeated unchanged until its outcome is known ([clickhouse.go](clickhouse.go), [spool.go](spool.go)).

## Side effects

- `SetSink` invokes a process-wide span sink when spans end; `SetFailHook` a process-wide failure hook ([obs.go](obs.go)).
- HTTP wrappers add trace headers and record response results ([obs.go](obs.go)).
- `ClickHouse` sends HTTP migrations, inserts, queries and deletes; `Writer.Run` writes the SQLite file at `Path` and holds it exclusively until its context ends ([clickhouse.go](clickhouse.go), [spool.go](spool.go)).
- The span schema materializes minute counts and p95 merge states for coordinator request latency ([schema.sql](schema.sql)).
- The span schema expires Go profile readings after 14 days.

## Verification

Run from `go/`:

```sh
go test ./obs
```

`FLEET_TEST_CLICKHOUSE_URL` with the URL of a server that has an empty database also runs the case `the installed version`: repeats by token and the exception codes of bad rows.
