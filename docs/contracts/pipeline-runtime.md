# Pipeline runtime

Pipeline lineage, history and response bounds, activation, persistence, and reruns. These rules extend the [Fleet contract](../../fleet.md).

## Invocation and history

- Agent-started pipelines retain the calling execution as lineage and record whose grants authorized the call as initiating actor, even when dispatch uses another person's subscription.
- An agent step may name a project `role`. Fleet resolves it from the run’s project snapshot and uses the step’s `profile` if the role has no mapping. An explicit profile override takes precedence.
- Steps using the `reviewer` role run in detached read-only checkouts.
- An agent step can return a review in its final reply. Fleet validates and retains the review outputs for downstream steps, so the reviewer can work with read-only tools.
- New project runs of the built-in `coding-task-reviewed` pipeline use [Auto reviewer placement](../designs/fleet-conversations.md#fleet-review-placement) for the detached review step. The `reviewer` override selects `auto`, `claude` or `codex` independently of the worker's profile and account. Before starting implementation, preflight checks the reviewer profile, initiating actor's project and connection grants, and managed subscription and checkout eligibility. A busy reviewer leaves the same run waiting and eligible for placement wakeups. A configuration mismatch blocks the run and records one project-scoped Problem routed by duty. Dispatch and handoff recheck authority. Fleet stores the report on the selected native reviewer execution with its harness, profile and pipeline task provenance. An exact-candidate review supplies `example.reviewHeadSha` and the candidate evidence. Publishing and recovery verify the completed native review, passing verdict, and exact head for evidence from that execution.
- Agent profile connection aliases resolve against the initiating actor's project grants before reservation and handoff. An agent step uses any granted GitLab API connections. A project without that provider can still use its own repository connection. A refused step records the reason.
- Pipeline history returns oldest-first pages. Request 1–100 runs (default 25) and pass the returned `nextCursor` to continue. A page may end early to keep the MCP reply below 16 MiB.
  `pipeline_run` answers the short form: state, method, time, the canonical result with the result step's output, and `outcome`: why the method ran, what it cost (paid money apart from subscription weight; `costAtLeast` when a part has no price or is not counted yet) and the result files with id, name, type and size. `pipeline_get` adds the plan and every step to the same `outcome`. An output above 64 KiB is replaced by the reference of its stored artifact in every reply.
  Oversized history entries and `pipeline_run` replies carry `truncated: true`, run identity, state, a plan summary and the canonical result artifact reference when available. Read the full stored run through the HTTP `pipeline_get` operation.
- `pipeline_get` takes exactly one selector. Use `runId` as before, or use the exact `projectId` and original `requestId` from `pipeline_run` to recover a lost response. The native project tool supplies its bound project. Request IDs are compared verbatim. Recovery resolves only a committed `pipeline_run` of the initiating person or app under the current project and caller grants. An ambiguous match fails without returning a run. The resolved run follows the same visibility, result, cost and response rules as a read by run ID.
- Recovery creates no run, job, reservation or charge and changes no pipeline or task state. A missing lookup can mean the submission is still in flight. It gives no permission to submit again. Cost appears only as evidenced by the existing run outcome, which may omit cost or give a lower bound. The lookup does not settle cost.

## Activation and persistence

- Conditional activation: ordered static v2 and conditional v3 definitions use one plan runtime. V3 conditions compare one earlier verified Boolean or finite enum result; invalid or unavailable evidence blocks progression. A declared step has an activation entry; an execution exists only after selection.
  Nonselection creates no call, output, duration or cost. V3 binds one last unconditional script finalizer result and verified input lineage.
- Pipeline persistence uses one current plan format; unsupported old run formats require a clean start rather than a compatibility runner or inferred backfill. Selection, cancellation and handoff retain a durable identity and current authority. An unconfirmed external effect never authorizes automatic replay or method substitution.
- The run execution document retains the run's metadata and open fields. Lifecycle columns, the plan and selected step records keep their existing storage. Encode only the document fields for the run write and reuse its bytes for the existing-row update.
- [Agent read retries](../../go/executor/README.md#invariants).

## Step execution and reruns

Independent steps run concurrently within resource limits. A failed step blocks its dependants; others finish before the run fails. Reruns use current definitions and repeat failed or changed steps and affected dependants. Reuse requires unchanged inputs, definitions and effective configuration, including instructions and skills; operators may force a full rerun.

A script step that has not started keeps Fleet's reason as its wait while passes retry. A refusal that a retry cannot change (stored data that does not encode or decode, or a refused request) fails the step with `step:start`.

Runs retain their caller and result route under [orchestration](../orchestration.md); the caller need not remain active. Recovery follows permissions and project rules; needed decisions become questions. Definitions may express branches and bounded review/rework loops. Laboratory and project runs use one run mechanism.

A definition declares run parameters, transitions and review iteration limits; each step names its executor, inputs, outputs, environment requirements and instruction path where applicable. Executors may be agents, tools, programs or pipelines. Operational retry policies, timeouts and credentials remain in project rules, resources and connections.
