# Production harness contract

This is the adapter boundary under [Fleet's agent execution contract](../../fleet.md#agent-execution). Claude Code, Codex and Antigravity are full production workers, each using its own authorized subscription. The [runtime boundary](../runtime-integration.md) and [shared execution contract](../execution-contract.md) govern the surrounding Fleet operations.

## Required capabilities

| Capability | What Fleet supplies and observes |
| --- | --- |
| Start | Apply the resolved system instructions in a native system or developer instruction channel, separate from the task input. Apply the selected model and settings, authorized account and working area, and only the effective native and MCP tool grants. Report preparation, confirmed start and the reusable native session identity when established. Report unsupported requirements or failed preparation explicitly. |
| Continue | Apply the next input and resolved instructions to the same native session using its retained identity and compatible launch context. Preserve conversation history and distinguish a rejected resume, a confirmed turn and an unconfirmed outcome. |
| Stop | Request interruption of the owned run, preserve work and retained evidence, and report confirmed termination or unknown outcome. A request or acknowledgement alone does not prove closure. |
| Report usage and limits | Normalize provider-reported per-turn or cumulative usage with its basis, and account-scoped limit readings with source, period and freshness when available. Retain native diagnostics separately. Missing, stale or unsupported readings are unknown with a reason. Usage alone does not establish total cost or available quota. |
| Report typed failure | Identify the stage and a stable machine-readable reason, including native process spawn (`fork/exec`) and account binding failures, with the same meaning for all three harnesses. Keep native diagnostics and distinguish confirmed failure from unconfirmed effects so Fleet can act without parsing provider prose or replaying an uncertain operation. |

Fleet owns placement, grants, task state, retry decisions and retained evidence. Native tool and permission translation stays with the adapter, within the effective grants. Supported extensions such as native fork, attachments or in-turn steering retain their own capability and evidence.

[Work allocation](../work-allocation.md#model-classes) fixes the harness and model at first start. A continuation uses the compatible native identity. A move that cannot use that identity follows [continuation and handoff](../execution-continuity.md#continuation-and-handoff), preserving the task, working materials, prior results and unresolved effects. An explicit move to another harness hands off retained context into a fresh native session. The Codex recovery path for a rejected or unestablished thread still follows its [existing recovery contract](../execution-continuity.md#codex-recovery). The current coordinator can also recover a remembered target identity during an explicit transition. That compatibility path remains in place until the owner reviews the inventory and approves the follow-up.

### Antigravity sandbox write

The 2026-12-09 owner decision and brief amendment for T-FLT-762 require measured proof before Fleet advertises Antigravity sandbox write access. The [executor readiness contract](../contracts/execution-and-dispatch.md#readiness-and-placement) defines the proof. This change leaves the following capability declarations in place:

- Codex and Claude review depend on CLI version and lookup, plus Claude placement configuration.
- The protocol feature list and review capability marker come from executor support declarations. Node, pnpm and Podman use executable lookup. FFmpeg uses its reported version.
- Fleet's remote publishing source depends on a repository grant and Git lookup. The publisher and forge capabilities check login, then infer repository scope from configured grants or repository entries.
- The browser capability uses the installed runtime and production observation or a readable binding file.

## Adapter source check

The checks below describe paths in the executor, with the revision and production observations retained in the phase PR. They establish source coverage. Native acceptance, tool discovery and complete provider accounting require their own observations.

| Capability | Claude Code | Codex | Antigravity |
| --- | --- | --- | --- |
| Start | Stream JSON and a private `--system-prompt-file`, with native tool selection and strict MCP configuration. [Launch](../../go/executor/harness_command.go), [worker](../../go/executor/worker.go). | App-server thread and turn protocol with `developerInstructions`, tool config and sandbox policy. [Protocol](../../go/executor/harness_codex.go), [launch](../../go/executor/harness_command.go). | ACP `session/new` wires MCP and selects model/mode. Instructions are prefixed to the **user-role** prompt. A separate system/developer channel remains a gap. [Protocol](../../go/executor/harness_acp.go). |
| Continue | `--resume` with the validated identity, account binding and fresh prompt file. [Launch](../../go/executor/harness_command.go), [worker](../../go/executor/worker.go). | `thread/resume` and acknowledged instruction delivery. The reusable identity is reported after acceptance. [Protocol](../../go/executor/harness_codex.go). | `session/resume` or `session/load` when advertised, with an identity match check and explicit refusal when unsupported. [Protocol](../../go/executor/harness_acp.go). |
| Stop | Shared executor ownership, stop and closure settlement. | Shared executor ownership, stop and closure settlement. | Shared executor ownership, stop and closure settlement. ACP's provider stop reason is a separate turn observation. |
| Usage and limits | Result usage and rate-limit events, plus an account limits probe. [Projection](../../go/executor/harness_blocks.go), [limits](../../go/executor/accounts.go). | Token-usage updates and rate-limit notifications or reads, plus an account limits probe. [Protocol](../../go/executor/harness_codex.go), [limits](../../go/executor/accounts.go). | ACP usage when returned and a separate native quota probe. [Protocol](../../go/executor/harness_acp.go), [limits](../../go/executor/accounts.go). |
| Typed failure | Common preparation/process outcomes and native result diagnostics. Stable spawn and binding codes are incomplete. | Common outcomes and specific pre-turn rejection flags. Stable spawn and binding codes are incomplete. | Common outcomes and ACP errors or stop reasons. Stable spawn and binding codes are incomplete. |

A missing transcript is a refused resume for Claude Code, Codex and Antigravity: the run fails once, the session forgets the native id, and the next run starts fresh with a hand-over of the recent turns (a task's run is replaced by Fleet itself). Antigravity answers `session/resume` of a missing and of an unreadable conversation alike, so the executor then asks `session/load`; only its "Session not found" forgets the id. A native fork from a missing transcript still fails.

The shared [launch and stop handler](../../go/executor/executor_launch.go) and [process settlement](../../go/executor/executor_process.go) distinguish requests, closure and unknown effects. The opt-in [native spawn observation](../../go/executor/native_spawn.go) preserves typed `E2BIG` and covers only the reported launch boundary. Several preparation failures still carry a free-text reason.

Not built: complete shared failure codes and Antigravity system-role instruction delivery. This contract leaves the current adapter behavior and continuity paths in place.
