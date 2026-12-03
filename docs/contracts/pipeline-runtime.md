# Pipeline runtime

Pipeline lineage, history and response bounds, activation, persistence, and reruns. These rules extend the [Fleet contract](../../fleet.md).

## Invocation and history

- Agent-started pipelines retain the calling execution as lineage and record whose grants authorized the call as initiating actor, even when dispatch uses another person's subscription.
- An agent step may name a project `role`. Fleet resolves it from the run’s project snapshot and uses the step’s `profile` if the role has no mapping. An explicit profile override takes precedence.
- The `coding-task-reviewed` review step uses the project’s `reviewer` role with `codex-reviewer` as its fallback. Steps using this role run in detached read-only checkouts. Standard Fleet Review retains its [Auto placement](../designs/fleet-conversations.md#fleet-review-placement).
- An agent step can return a review in its final reply. Fleet validates and retains the review outputs for downstream steps, so the reviewer can work with read-only tools.
- Pipeline history returns oldest-first pages. Request 1–100 runs (default 25) and pass the returned `nextCursor` to continue. A page may end early to keep the MCP reply below 16 MiB.
  Oversized history entries and `pipeline_run` replies carry `truncated: true`, run identity, state, a plan summary and the canonical result artifact reference when available. Read the full stored run through the HTTP `pipeline_get` operation.

## Activation and persistence

- Conditional activation: ordered static v2 and conditional v3 definitions use one plan runtime. V3 conditions compare one earlier verified Boolean or finite enum result; invalid or unavailable evidence blocks progression. A declared step has an activation entry; an execution exists only after selection.
  Nonselection creates no call, output, duration or cost. V3 binds one last unconditional script finalizer result and verified input lineage.
- Pipeline persistence uses one current plan format; unsupported old run formats require a clean start rather than a compatibility runner or inferred backfill. Selection, cancellation and handoff retain a durable identity and current authority. An unconfirmed external effect never authorizes automatic replay or method substitution.
- [Agent read retries](../../go/executor/README.md#invariants).

## Step execution and reruns

Independent steps run concurrently within resource limits. A failed step blocks its dependants; others finish before the run fails. Reruns use current definitions and repeat failed or changed steps and affected dependants. Reuse requires unchanged inputs, definitions and effective configuration, including instructions and skills; operators may force a full rerun.

Runs retain their caller and result route under [orchestration](../orchestration.md); the caller need not remain active. Recovery follows permissions and project rules; needed decisions become questions. Definitions may express branches and bounded review/rework loops. Laboratory and project runs use one run mechanism.

An explicitly requested [Lab local-suffix retry](../designs/fleet-lab.md#local-suffix-retry) creates a new attempt from a confirmed unchanged prefix under ordinary project grants; the unknown original remains history.

A definition declares run parameters, transitions and review iteration limits; each step names its executor, inputs, outputs, environment requirements and instruction path where applicable. Executors may be agents, tools, programs or pipelines. Operational retry policies, timeouts and credentials remain in project rules, resources and connections.
