# External agents

Single canonical Fleet standard for external AI agents (a person's own Codex, Claude Code, Antigravity or future client) working across all Fleet projects. These rules extend the [Fleet contract](../../fleet.md) and apply to every project.

Implementation and deployment evidence establishes what has shipped. Requirements not yet implemented are marked `Not built:` inline.

## 1. Scope and ownership boundary

- **Fleet owns the product standard and runtime:** client matrix, Hub MCP endpoint (`/mcp`), local MCP connector (`fleet-executor mcp connection`), gateway routing, authorization, attribution, telemetry, self-diagnosis, client lifecycle, `System → Access` visibility, and release qualification.
- **Tight owns infrastructure:** DNS, Cloudflare Access bypass/policies, Caddy reverse-proxy routes, host systemd/launchd plumbing, and host release mechanics (see [required infrastructure](../designs/fleet-people-access.md#required-infrastructure-tight-repo-owner-applied)). [Tight `hosts.md` (H14, 2026-12-10)](https://gitlab.ufobe.com/gradus/tight/-/blob/main/hosts.md) governs zero-interruption service updates and is extended below to external-agent calls in open chats; Fleet links to Tight without modifying the Tight repository.
- **Hard boundaries:** external-agent work never expands a person's permissions, never silently switches identity, and never modifies a person's non-Fleet profile entries.

Detailed subsystem mechanics remain in their owning specs: [Agent access hub](../designs/fleet-people-access.md#agent-access-hub-outside-agents), [Local agents](../designs/fleet-connections.md#13-local-agents), [Project resource access](../designs/fleet-project-access.md#outside-agent-youtrack-access), [Self-update](../designs/fleet-self-update.md), and [Host cleanup](../designs/fleet-host-cleanup.md#4-mcp-connection-lifetime).

## 2. Continuity under updates (Tight H14)

Long-lived external-agent chats across all projects continue working across Fleet updates without restarting the chat, manual intervention, or re-authenticating.

- **Per-call version pinning ([Tight `hosts.md` H14](https://gitlab.ufobe.com/gradus/tight/-/blob/main/hosts.md) extended to open chats):** the serving version is pinned per call, not per chat and not by break-and-reconnect. Inside one open chat, a long-running call A started on V1 completes on V1 while V2 prepares and activates; the next call B after switchover is served by ready V2.
- **Candidate failure and rollback:** an unhealthy candidate or rollback preserves active calls with zero lost results and zero duplicate side effects.
- **Four boundaries verified separately:**
  1. **Already-open client processes:** existing Codex, Claude Code and Antigravity sessions stay usable across release rotations without reload or re-login.
  2. **Local MCP connector (`fleet-executor mcp connection`):** shipped behavior keeps a local agent's server alive across release rotations until stdin EOF or parent exit, while new sessions start from `~/releases/current/fleet-executor`. Each new call of an open chat is served by the current ready release, a running call finishes on the release it started with, and an unready candidate leaves calls on the release that started the chat's server ([`mcp connection` lifetime](../designs/fleet-host-cleanup.md#4-mcp-connection-lifetime)). A server process started before this behaviour does not move until its chat starts a new one.
  3. **Fleet Hub (`/mcp`):** shipped behavior provides OAuth 2.1 access tokens (1 h), rotating refresh tokens (30 d) with a 2-minute lost-answer overlap, call IDs for `sql_execute`, `site_call` and `connection_call`, and refusal of an identical `connection_call` while the first runs in the same process. An `Mcp-Session-Id` proves itself (a nonce and its HMAC with the agent connection, keyed by the coordinator's browser secret), so an open session survives a coordinator restart, a switch and a rollback between releases that have this form, and no session count resets another connection's. Sessions opened on an older release get `404` once and the client must initialize again. A deleted session is refused until the next restart. An accepted call ends on the old process if it finishes within the drain grace (30 s) and HTTP shutdown (20 s). Until the drain seals, the old process also serves later calls; then `/mcp` answers 503 until it stops listening, after which calls queue on `fleet.socket` for the ready process. `Not built:` overlapping V1/V2 processes, so a call that outlives shutdown is cut and its reply lost (never replayed).
  4. **Fleet Gateway (`/v1/call/<connection>/<tool>`):** shipped behavior uses socket activation, live snapshot adoption without restart and, after a release is healthy, a [handoff](../designs/fleet-self-update.md#33-restarts): a ready second gateway takes new calls while accepted calls finish on the old one (up to 10 minutes); uncertain non-idempotent calls return `unknown` and are never replayed. A stop without a second gateway still drains 35 s. A call that reaches the gateway through the coordinator (Hub) still depends on the coordinator's restart. The [continuity release check](#86-continuity-release-check) runs these paths on every release. `Not built:` qualification with real external-agent clients (`QUALIFY`).

## 3. Routes and entry points

- **Fleet Hub (`/mcp`, OAuth 2.1) is the primary entry point** for external agents across all projects. Credentials stay on PDS18 and every call is authorized against live grants.
- **Local connectors (`fleet-executor mcp connection <name>`)** serve only operations that require local host execution or local file transfer (for example uploading a local file via YouTrack `attachment_add`, or accessing connections when Hub does not expose a local-file path). They leave out the [paid providers](../designs/fleet-connections.md#13-local-agents), which are called on the Hub alone.
- **Route transparency:** Hub `my_access` answers `routes`, computed live: for each project the Hub serves to the person, `hub` with the person's role; for a YouTrack write grant, `attachment_add` as `local` with the person's local connectors that hold `youtrack` now, or `none` when there is none. A project closed to external agents has no route, and no local connector is suggested for it. `Not built:` the local connector's own replies do not state the route.
- **No silent escalation or duplicate writes:** switching or falling back between routes never expands permissions, never changes the acting person, and never replays a non-idempotent write.
- **Web-to-MCP parity (FLT-109):** the Hub offers fixed lists of operations (`agentHubToolsList`), never all that the site can do. Operations marked `agent: no` and those in `closedToAgents` stay human-only. `TestAuthority` compares the served list with the closed one. Every other operation that is missing on the Hub is not decided yet. `task_live_check_attach` stays off the Hub: an outside session could attach its own evidence for its own work. `execution_events` stays off because it has no page: `thread_entries` pages the same conversation.
  - **Rights and access of people** stay protected by [the closed operations rule](persistent-bots.md#closed-to-every-agent). The owner's authenticated Hub connection can use [`access_grant_people`](../designs/fleet-project-access.md#change-an-existing-grant-audience-through-the-hub) for direct assignments of existing service identities. Human assignments, groups, and `people_update`, `access_grant_revoke`, `connections_set_access`, `project_initial_access_revoke` and `service_grant_maintain` stay closed. The site login `site-agents` is a service identity with full access in its own right ([rights](../designs/fleet-people-access.md#agent-access-to-the-web-app)).
  - **People:** `people_list` is offered only to the owner's own agent. It answers name, email, roles and direct grants, and leaves out a grant of a project that is closed to external agents. The management view (`manage`) is refused.
  - **Design cards:** `task_get` and `questions_list` show the [same selection eligibility](../design-system/README.md#unsealed-owner-selection) under the connected person’s current authority.
  - **Grant test:** `access_grant_check` tests a ready grant that the person may use, in one project. It gives no right: `provision` and a grant that is not ready are refused, because both give rights again. Read the result with `access_grants`.
  - **Host report:** `host_diagnose` and `host_diagnosis` stay off the Hub. The report carries the host's log as free text and names the work of every project on that host, also of a project closed to external agents.
  - **Methods:** `catalogue` lists the methods of the named project with their cards and names no other project. `pipeline_get` checks a run of that project and gives the short answer of `pipeline_run`: state, method and why, time, cost, result and file handles; of a result over 64 KiB only the error stays and `truncated` says so. `artifact_get` fetches a file. `pipeline_run` starts a method that the person may run in that project and answers the started run at once: submit, then check. A revoked connection starts nothing; a started run finishes. The run stands under the record of the call and shows the session's [signature](signature.md). `taskId` names a task of that project that the result is for: the task gets the result files and counts the cost once. The task stands on the record of the call, so the run is no work of the task and neither starts, pauses nor settles it; a paused or closed task still accepts a picture. Deleting the task also deletes the picture that was made for it.
  - **Lab and pipelines:** the Hub offers no `lab_*` operation and no other `pipeline_*` operation, so a Hub session cannot start, read or stop an experiment with them. On the site an experiment takes the architect role (`lab_experiment_create`, `lab_experiment_action` with `launch`, `stop` or `resume`, `lab_experiment_get`), a pipeline access to its project (`pipeline_run_create`, `pipeline_get`, `pipeline_history`). Fleet itself pauses or stops an experiment at its [budget](../designs/fleet-lab.md#budgets).
  - **Fleet's own Problems** have no project. For a person with full access `problems_list`, `problem_get` and `problem_history` read them under project `fleet`, marked `fleetOwn`; `problem_update` and `problem_recover` act on them there. Everybody else gets the same "Not found" as for an unknown code. When the answer names a project that is closed to external agents (its id, name or repository), the Hub gives only code, class, state and times, and says that the details are on the site.
  - **Wrong project:** a Hub call that names a Problem or a task under another project than its own answers 404 and names the right project, when the person may read that project on the Hub now. For every other record the answer is the same as for an unknown one, so it does not show that the record exists. `taskId` takes the task's id or its code (`T-FLT-42`). A refused `pipeline_run` names no other project, because the run would charge it.
  - **Live-check evidence:** a Hub session asks Fleet's own verifier for a telemetry or Problem read check with [`task_delivery_check_request`](task-lifecycle.md#requested-check). What it saw itself counts nowhere. With full access it can write that into the `note` of the task's open Problem (`problem_update`), which HAL0 and the coordinator read. Without full access the Hub has no operation that hands evidence to Ops or a PM.
  - **Site check and private scene:** `session_start` on the Hub starts one kind of session: a task-linked, read-only check of the installed site (`fleet`/`web`). A private scene is a [designer session](managed-browser.md) without the site's sign-in, started on the site with the `design` preset. The Hub starts none and takes no attachment for one.
  - **Empty tool list:** the Hub does not look at the working copy, and its `tools/list` is never empty: a person without a project still gets `my_access`, `hub_doctor` and `hub_repair`. An empty list comes from another server that the client starts.

### fdesign in external chats

The authenticated Hub advertises the shared [fdesign entry](../../config/skills/fdesign/SKILL.md) in `initialize.instructions`. For project work, `project_context {projectId, fdesign: true}` reads the full instructions and identity for that one project through the normal access checks. Tool discovery advertises the argument. Seeing its name alone gives no evidence that the client has read the instructions.

After a release, call the operation again for current content. If the chat lacks the argument in its tool catalog, use `hub_repair` and confirm the refreshed catalog. Reconnect the Fleet Hub or start a new chat when the client ignores catalog refresh. Reconnect to reread initialization instructions for a revision-only check. If the client does not expose those instructions, a revision-only check is unavailable in that client. Local connector-only and disconnected clients have no Fleet skill delivery. No client settings or local skills are rewritten.

#### Private preview replay

The `private-preview` method pilots [private preview replay](managed-browser.md#private-preview-replay) in project `fleet`. Use an external Codex session connected to the Fleet Hub with project write access and an existing Fleet task. Confirm that the session discovers `private_preview_upload` and the catalogue lists `private-preview`. Use the client's tools to read and encode the local package bytes outside model context. Hub receives the bytes through MCP and does not receive a local path.

1. Prepare one JSON file with `colorScheme` set to `dark` or `light` and a `scenes` array of three entries. Each entry contains a unique `name`, base64 `html`, its lowercase SHA-256 as `sha256`, and ordered `steps`. Each HTML document is standalone. Use `{"op":"viewport","size":"mobile"}` or `desktop`, `click` and `visible` with a CSS `selector`, `text` with a selector and exact string `value`, `attribute` with a selector, ARIA or data attribute `name` and exact string `value`, and `{"op":"png"}` to capture. End each recipe with a PNG. Include state checks before capturing and after interactions.
2. Save the package in the current workspace. Each decoded HTML document may be up to 4 MiB. The complete JSON, including base64 and recipes, may be up to 17 MiB. Compute the byte count and lowercase SHA-256 of the whole JSON file and call `private_preview_upload {projectId:"fleet",size,sha256}`. Keep the returned `uploadId` and `partBytes`.
3. In the same external session, call `private_preview_upload {projectId:"fleet",uploadId,offset,data}` for each part in ascending byte order, starting at offset 0. `data` is base64 for exactly `partBytes` decoded bytes, except for the last part, which carries the remaining bytes. An uncertain part reply can be read back with `private_preview_upload {projectId:"fleet",uploadId}` before resending. The final reply is the stored artifact. Check its `sha256` against the file before using its `id`.
4. Call `pipeline_run` with the same project, the existing task UUID as `taskId`, a stable `requestId`, `methodId: "private-preview"`, a short `query` label, and `inputs: [{"path":"preview.json","artifactId":"<stored artifact ID>"}]`. The input alias is fixed. Retry a submission with its original arguments and request ID. For the next revision, repeat the upload from the same external session with its new file and submit with a new request ID on the same task.
5. Follow each run with `pipeline_get`. On success, call `artifact_get` for `canonicalResult.artifact.artifactId` (the report) and the PNG originals in `outcome.files`. On failure, read the incomplete report and any completed frames from the task's artifacts. Match each report's input hash to its package and each frame hash to its stored original. Read the first run back again after the second submission to verify its original identity. A partial report only proves its completed stages.

## 4. Client, role and capability matrix

### 4.1 Supported clients

| Client | Primary route (Hub `/mcp`) | Local connector registration | Approval scoping | Known client limitations |
|---|---|---|---|---|
| **Codex** | Streamable HTTP `/mcp` with OAuth 2.1 PKCE S256 | `codex mcp add <name> --env ... -- ~/releases/current/fleet-executor mcp connection <name>` (`go/executor/local_agent.go`) | Per-tool `[mcp_servers.<name>.tools.<tool>] approval_mode = "approve"` appended to `~/.codex/config.toml` | CLI requires restart to refresh MCP tools; Codex App Server supports `config/mcpServer/reload` and `mcpServerStatus/list`. `codex mcp add` over an entry resets its whole table, so `local-agent` adds only a missing one and edits its command and gateway URL in place. |
| **Claude Code** | Streamable HTTP `/mcp` with OAuth 2.1 PKCE S256 | `claude mcp add-json -s user <name> ...` in `~/.claude.json` | User-scope MCP registration; differently named non-Fleet servers untouched | Claude Desktop chat has no CLI settings interface (`Not built:`). A per-project disablement (`disabledMcpServers`) is the person's and is not read or written; `doctor` does not report it. |
| **Antigravity** | Streamable HTTP `/mcp` with OAuth 2.1 PKCE S256 | Writes Fleet entries in `~/.gemini/config/mcp_config.json` and, when it exists, the older `~/.gemini/antigravity/mcp_config.json` (saves `.before-fleet` once each) | `permissions.allow` rule `mcp(<server>/*)` per Fleet server in `~/.gemini/antigravity-cli/settings.json`; other rules untouched | Headless mode refuses unapproved MCP tools; requires explicit `mcp(<server>/*)` allow rule. The CLI reads only `~/.gemini/config/mcp_config.json`. |

Shared limits across all clients:
- Local connectors require a registered Fleet host with `fleet-executor` installed (`Not built:` non-Fleet machines).
- Platforms: local connectors on macOS and Linux (WSL included). Windows has no `fleet-executor`, so it uses the Hub only. The Hub route is each client's own: add (`claude mcp add -s user --transport http <name> <url>`, `codex mcp add <name> --url <url>` then `codex mcp login <name>`, `agy mcp add <name> <url>`), remove (`claude mcp remove -s user <name>`, `codex mcp remove <name>`, `agy mcp remove <name>`), revoke (`agent_connection_disconnect`). Fleet never writes these entries. `Not built:` lifecycle qualification on Windows.
- Hub inline replies cap at 64 KiB (larger `connection_call` replies and `files_get` store a project artifact with a 15-minute `GET /mcp?file=<token>` link); `artifact_get` returns text inline up to 1 MiB, and any other file as such a link, with a second link to its stored thumbnail. Only a protected Fleet screenshot up to 1 MiB stays inline as base64, because its link needs the connection's bearer.
- Hub cannot read files on the caller's local machine (local uploads use the local connector).
- Hub enforces per-connection rate limits and at most 2 concurrent database calls per connection.

### 4.2 Roles

| Role | Hub access | Local connector access | Restrictions |
|---|---|---|---|
| **Owner** | All allowed projects (`outsideAgents` honored), owner-only ops on allowlist (`daily_summary_view`, owner question answers, `project_create`/`project_update`, `session_start` verification) | Personal token `<machine>-<harness>` covering `connAllowedFor` + visible project read grants, without the paid providers | Never receives secret values; `agent: no` ops remain browser-only. |
| **Full access / Architect** | All allowed projects, `project_create`/`project_update`, `project_readiness`, `access_grant_ask`, `session_start` verification (non-viewer), reads of person groups when authorized | Same as owner for allowed connections | Cannot answer owner-only decisions or secrets; cannot modify `integration` or `approvals`. The `site-agents` login cannot modify `approvals`, `integration.visualAcceptance` or `integration.visualConditions`. |
| **Project member** | Project-scoped reads, task lifecycle (created tasks start held), questions, and explicitly granted DB/YouTrack/Site/Server/Connection tools | Only when granted local-agent enrollment (`local_agent_connect` currently requires owner or full access) | Bounded strictly to granted projects; no cross-project data movement. |
| **Viewer** | Read-only Hub operations and read-only grants (`sql_query`, YouTrack `read`, Site `read`) | None | No writes, no `outsideConnections`, no `session_start`. |
| **Machine / Bot** | Not an external agent | Not an external agent | Uses Fleet per-run tokens or [machine service access](../designs/fleet-project-access.md#machine-service-access), never OAuth Hub sessions. |

### 4.3 Capabilities across domains

| Domain | Fleet Hub (`/mcp`) — Shipped | Local connector (`mcp connection`) — Shipped | Target / Gaps (`Not built:`) |
|---|---|---|---|
| **Fleet operations** | `my_access`, `project_list`, `project_detail`, `project_context`, `project_readiness`, `project_create`/`project_update` (full access), `tasks_list`, `task_get`, `task_create`/`update`/`release`/`hold`/`accept`/`reopen`/`request_acceptance`, `task_delivery_check`/`task_delivery_check_request`, [`task_represent_originals`](task-lifecycle.md) (independent project operator), `fplan_get`/`fplan_apply`, `sessions_list`, `session_get`, `executions_list`, `search`, `thread_search`, `thread_entries`, `artifact_list` (these four: rows of the one project only, never the person's own conversations outside projects or a request for a secret; 10 rows, at most 50; a reply over 64 KiB is refused with the advice to ask for less), `history_view`, `questions_list`/`question_ask` (`fplanRound`)/`question_answer`, `problems_list`/`problem_get`/`problem_update` (full access; takes a handed-up Problem and names the agent as its holder)/`problem_recover`/`problem_history`, `home_view`, `work_stalls_view`, `schedule_view`, `schedule_outside`, [`signals_read`/`signals_ack`](../designs/fleet-telemetry.md#subscriptions-and-replay), `balance_summary`, `delivery_status`, `publishing_status`, [`publishing_release_start`](project-publishing.md) (full access, project `fleet`), `daily_summary_view` (owner), `access_grants`, `access_grant_ask`, `access_grant_check` (test only), `people_list` (owner only), `artifact_get`, `catalogue`, `pipeline_run`, `pipeline_get`, person-group ops, `person_settings_get`/`person_settings_set` (owner only, and only the owner's own GitHub login: another person's agent, every other field and another person's settings are refused, and the reply holds nothing but the login), `agent_preference_get`/`set` | None (gateway connections only) | Close remaining FLT-109 web-to-MCP parity items with explicit authority & audit classification. |
| **YouTrack** | Scoped `youtrack_*` tools (`read`, `comment`, `write`) under named project grants; immutable project ID verification; comments and new issues end with the [signature](signature.md#where-it-stands); no issue moves or local uploads | `youtrack` connection via personal token (includes `attachment_add` and `attachment_get` with file guards) | Route-reason disclosure when choosing Hub vs. local connector. |
| **Forge (GitHub / GitLab)** | Exposed via `outsideConnections` (`connection_tools`, `connection_call`) within person's access; never personal `gh`/`glab` CLI logins | Granted `github` / `gradus-gitlab` connections via personal token | Managed publishing (`project-publishing`) stays in Fleet runs, not external agents. |
| **Browser & Sites** | `site_call` for granted `project-http` admin catalogs; `session_start` (full access, non-viewer) launches task-linked managed verification on `fleet`/`web` | Standalone site-pass scripts on owner-held hosts (`fleet-executor site-pass`) | External agents do not receive `project-browser` directly. |
| **Database** | `sql_schema`, `sql_query` (read grants); `sql_execute` (PostgreSQL write grants naming person/group, deny list + `fleet.actor`) | Read-only grants (`fleet-postgres`, project read grants) via personal token; write grants excluded from personal tokens | Unchanged: write grants stay Hub-only. |
| **Telemetry** | `telemetry_query`, `telemetry_trace` (without `executionId`), `analytics_live_indices`, `analytics_work_report`; every Hub call writes a coordinator `tool_run` (`go/coordinator/agent_hub_mcp.go:912`) with person, `agentConnectionId`, `mcpSessionId` and `clientClaim`, and shares a gateway spool record only when the call reaches `fleet-gateway` (coordinator-only reads such as `my_access` produce no gateway spool line) | Gateway spool `tool_run` with `data.tokenName` and `directed_by` | Per-chat call-version and route telemetry for H14 continuity verification. |
| **Server commands & Files** | `server_state`, `server_logs`, `server_timers`, `server_host`, `server_restart`, `server_release` under ready server grants; `files_list`/`files_get` via `outsideConnections` when audience covers whole project | Read-only `files` grants via personal token | Unchanged. |
| **Diagnostics & Repair** | `my_access`, `access_grants`, `problems_list`, `problem_get`, `delivery_status` | `local-agent doctor` and `repair` (four layers per connection); `local_agents` reports token state, last success/failure, and drift | `Not built:` per-chat evidence for local connector calls. |

Hub task placement uses the same [required task placement](execution-and-dispatch.md#required-task-placement) fields as Fleet. The following examples use a Fleet coding project and existing Fleet identifiers. Use `hosts_list` in Fleet for host IDs and `project_detail` for the project roles. Check the mapped profile or model class for its exact candidates.

```json
{"title":"Check the build notes","projectId":"fleet","held":true,"completionRequirements":{"visualImpact":"nonvisual"},"placement":{"harness":"claude"}}
```

Send this to `task_create`. Other valid `placement` objects for the same request include `{"hostId":"pds18-native"}`, `{"model":"gpt-6.2-sol"}` and `{"hostId":"pds18-native","harness":"codex","model":"gpt-6.2-sol"}`. Availability still depends on the project's eligible routes.

On a held task, send `task_update` with `{"projectId":"fleet","taskId":"<id from task_create>","placement":{"hostId":"pds18-native"}}` to change only the host. An empty string clears a selector. Send `task_release` with the project and task IDs to enqueue the work.

After installation, read `https://fleet.ufobe.com/api/health` for the coordinator revision and reconnect to Hub to read the current tool schemas. Use `task_get` with the project and an existing task's ID to read `placement`, `waitReason` and the execution's host, harness and model. The Hub's `tasks_list` also includes the request and queue wait.

## 5. Authority, attribution and safety rules

- **Live evaluation:** allowed projects, grants, `outsideAgents` (default `false` for `data: "personal"`, `true` otherwise), `outsideConnections` (default `[]`), grant expiry, and role are computed on every `tools/list` and `tools/call`.
- **Credential isolation:** provider keys, DB passwords, SSH keys and site credentials stay on PDS18. OAuth bearer tokens are rejected on `/api/*`. Personal gateway tokens live in `0600` files under `~/.config/fleet/tokens/`, never in harness configs or model context.
- **Task value:** an external agent judges work by the same [method as PM and HAL0](../designs/fleet-pm-agent.md#9b-task-value), which the Hub returns as `project_list` `taskValueGuide`. It changes nothing the person and the tool list do not allow. `Not built:` a local connector does not carry it.
- **Attribution:** every call records the authenticated Fleet person (`directed_by`, `fleet.actor`, YouTrack signature, `X-Fleet-Actor`) and outside-agent provenance (`agentConnectionId`, `mcpSessionId`, `clientClaim` or `tokenName`). A change made through the Hub is audited as the session, `agent-connection:<connection>/<session number>`, on behalf of the person. A session and its subagents are one actor. A session may state its title with `my_access {sessionTitle}` (only the main session, [signature rule 7](signature.md#rules)), and a program may name the calling subagent in the call's `_meta` as `fleet/subagent`. Fleet stores both as stated, shows them in History and Live, trusts neither, and refuses nothing when they are missing. The name decides no right: authority reads the person.
- **Idempotency:** non-idempotent writes (`sql_execute`, `site_call` writes, `youtrack_*` writes, `connection_call` writes) are never retried automatically; lost replies return `unknown` with the `callId` and verification step.
- **Delivery checks:** an external agent continues an unfinished telemetry or Problem read check only with [`task_delivery_check` and `task_delivery_check_request`](task-lifecycle.md#requested-check): read, request with the returned `checkKey`, then read again. It never starts a second one, writes a result itself or accepts the task to get past a missing one.
- **Revocation timing:** Hub `/mcp` enforces `agent_connection_disconnect`, `agent_connections_revoke_person`, `access_grant_revoke`, and `people_update` live at call time, so subsequent Hub calls are denied immediately while in-flight calls can finish. For gateway-backed personal tokens (`local_agent_disconnect` / `connections_token_revoke`), the coordinator stores the revocation and schedules coalesced snapshot publication after commit (`go/coordinator/connection_tokens.go:102,112`; `go/coordinator/connection_gateway.go:297`); until `fleet-gateway` adopts the new snapshot, it can still authenticate the token from its retained snapshot (`go/gateway/snapshot.go:325`). Confirmed denial of local-connector calls requires observing gateway snapshot adoption past the revocation.

## 6. Diagnostics, self-repair and `System → Access`

### 6.1 Four diagnostic layers

Diagnostics always separate four distinct facts and never let a pass on one hide a failure on another:

1. **Assignment (grant):** roster membership, project access, `outsideAgents`/`outsideConnections`, grant state and expiry.
2. **Configuration:** client MCP entry, local token file, approval rules, OAuth registration/token state.
3. **Available operations:** what `tools/list` or gateway snapshot currently offers to this identity.
4. **Real call:** the observed result of an actual tool invocation.

### 6.2 Per-chat failure isolation and self-repair

- **Per-chat isolation:** a chat is its Hub `Mcp-Session-Id`. A failed Hub call stays open until the same tool succeeds in the same session; a success in another chat or a fresh connection does not close it. Fleet cannot see a call that never reached it, or which chat used a local connector: both read `unknown`. A call refused by the Hub's own rate limit is not recorded either: `hub_doctor` tells the chat how to know it by its answer.
- **`hub_doctor {chatTools?, failedTools?}`:** reports, for the calling session only, the handler version and the four layers. The agent passes the tool names its chat has and those that failed there. Every finding names its cause, owner and next step: a tool the Hub offers and the chat lacks (stale catalog), a tool the chat has and the Hub no longer offers (grant or release), a failed call without a later success in this session, a reply with an unknown outcome (verify the effect by a read before any repeat), and a failed tool that Fleet has no record of. It reads the connection's newest 200 Hub calls of the last 24 hours; an older failure is not listed. It runs no provider call, spends nothing and changes nothing.
- **`hub_repair`:** the same report, and on the same reply a `notifications/tools/list_changed`. That is the whole Hub repair: it grants nothing and replays no call. It is confirmed only by a later `hub_doctor` from the same chat with that chat's tools. A local connector is repaired on its machine with `local-agent repair`. A missing grant, credential or policy decision is named with its owner; the agent asks it with `question_ask` or `access_grant_ask`.
- **Catalog refresh:** `initialize` declares `tools.listChanged`. The Hub has no server stream, so the notification travels on a `tools/call` reply as `text/event-stream`, when the request accepts it: once for a session whose catalog this process has not served (every open chat after a release), and on `hub_repair`. A client that ignores it keeps its old catalog, and `hub_doctor` says so. After an upgrade that adds `task_represent_originals`, run `hub_repair` and refresh `tools/list`. Reconnect the Hub or open a new chat if the client still shows the old list. A refresh grants no access and submits no offer.
- **System Access data:** `agent_connections_list` with `includeRecentCalls` answers each connection's `openFailures` (session, tool, time, outcome) by the same rule, over its last 200 calls.

### 6.3 `System → Access` visibility

- **Shipped:** `System → Access` shows a `Local agents` group (`local_agents`: per machine/harness state, connection count, drift, last success/failure, Refresh and Disconnect) and `agent_connections_list` / `my_access` expose Hub connections and grants.
- **External agents:** `System → Access` shows each live agent connection through the Hub or a local connector (`agent_connections_list` with `includeTools`): person, client, machine (for a Hub connection, its label when the person typed one, else the name a session of it stated last with `my_access {machine}`, marked as stated, else not reported; it holds for the whole connection, which many sessions share, carries no date and does not expire, so it can be out of date; Fleet compares and decides nothing by it), route, and each tool's state with check source and time, cause, responsible party and recovery.
  - **Every tool.** A tool the connection may use now and has no recorded call reads unverified: for a Hub connection the person's `tools/list` and the provider tools behind `connection_call`, for a local connector the gateway tools of its token's connections.
  - **Hub facts** are the calls of the last 24 hours and, however old, each chat's newest call of a tool that did not succeed. A chat is its `Mcp-Session-Id`, and a failure stays until the same tool succeeds in that chat ([§6.2](#62-per-chat-failure-isolation-and-self-repair)). A failed read reads unknown. A failure without a stored decision takes its reason from the stored status; a 404 reads "not found, or you may not see it" in both cases. The call of a refused Fleet operation (`errorCode` `tool-error`) also stores `refusal`: the error's own code, or the file, line and function that refused. It holds neither the message nor an argument.
  - **Local facts.** A local connector keeps the last success of each connection, every unresolved failure by tool and no chat: a failure closes only by a later success of the same tool. A failure overwritten before this record was kept cannot be restored. Local connectors show only to the owner or full access.
  - **Chat.** The chat button shows that chat's recorded evidence in Fleet; it does not open the client's chat.
- `Not built:` opening the chat in the client (Fleet records no link to it), assignment and configuration layers (they stay in `hub_doctor` and `local-agent doctor`), and qualification with real restricted identities.

## 7. Full client lifecycle

External-agent tooling covers eight explicit stages across every supported client adapter:

| Stage | Required behavior | Status |
|---|---|---|
| **Install** | Ensure `fleet-executor` release link and/or Hub OAuth prerequisites without altering personal non-Fleet settings. | Partial (`fleet-executor` via host install; Hub OAuth self-registers). |
| **Configure** | Register Fleet Hub and/or local connector entries and Fleet-only approval rules in the client's config. | Shipped for local connectors (`local_agent_connect` + `fleet-executor local-agent <harness> <token>`); `Not built:` unified Hub+local configure. |
| **Doctor** | Check all four diagnostic layers (assignment, configuration, available operations, real call) and report exact layer/cause. | Shipped for local connectors: `local-agent doctor <harness> <token>` reports assignment, configuration, operations and one real read per connection, changes nothing and exits non-zero on a failed check; what it cannot see reads `unknown`. The Hub route: `hub_doctor` from the chat ([§6.2](#62-per-chat-failure-isolation-and-self-repair)). |
| **Repair** | Reconcile drift, stale pointers or broken Fleet entries within existing authority and verify effect. | Shipped for local connectors: `local-agent repair` is Configure followed by Doctor, within the same token. The Hub route: `hub_repair` refreshes the chat's catalog. A repair that needs new authority names its owner and the ask to make. |
| **Update** | Rotate Fleet binaries/services under H14 without breaking open chats or rewriting non-Fleet client config. | Partial (`mcp connection` survives release rotation and takes the current release per call; a second Configure leaves a current entry untouched); `Not built:` full H14 end-to-end continuity. |
| **Disconnect** | Separate **server-side revocation** (revoke OAuth connection or personal token) from **local cleanup** (remove Fleet entries/token file). | Server-side revocation only: `local_agent_disconnect`, `agent_connection_disconnect`. Local cleanup is Uninstall. |
| **Uninstall** | Remove all Fleet-managed entries, approvals and local tokens while preserving every third-party entry (including same-named non-Fleet entries) and other people's active connections. | Shipped for local connectors: `local-agent uninstall <harness> <token>` removes this token's entries, their approvals and the token file, without the gateway. It does not revoke. A token name that does not end in `-<harness>` is refused before anything is read. An entry disabled by hand is kept, so a reinstall leaves it disabled. |
| **Reinstall** | Cleanly re-establish Fleet entries on both clean and existing profiles with the same preservation guarantees. | Shipped for local connectors: Disconnect, Connect and the new command (after Uninstall the old value is gone). Per-tool approval choices made inside a removed Codex entry are not restored. |

## 8. Observable boundaries, schema compatibility and cutover

### 8.1 Admission boundaries

An external-agent call is admitted only when:
- Identity authenticates cleanly (valid Hub OAuth bearer on `/mcp` or valid personal token + `fleet-machines` Access token on `/v1/call`).
- Live authorization passes for the target project, grant, role, `outsideAgents`, and `outsideConnections`.
- Neither rate limits, concurrency caps (2 DB calls/connection), nor connection/project/person `stop` call budgets block it.
- During a service update, the drain fence admits new calls only to the ready target version while draining in-flight calls on the outgoing version (`Not built:` seamless Hub V1/V2 handoff).

### 8.2 Readiness boundaries

Readiness is verified independently per layer; missing, stale or errored observations read `unknown`, never `ok`:
- **Hub / Coordinator:** `GET 127.0.0.1:9470/api/health` returns HTTP 200 with `database: ok` and expected `version`; `/.well-known/oauth-protected-resource/mcp` answers; `/mcp` rejects unauthenticated calls with 401 `WWW-Authenticate`.
- **Gateway:** `GET 127.0.0.1:8742/healthz` returns HTTP 200 with `status: "ok"` (not `"draining"`, as `/healthz` still returns HTTP 200 while draining per `go/gateway/gateway.go:327,367`), `version` matching the expected candidate serving version (`go/gateway/gateway.go:337`), fresh snapshot age, and expected `callFailureClasses` version.
- **Local connector:** `fleet-executor selftest` passes; `POST /v1/call/-/connections` returns current specs; read-only probe returns `ok`.
- **Client session:** `tools/list` and a real call succeed inside the open chat.

### 8.3 Rollback boundaries

- **Coordinator / Hub / Gateway:** `fleet-update pds18` rolls `current` back to `previous` after 3 unhealthy starts, preserving PostgreSQL data (migration check guarantees N-1..N-5 compatibility), OAuth connection rows, and gateway spool files. Emergency Hub disable: remove Cloudflare Access bypass for `mcp.fleet.ufobe.com`, unset `FLEET_AGENT_HUB_ORIGIN`, and revoke active agent connections (tables remain intact).
- **Executor / Local connector:** `fleet-update executor` rolls back to `previous` on drain quiescence without killing running local `mcp connection` processes or altering user client configs.

### 8.4 Schema compatibility

- **Expand, then contract:** coordinator, gateway, and executor maintain N / N-1 wire compatibility (`GatewaySnapshot`, `CallLine`, host poll, and MCP tool schemas add fields additively; removals wait at least one release).
- **Migrations:** CI `migrate-check` verifies the last 5 published coordinator releases start healthy against the migrated schema.
- **Failure-class versioning:** gateway stamps split `query-refused` records with `callFailureClasses` version; older unstamped records remain `unknown` rather than being retroactively reclassified.
- **Client config schemas:** `local-agent` owns an entry only when it runs `fleet-executor mcp connection <name>` with this token's `FLEET_TOKEN_FILE`. Every other entry, a same-named one included, is never written, removed or approved and is reported; a disabled entry is left as it is; other keys of an owned entry are kept. `local_agent_connect` refuses (409) to refresh or reissue another person's live token.

### 8.5 First-cutover order and qualification (`EXTERNAL-20261228-R1`)

1. **Standard (`STANDARD`, 3A):** merge this contract and its navigation links (`AGENTS.md`, `docs/README.md`, `fleet.md`) before runtime implementation.
2. **Continuity & Routes (`CONTINUITY` 1A, `ROUTES` 2A):** implement per-call H14 continuity across local MCP, Hub and Gateway, and expose route selection/reason alongside FLT-109 parity.
3. **Doctor & Lifecycle (`DOCTOR` 4A, `LIFECYCLE` 5A):** ship 4-layer self-diagnosis, bounded repair, and safe 8-stage client lifecycle across Codex, Claude Code and Antigravity.
4. **Access UI (`ACCESS`, 6A):** expose actual external-agent state through agent operations first, complete separate visual design agreement, then ship `System → Access`.
5. **Qualification (`QUALIFY`, 7A):** wire automated release checks and real-client trials covering two updates, cleanup, parallel long call, candidate failure, rollback, lost reply, revocation, multiple users, and full lifecycle with zero update-induced breaks and zero duplicate side effects; independently verify the installed version combination. Unverified combinations stay explicitly open.

### 8.6 Continuity release check

`deploy/continuity-check.py OLDER PREVIOUS CANDIDATE` runs in the release build after the migration check (`deploy/migrate-check.sh`), on the two newest published releases and the candidate; a failure publishes nothing. A candidate tree without the script skips it. It takes release folders, a throwaway database and a stub provider on loopback, and no credential. It runs on Linux x86_64 only.

| Part | What it proves on the real release programs |
|---|---|
| Local connector and Gateway | Chats of two people stay open from OLDER through PREVIOUS to CANDIDATE. A long call finishes on the release and gateway it started on while new calls run on the next one, twice. The chat's own release is removed. Rollback keeps an accepted call. An unready candidate leaves calls on the chat's release. |
| No repeated writes | A lost provider answer and a lost relay child read `unknown`; a chat ended during a write sends nothing again; each write reaches the provider once. |
| Revocation | A revoked person's read and write are refused before the provider; the other person goes on. |
| Lifecycle and diagnostics | Antigravity adapter: configure, doctor, repair, uninstall and reinstall keep a third-party entry; doctor fails on a revoked token. |
| Hub | Two OAuth sessions of two people keep working, with no new sign-in, through two coordinator updates, a rollback and a return; disconnecting one ends only that one. |

The gateway switch sends the processes the signals systemd sends; `fleet-update`'s own orchestration is not run. The client is a stand that speaks MCP: a pass says nothing about a real chat.

Not covered: a Hub call that outlives a coordinator stop (`Not built:`, [§2](#2-continuity-under-updates-tight-h14)); Hub writes; the Claude Code and Codex adapters; macOS and Windows.

Real clients are qualified separately, with test profiles the owner has allowed for it, never a person's own profile. In one open chat: make a read; start a long read; update; make a second read while the first runs; update again; read after the old release is removed; repeat through a rollback; after revocation a call must be refused. Record client, version, OS, Fleet versions, route, each result and the chat's tool list before and after. A new process or chat does not prove the original chat recovered. A combination is qualified only by such a record; every other one is unverified.

## 9. Adding a new external-agent client

Adding a new client to Fleet requires all four steps in the same delivery sequence:

1. **Declare transport and auth:** document how the client speaks Streamable HTTP `/mcp` with OAuth 2.1 PKCE S256 and, if local connectors are needed, stdio `fleet-executor mcp connection <name>`.
2. **Implement safe lifecycle adapter:** support all eight lifecycle stages (Install, Configure, Doctor, Repair, Update, Disconnect, Uninstall, Reinstall), scope approvals strictly to Fleet servers, and prove preservation of third-party and same-named entries on clean and existing profiles.
3. **Pass H14 continuity and qualification:** verify open-chat call A on V1, switchover, call B on V2, candidate failure, rollback, lost reply, and revocation with zero update-induced breaks and zero duplicate side effects.
4. **Update this contract:** add the client row to [§4.1](#41-supported-clients), document its known limitations, and include it in the `QUALIFY` matrix.
