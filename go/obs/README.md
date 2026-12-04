# Observability

## Overview

`obs` builds trace spans, propagates W3C trace context, instruments HTTP handlers and transports, and can batch spans to ClickHouse.

## Interface

- `Start`, `StartAt`, `From`, `WithRun`, `RunOf`, `WithRemote`, and `Traceparent` create and propagate execution context.
- `Span.Set`, `Fail`, and `End` record attributes, error class, timing, and completion.
- `Handler` and `Transport` wrap HTTP server and client paths. `Recorder` captures response status and access-refusal state; `MarkRefused` marks an access refusal.
- `SetFailHook` receives a recovered panic of `Handler` or `Pass` (before it is re-raised) and a failed `Pass`, with the span name; `errtrack` sets it.
- `ClickHouse` migrates, inserts, queries and runs row-less statements (`Exec`, the purge's lightweight `DELETE`) over HTTP. `Writer` buffers spans and flushes in `Run`. `Loss` reads the process-local drop counts and latest loss metadata. `Dropped` includes discards with no store. `PayloadStorageWrites` copies bounded, process-local timestamps for the coordinator's payload-storage roots.

## Invariants

- Trace IDs and span IDs are fixed-width lowercase hexadecimal values; invalid traceparent input is not propagated ([obs.go](obs.go)).
- A span ends once. `Valid` identifies complete spans, while `Classify` gives stable error classes ([obs.go](obs.go)).
- The ClickHouse writer batches asynchronously; full or failed batches increase the dropped counter instead of blocking the caller ([clickhouse.go](clickhouse.go)).

## Side effects

- `SetSink` invokes a process-wide span sink when spans end; `SetFailHook` a process-wide failure hook ([obs.go](obs.go)).
- HTTP wrappers add trace headers and record response results ([obs.go](obs.go)).
- `ClickHouse` sends HTTP migrations, inserts, queries and deletes; `Writer.Run` flushes buffered spans until its context ends ([clickhouse.go](clickhouse.go)).
- The span schema materializes minute counts and p95 merge states for coordinator request latency ([schema.sql](schema.sql)).

## Verification

Run from `go/`:

```sh
go test ./obs
```
