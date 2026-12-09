# Fleet people and access

People, identity, per-host secrets, holders, subscriptions and their logins, isolation layers, director and take, dispatch, intake, readings and budgets. API keys, the gateway and call methods are in [fleet-connections.md](fleet-connections.md). People, grants and `people.json` extend [fleet-data-foundation.md](fleet-data-foundation.md) §10; host settings extend its §11; per-host stores its §3.

Section numbers §1-§12 are cited by code; keep them.

## Principle

- Fleet guides and shows; it does not hard-code bans. Harness placement, fallback order and which subscription may serve which project are **settings** with clear visibility. Provider terms notes are **warnings** next to the setting they concern.
- One rule is architecture, not a setting: **a login stays on the host where its person signed in.** Fleet never stores, copies or relays subscription OAuth tokens or session credentials. Work goes to the login; the login never moves to the work.
- No invented numbers: no concurrency caps, default thresholds or queue bounds. Every limit is an owner setting. Refresh contention or a provider rejection is an observed failure, not a pre-emptive gate.
- Fewer than 10 people. No rule language or rule engine: settings are fields and ordered lists. No fine-grained RBAC: two roles, grants and holder.

## Terms

- **Person:** an e-mail in `people.json`. **Owner:** the one entry with `owner: true` (Alex); has access to everything.
- **Role:** `operator` (works in granted projects) or `architect` (also hosts, Lab, connections, accounts, recovery, settings). `viewer` stands alone: it reads its granted projects and changes nothing ([Wall viewer](#wall-viewer)).
- **Grant:** permission for a person to see and work in one project or object. Only about visibility.
- **Holder:** the person a host, subscription, API key connection, store or project belongs to.
- **Host:** a machine running an executor (owner Mac, owner Windows, PDS18, Alina's Mac, Simon's PC in WSL2). PDS18 runs the coordinator, Postgres, the main store and the nightly backup.
- **Environment:** a credential store on a host: an OS user, a container or a VM. WSL is a Linux environment separate from its Windows host.
- **Subscription:** one person's harness plan (Claude, Codex, Antigravity, another ACP harness), used through the provider's own CLI on the holder's host. Record kind `managed-account`.
- **Binding:** subscription × environment: one private profile root on that host. Credential kind (`interactive-login`, `copied-file`, `long-lived-token`, `api-key`), readiness, last check.
- **Director:** the person whose work an execution is (`directed_by`). Set by the coordinator only.
- **Take:** a subscription holder accepts another person's task and becomes its director.
- **Intake:** what a host or subscription accepts now: `all` or `paused`; a host may also be `spare`.
- **Dispatch:** the moment Fleet picks host and subscription for queued work. **Route decision:** its record. **Wait reason:** why queued work has not started.
- **Reading:** the latest provider limit value seen for a subscription, with its time. **Limit period:** a provider's 5-hour or weekly period.
- **Budget:** an owner-set limit on a scope with a unit and an action (`warn`, `pause`, `stop`).
- **Needs-you question:** a `question` row of kind `operator_decision` in the operator's needs-you list.

## Architecture

```text
 browser ──Access JWT──▶ guard ──X-Fleet-Person: <email>──▶ coordinator
                                                            │  person, grants (people.json)
                                                            │  SET LOCAL fleet.project_ids, fleet.person
 executor ──host secret──▶ coordinator ─ /api/hosts/poll ─▶ dispatch(host)
   (each host)                                              │  1 trust  2 director  3 placement
                                                            │  4 intake  5 readiness  6 order
                                                            │  7 budgets  8 claim  9 record
                                                            └─▶ route_decision, command or wait reason
```

## Design

### 1. Identity

- **Guard** (`fleet-gateway guard`, `go/gateway/guard.go`) verifies the Cloudflare Access JWT for any e-mail and returns `Authorization: Bearer <browser secret>` and `X-Fleet-Person: <verified e-mail>`. No owner e-mail check in the guard.
- **Caddy** (`deploy/infrastructure/fleet.caddy.candidate`) strips any client-sent `X-Fleet-Person` at site level next to `-X-Dashq-Subject`; `forward_auth` copies only `Authorization` and `X-Fleet-Person`. Machine routes (`@machine`) skip the guard. The coordinator listens on loopback only.
- **Access** allows the group `fleet-people`. Fleet manages its direct human email rules when configured ([Humans administration](#humans-administration)).
- **Two credential kinds never mix.** A person: browser Bearer plus `X-Fleet-Person`. A host: its host secret and no `X-Fleet-Person`; a host-secret request with the header is 403. A host secret equal to the browser secret is refused.
- **Coordinator.** A browser request without `X-Fleet-Person` is 401. An e-mail not in `people.json` is 403. The request context carries the person.
- **`people.json`** (`FLEET_PEOPLE_FILE`, `go/coordinator/main.go`, `people.go`): `[{email, name, roles, owner?, grants: [{kind, id}]}]`, exactly one `owner: true`. Loaded into tables `person` and `person_grant` at start and on an owner edit. Not built: re-reading the file when it changes; keeping the last valid load and raising a needs-you question for a malformed file (today the coordinator does not start).
- **`me`** returns e-mail, name, roles, owner flag and `grantsVersion`: a hash of roles, owner flag and grants, not of the name. The operator app clears its offline cache when `grantsVersion` changes (`app/src/offline.ts` `checkGrants`).
- **Loopback scripts** that call the coordinator with the browser Bearer send `X-Fleet-Person` from `FLEET_PERSON` (`scripts/lab-examples.ts`).
- **Actors.** Every audit `actor` is the person's e-mail; agents act as their execution ID; program workers as `program-worker`. Literal `'operator'` as a role (`askedBy` of agent questions) stays.

### 2. Visibility

The supported deployment has one coordinator. Host credentials and request-entry access snapshots use bounded process caches (1024 entries each). Every supported `Store` write invalidates both caches before beginning a transaction and before releasing the active-write bypass after commit hooks or rollback. A generation check prevents a concurrent read from publishing an old snapshot. Cache synchronization never spans database acquisition, queries or retry delay; invalidation does not depend on LISTEN delivery. People reload, memberships, roles/full access, host deletion, re-registration and credential changes use this boundary. Direct SQL mutation and concurrent coordinators are not supported cache-invalidation paths. Per-transaction access refresh remains a database lookup. Shared SSE batches retain PostgreSQL RLS authority, including holder and projectless-session policies, and are keyed by the authorization generation as well as all scope parameters.


- **Scope per transaction.** `Store.Tx` (`go/coordinator/store.go`) takes the scope of the current request person (`scopeOf`), read per transaction. The owner, hosts, timers and program workers keep the connection's `*` scope and run no extra statement. Any other person gets `SET LOCAL fleet.project_ids` (their project grants; an architect also gets `''`, rows without a project) and `SET LOCAL fleet.person`. A scoped query outside a transaction runs in one; `analytics_query` never escalates `fleet.project_ids` to `'*'`, and projectless `directed_totals` RLS excludes executions whose parent session carries `directorAccessRevokedAt`. Host and account choice inside a person's request runs unscoped (`unscoped`, `go/coordinator/store.go`). The change stream reads each wake in its viewer's scope.
- **Holder rows.** Row-level security on `document` also shows `host`, `managed-account` and `api-connection` rows whose `holder` is `fleet.person`; `store` rows carry a `holder` column with the same clause. `host-observation` rows carry the host's holder. A holder sees their own host and store without the architect role.
- **Operations per role.** Each operation declares who may call it (`auth` in `contracts/ops-*.schema.json`, [Fleet standard](fleet-standard.md) S4); architect operations include `lab_*`, `connections_*`, `transport_*`, `reconcile`, `artifact_rule*` and the account operations (also open to the account's holder), and the routes `/api/recovery-tools` and `/api/reconciliation` need the role. An operator call is 403. `hosts_list` and `stores_list` are operator operations; row-level security filters them.
- A write outside the scope (row-level security error 42501) is 403.
- Project settings and context come from config files, outside row-level security: a request naming a `projectId` the person has no grant on is 404; `project_list` lists only granted projects.
- `managed-account` is global (holder clause); `pipeline-run` and `project-account` carry `project_id`.
- **Held-row exception.** An operator works with a subscription they hold without the architect role: `account_list`, `account_create`, and any `account_*` operation whose `accountId` names a subscription they hold.

#### Machine PM authority

A [managed service grant](fleet-project-access.md#machine-service-access) creates a fleet-machine person with role `operator` or `viewer`. The Access guard supplies the verified Cloudflare common name and the coordinator resolves the active, exact roster binding. The machine is the recorded actor, with `owner: false`. System › Access owns managed machine enrollment and revocation.

Named project grants admit only those projects. The machine operator's `project:*` grant includes all current and future projects while preserving projectless and administrative boundaries. Human operator grants keep their existing meaning.

A machine operator reads scoped tasks, conversations, results and questions. It can create or edit tasks, take direction, pause, resume, hold, release and cancel them. It starts and messages task conversations it directs using the project's roles. After taking a task from another principal, it starts its own conversation on the same task. The previous conversation retains its original director and native context. It may answer questions and request or accept eligible results under [question answer authority](#question-answer-authority). Machine-created tasks start held unless the caller explicitly releases or opts into work. The existing task lifecycle and project checks apply.

A machine operator acting directly may read recovery eligibility and apply the operator actions defined by [task recovery](fleet-system-management.md#work-stalls) for a project task it directs.

Machine operators can poll `changes_since`. The feed covers task, conversation, event, execution, artifact and question changes in granted projects. The authenticated machine must currently direct the task or conversation. Changes tied to a task conversation require both the task and conversation to be under its direction. Questions use the same scope, including those routed to a person first. The same scope governs the head, cursor lookup, pages and held state. A cursor outside the current scope requests a resync at the scoped head.

Direct calls use the operation’s declared authorization. For a host- and command-authenticated agent run whose execution and conversation agree on the project and any task binding, Fleet applies the normal [agent tool rules](fleet-pm-agent.md#1-rights-director-never-the-profile). The run keeps the machine's identity and current access to its bound project. Tool discovery and calls use the run's profile, ordinary argument binding and operation authorization. The machine credential alone cannot act as a worker. An inactive or revoked grant provides no run access.

An agent running under a machine operator can start a taskless Review preset session in its own bound project. The preset resolves to the project's configured reviewer role and the checkout must be read-only and detached. Fleet binds the caller session and execution, and the creating agent's conversation can retry the start or send turns to that review. Standard Review provider choices use the existing reviewer placement rules. The review cannot expand the project scope or select a host, account, or site target.

Managed viewers read the approved scope. A revoked credential cannot authenticate or direct new work.

#### Question answer authority

A person, service credential or agent execution answers under the same rule. These authority boundaries can refuse an answer.

1. The actor’s grant on the resource, including current project write access or a resource holder grant.
2. A setting chosen by the resource owner, such as task acceptance requiring a human, auto-merge policy or a budget.
3. The actor’s relation to the work being judged. An execution cannot answer its own question or judge a result it produced.
4. Secret material that would enter a model’s context. Key requests retain their dedicated secret entry and authorization rules.

The addressee routes the question to a recipient first. Historical `humanOnly` markers remain available to the notification router. An unmet authority boundary leaves work waiting with the reason or uses the existing Problem path. An answer records the authenticated actor and, for an execution, the verified director in the audit log. An agent’s statement that a person requested the answer is a note. A typed visual promotion retains the operation’s Fleet owner grant because it can retire earlier implementation writers. Sealed and unsealed Fleet design approval also retain the [owner-selected approval policy](../design-system/README.md#design-first). A visible historical question inherits the project of its linked task or conversation when its own project is absent. A question outside projects requires full access.

### 3. Hosts: records, secrets and trust

- **Host record** (`go/coordinator/hosts.go`): document kind `host` `{id, name, holder, platform, roles, secretHash, intake, harnesses: {<name>: {allowed}}, createdAt}`, stored under id `host:<id>` (document ids are unique across kinds; `host-observation` uses the bare id). Config keeps only the coordinator's own host ID. The coordinator creates no host rows by itself.
- **Roles:** `inspector-for:<hostId>` (runs account inspections and integration for that host) and `publication` (runs delivery). A host without a role runs agent work.
- **Secret per host.** Only the SHA-256 is stored. `scripts/host-secret.sh <file>` writes a new secret on the host itself into a 0600 file and prints only its hash; the owner calls `hosts_register {id, holder, roles, harnesses, secretSha256}` or `hosts_rotate_secret`. No secret leaves its host. Without `secretSha256` the coordinator mints a secret and returns it once. Rotation stops the old secret at once. Both operations are owner only.
- The executor reads `FLEET_HOST_SECRET_FILE`; the program worker reads `hostSecretFile` from its config. `FLEET_HOST_ID` is a label only.
- **Derived host.** The coordinator finds the host by the secret hash on every `/api/hosts/*` request; a body `hostId` that differs is 403. A host whose holder is no longer in `people.json` is refused.
- **Trust of a held host.** `maySee(host, projectId)`: a host held by the owner sees every project; a host held by someone else sees only projects its holder has a grant on. Applied at command delivery in `/api/hosts/poll`, artifact reads (`hostMayRead`) and account observations (`/api/hosts/accounts` needs an owner-held host). Fleet treats a held host as fully readable by its holder (data foundation §9).
- **Harness placement** is the host field `harnesses.<name>.allowed`: a harness may run on a host unless it is `false`. `hosts_update {id, intake?, harnesses?}` (holder or owner) changes intake and placement, one `setting-change` row per field. The executor's `FLEET_CLAUDE_PLACEMENT` (`mac`, `windows-wsl`) is the host's record of how Claude is installed and reports a mismatch as readiness, not as a rule. Claude is not allowed on PDS18 because no subscription is bound there; a corporate plan on PDS18 needs one setting change.
- **Work without a subscription** runs on the host's own native login, so it runs only when the host's holder is the director (409 otherwise).
- Not built: revocation. When a person's `grantsVersion` changes, stop running executions of dropped projects on hosts that person holds, remove their run tokens from the gateway snapshot, and raise one needs-you question per dropped project naming repository keys delivered to that host.
- Not built: repository keys through `maySee` (no repository-key path exists in the coordinator).
- Not built: a binding of subscription S on host H with `S.holder ≠ H.holder` shows "<holder> can read this login" at binding time and in every route decision. A warning, not a ban.

### 4. Subscriptions

- **Record** `managed-account`: `name`, `harness`, `holder` (person e-mail; the creating person, only the owner names another), `kind` (`personal`; `team_seat` later), `plan`, `intake` (`all`, `paused`; §7), `take: {projects}` (§5), `switchPct` (§6; only for harnesses whose readings carry a percent), `comment`, `bindings` (per host: `binding`, `platform`, `readiness`, `roots`, `lastCheck`). Fleet stores only binding metadata: the paths `HOME`, `CODEX_HOME`, `CLAUDE_CONFIG_DIR`, `GEMINI_HOME`, never credential values. A binding belongs to one subscription only.
- Operations: `account_create`, `account_list`, `account_hosts`, `account_discover`, `account_connect`, `account_login_handoff`, `account_update {accountId, intake?, plan?, comment?, switchPct?, take?, holder?}` (holder or owner; only the owner changes `holder`; one `setting-change` row per changed field, shown in `account_list` history). Login handoff shows the exact executable, argv and environment for that host. The owner or subscription holder completes sign-in from **System › Access**, including Claude on the `windows` host, using [Access onboarding](fleet-connections.md#subscription-sign-in). Fleet starts the vendor CLI on the selected host and passes any provider-issued one-time authorization code to that process. The resulting login stays in the host’s credential store.
- Discovery stores the catalogue for the selected host and harness from the assigned host or inspector's receipt. Login handoff uses the matching catalogue entry when available. It can use the subscription's recorded roots for the same host and binding when no matching entry is available. If the binding name is omitted, use the subscription's binding on that host. Handoff requires an eligible, supported, online host and returns login arguments after a check reports `login-absent` or confirmed `auth-expired`.
- **Harnesses** `codex`, `claude`, `antigravity` and `acp`. Kind `acp`: the host binding (the native accounts registry entry) gives `executable`, `args` and `environment`, with `{nativeHome}` replaced, served by the same ACP session code, so another ACP agent joins by binding, not code. An `antigravity` entry without `args` uses the built-in binding (`go/executor/harness_acp.go`; argv in `go/executor/harness_command.go`: `agy acp --gemini-dir … --app-data-dir antigravity-cli --include-default-customizations=false`). No binary hash pinning.

A binding's OAuth readiness comes from an authenticated read-only vendor CLI probe, including after its sign-in command exits successfully. Registry flags and credential-file presence describe provisioning only. A confirmed provider authentication rejection during a run or limit probe invalidates only the exact account, host and binding and excludes it from routing until a fresh probe succeeds. Later transient probe results show unknown for an unverified binding and preserve any confirmed rejection until recovery. Fleet classifies and retains only sanitized failure categories and never reads credential-file contents.

The watchdog requests a status inspection on online, eligible OAuth bindings after 50 minutes without recent proof from a successful check or run. It leaves active inspections and sign-ins alone. A transient or unconfirmed answer backs off exponentially without a Needs you alert. A confirmed expired login stays visible until a fresh authenticated check succeeds.

#### Logins per harness

Log in once per subscription per environment that runs it. The table states provider behaviour that bindings rely on; code enforces only the per-binding roots. The holder signs in on their own host under the account's OS user (data foundation §9). Fleet shows the command. Credentials and OAuth session tokens stay on the host. A provider-issued one-time authorization code may use the [ephemeral handoff](fleet-connections.md#subscription-sign-in).

| | Codex | Claude Code | Antigravity |
|---|---|---|---|
| Credential | `$CODEX_HOME/auth.json`, file store, home 0700 | macOS Keychain item keyed by the exact `CLAUDE_CONFIG_DIR` path; `.credentials.json` 0600 on Linux, Windows or a locked Keychain | Shared native store `gemini/antigravity` per OS user |
| Isolation per subscription | One `CODEX_HOME` plus private `HOME` | One `CLAUDE_CONFIG_DIR`, one canonical absolute path for login and runs, same `USER` and same session type (GUI or SSH) | None inside an OS user: one subscription per OS user, container or VM; `GEMINI_HOME` isolates behaviour only |
| Login command | `codex login --device-auth` (headless) or browser | `claude auth login --claudeai` | `agy acp --login`; replaces the OS user's principal for every consumer |
| Copy | Only a one-time seed of `auth.json` to an environment that then refreshes alone; never two live copies (rotating refresh token) | Never copy an interactive login. A `claude setup-token` (one year, model requests only, no connectors) may serve several bindings; it lives only in the host's protected env file | Never |

- Two subscriptions of one harness side by side on one OS user work for Codex and Claude (two homes); Codex ran two in parallel and 10 parallel turns on one subscription with no throttling. Antigravity needs another OS user or container per subscription; `AGY_ACP_FORCE_FILE_STORAGE=1` does not separate logins on 1.5.3. Evidence: [isolation tests](../../evidence/layered-isolation-20261109/results.json), [second Codex routing](../../evidence/second-codex-routing-20261109/sanitized-proof.json), [Antigravity binding compare](../../evidence/antigravity-readiness-20261109/binding-compare.json).
- Same-subscription runs in parallel are allowed; a refresh failure surfaces as binding reason `login-absent`. Not built: routing `login-absent` as a question to the holder.

#### Isolation layers

| Layer | Owns | Never shared |
|---|---|---|
| Environment (OS user, container, VM) | Credential store, GUI desktop, `TMPDIR`, ports | Keychain or GUI across environments |
| Binding | Credential and refresh, native session store | Two live copies of one credential; personal homes `~/.codex`, `~/.claude`, `~/.gemini` |
| Harness | Executable, built-in prompt and tools | Version recorded per run |
| Agent profile | Instructions, skills, MCP, tool grants, model, effort | Not inherited from the harness global config or a parent directory |
| Session | Working directory, native thread, transcript | One working tree written by two live sessions; resume across bindings |

- Each run clears the environment and allowlists host variables `PATH`, `TMPDIR`, `LANG`, `SSL_*` (Codex also `LC_ALL`), `USER` and `LOGNAME`. The executor sets `HOME` and the binding root. Profile settings are passed as flags per process, never written into a binding home.
- Codex: `--ignore-user-config --ignore-rules`, `project_doc_max_bytes=0`, `skills.include_instructions=false`, `skip_host_skill_discovery`, `mcp_servers={}`, disabled memories, hooks, plugins, apps, multi-agent, browser and computer use, image generation; profile MCP as `-c mcp_servers.<id>.*`; model and effort from the profile (default `low` effort and the harness's `model` in `contracts/vocabulary.json`, `gpt-6.1-sol` for Codex). Writable native sessions get executor-set `GOCACHE`, `GOMODCACHE` and `GOPATH` under a private workspace cache directory separate from the Git worktree. A profile with `settings.sandbox: false` runs writable turns without the Codex sandbox (`danger-full-access`), as Fleet runs Claude's `Bash`: macOS Seatbelt refuses System V shared memory, so a local PostgreSQL cannot start inside it. `coding-worker` sets it. A read-only start stays read-only.
- Claude: `--setting-sources ""`, `--strict-mcp-config`, `--disable-slash-commands`, explicit `--tools`, `--system-prompt`; `HOME` is the credential home (Keychain).
- `FLEET_SESSIONS_ROOT` puts session directories outside the user's home (Mac: `/Users/Shared/fleet/<host>/sessions`, 0700), so no ancestor `.claude/` or `CLAUDE.md` is found.
- Optional session `workingDirectory` under `FLEET_PROJECT_ROOTS` gets a git worktree `<session>/worktree` on branch `fleet/<session>`, git run with cleared env and no hooks. At session finish the teardown script runs, then the worktree is removed unless dirty or teardown failed; the branch is deleted only if merged.
- Every run emits a `harness` event: version, built-in tool list (actual for Codex; Not built: actual list for Claude and ACP), Fleet MCP tools, cwd, worktree, platform. Codex collaboration tools (`spawn_agent` and others) cannot be removed by any tested flag; profile `collaborationTools:false` disables multi-agent, and the recorded list shows the result. A child agent runs in the parent's binding and is visible only inside the parent's events.
- Computer use is disabled; parallel GUI agents need one environment each.

### 5. Director and take

- **Director.** `task_create` and `session_create` set `directedBy` from the request person (the owner for timers and workers). A session created by an agent or pipeline run inherits it from the creating execution or run. Only the coordinator writes it. Directing is not an access rule: any person who sees a session's project may message it or change its profile (`POST /api/sessions/{id}/messages`, `/profile`); a session of a project the person cannot see is not found (row-level security). Only the agent tools that change a session's own settings (`focus_set`, the watch tools) check `directs()` (`go/coordinator/agent.go`, `go/coordinator/watch.go`). `execution.directed_by`, `task.directed_by`, `task.requested_by`, `task.taken_from` are nullable; rows from before slice 4 have none. Lab experiments retain their authenticated creator as `requested_by`; background trial and agent-step enqueue use that person’s current role and project access, never the timer owner fallback. Confirmed person removal tombstones their experiments in the same people transaction; re-adding the email does not transfer old experiments. Grant revocation pauses new work and regrant permits explicit resume. Historical experiments without a requester remain readable but cannot authorize new work.
- **Subscription placement.** Fleet prefers the director's subscriptions and considers the holder's `take.projects` and the project's subscription order. A full-access director may run on another subscription without a take rule. The holder is recorded on the run as `effectiveAccount.holder` for placement and accounting. The subscription login stays on its host. Native tools and managed publishing check host eligibility using the serving login holder and resolve the requester’s current project grants independently.
- **Explicit task take.** A person with a grant on the task's project may use `task_take` to change the task director. It writes one audited `directedBy` change and records the previous director in `task.taken_from`. `requested_by` retains the requester. Directors on conversations and executions are write-once snapshots. Dispatch leaves all three directors alone.
- **Legacy restoration.** For an open task with dispatch take evidence after its last audited `task_take`, restore the explicit taker or, when no explicit take preceded dispatch, the earliest recorded run's `takenFrom`. Use the start command's sequence (the run sequence when the command has been pruned) to order dispatch takes against explicit takes. Clear the task's `taken_from` when restoring its director. For open task conversations, restore the original director from the earliest matching confirmed machine subscription take recorded on that conversation. A take requires a retained subscription holder and prior director. `requested_by` records the requester and cannot stand in for this history. Preserve historical executions.

### Status (slice 5)

*   **Project without the Mac.** `config/projects/desiign` (`Amoenum/desiign`, no repository connection: git runs with the host's own access, like `cs` (organization deploy keys are off), `integration.mode: direct`, environments `owner-mac` and `windows`; roles follow the project's D09: `worker` Claude, `designer` Codex). On the deployed coordinator, Alina is an operator in `people.json` (outside the repository) with a grant on `desiign` only, and `account_update` gives the owner's subscriptions `take.projects: ["desiign"]`, so her work runs on his plans. Her Mac, store and file locations come later.
*   **Live (2026-11-10, release `3ec7127e5ac1`).** Alina is in `people.json` (operator, `project:desiign`) and in the Cloudflare Access group `fleet-people`, so she signs in at `https://fleet.ufobe.com`. The owner's seven subscriptions have `take.projects: ["desiign"]`. Each host's `FLEET_PROJECT_ROOTS` lists its desiign checkout. Checks: as Alina, `project_list` returns only `desiign`, `/api/projects/cs` is 404 and `/api/accounts` is 403, while the owner sees every project. A task she directed ran on `claude-owner` on `owner-mac` through take (`directedBy` the owner, `takenFrom` Alina) and completed. Gap: `task.taken_from` stays empty; only the execution records the take.

### Explicit conversation subscription

A person may choose the conversation's explicit `account` in the Account picker, or set or clear it through `session_transition`. The authority to set this preference is separate from the director's project grants.

Fleet marks subscription-testing profiles by their existing trusted profile `id`. The allowed IDs are `pins-qualify-codex`, `pins-qualify-claude` and `pins-qualify-antigravity`. Agent requests to set or clear `account` through `session_start`, `session_transition` or `session_profile` require the destination profile to be on that list. An agent's fork of an ordinary conversation starts without an explicit account. A subscription-testing fork retains its source account. The coordinator's qualification and Lab placement controls continue to supply the named subscription for their trials.

An agent must clear a subscription-testing conversation's explicit account before switching it to an ordinary profile.

For legacy open task conversations, clear only pins with retained evidence that an agent set the current choice. Preserve person-set choices and choices with unknown provenance. Record each cleared conversation and its previous choice in the existing audit log.

### 6. Dispatch

The coordinator's dispatch pass places queued agent executions in queue order. Host polls can wake the pass. Queue time records the project, harness, profile, director, priority, subscription preference and any explicit host. Dispatch considers preparing executions that have no host and no stop request. A candidate is a subscription and a host where it has a binding.

1. **Trust.** Skip hosts whose holder may not see the project (§3).
2. **Take settings.** Apply the subscription’s take settings (§5). A subscription that cannot take the project is skipped with a wait reason.
3. **Placement.** Skip pairs whose harness is not allowed on that host.
4. **Intake.** Skip a paused host or subscription. For new work and forced moves, `spare` hosts go after other candidates. An existing home can be on a spare host.
5. **Readiness.** Login ready on that host; host online (poll within the last 30 s, the existing `connectivity` rule); project files reachable or copyable.
6. **Order.** Apply [host load and per-harness home placement](../work-allocation.md#placement-and-selection). In list mode, host utilization can move an eligible managed subscription ahead of another in the project's `subscriptions` order list. A conversation’s named subscription ranks first when eligible. Skip it when intake, take settings, readiness or limits prevent it from running, then try the ordinary candidates. Record its skip and the winner in `route_decision`. Lab trial placement selects the subscription under test. Skip a subscription whose latest reading is at or over its `switchPct`; a reading past `resetsAt` counts as unknown. Without `switchPct`, a reading of 100 % skips it (a full subscription cannot run); without a percent, skip only after the provider rejects.
7. **Budgets.** A reached `pause` or `stop` budget covering the execution skips it; `warn` adds a warning.
8. **Claim.** Claim the first eligible pair in [placement order](../work-allocation.md#placement-and-selection) when the home rule permits it. Lock the execution row, verify it is still claimable, then write the start command. With no pair left, record the first-ranked pair's skip as the wait detail.
9. **Record** `route_decision {executionId, at, hostId, candidates: [{subscription, host, runningAgents?, effectiveSlots?, skipped?, holdsHome?, warnings}], winner?}` when the execution is claimed or its wait reason changes. A forced move records its previous host, cause and reason in the winner. Wait reasons are one list for tasks and executions (`waitReasons`, `go/coordinator/dispatch.go`): `permission`, `question`, `auth` (a person must act; the OSC 7501 blocked kinds), `dependency`, `artifacts`, `placement` (Fleet retries). An execution carries the kind in `waitReason` and the skip text in `waitDetail`; a held host or subscription and a reached budget are `permission`, a missing subscription or login is `auth`.

- **Blocked reason is visible.** A queued turn or step that no host can take now is never silent. Its `waitDetail` (the first-ranked candidate's skip, naming the constraint: forge login, harness placement, project roots, model, a paused or offline host) shows on its conversation's turn boundary and composer (`thread_entries` boundary block `waitReason`/`waitDetail`, `thread_composer` `active.waitDetail`) and on its run and step (`pipeline-run`, `execution_status.reason`). A skip that only a changed setting clears (`settingsRefuse`, not a passing cause) also records one agent gap of source `dispatch` per execution and cause ([telemetry §10](fleet-telemetry.md#10-agent-gaps)), so the class shows on System › Agents with its setting and opens a finding past the usual threshold, next to the stall problem `Work is waiting: …` of §7. Example: 2026-11-26, a DAM coding turn waited six hours on `project forge connection unavailable` on every host (the hosts' glab login check had broken), seen only in `route_decisions`.
- **Terms warnings**, never enforced: two personal subscriptions of one provider and one holder in one order list; Antigravity over ACP; Claude on a host held by someone other than the subscription holder.
- An unusable explicit host makes the execution wait with that reason. If no subscription candidate can run, the execution waits with its first skip reason.
- Fleet never switches subscriptions by itself outside the project’s `subscriptions` order list when set. Apply any `placement.only.subscriptions` allowlist as well. Intake, subscription order and [balancing preferences](../work-allocation.md#balance-state) govern candidate eligibility and rank.

**Implementation.** Enqueue writes the execution with no host and a `dispatch` record. Dispatch (`go/coordinator/dispatch.go`) builds the start command at claim using the current session. A queued execution that is stopped before dispatch settles as stopped. The project file locality preference (slice 5 file locations) is unbuilt. Lab experiment budgets stay in Lab. The `budget` table carries person and project budgets and measures spend for `wall_ms` and `tokens`.

### 7. Intake and stall alerts

- **Intake** (`all`, `paused`) is a field on `host` and `managed-account`. Dispatch skips a paused subscription for new work. In-flight executions continue on their assigned subscription.
- **Host intake `spare`** (`hosts_update {id, intake: "spare"}`): the host runs only work no other host can take now, such as a subscription bound to it alone, or work that finds every other host paused, offline, updating, full or overloaded. A host its owner also works on (owner-mac) keeps the work that needs it and leaves the rest to the others. A pipeline script step that names no host is placed the same way (online, accepting, `script` capability, not updating, not overloaded, spare last), else on the default host.
- Not built: `urgent` and `projects:<ids>` modes (wait for a priority-aware scheduler).
- Every change of intake, placement, take, `switchPct`, plan, comment, holder or a task's director writes one audit row `setting-change {target, field, previous, value, actor, at}`, visible to holders under row-level security. Not built: telling the holder when the owner overrides.
- **Stall alerts.** Queued work with no candidate uses [Problems](fleet-system-management.md#problems-anomalies-with-a-bot-owner). The [digest rules](fleet-telemetry.md#6-rules) report subscription stalls from dispatch's existing causes.

### 8. Readings

Not built (all of §8); `quota` is reported as `unknown`.

- The executor forwards Codex `rate_limits` (used percent, limit period, `resets_at`) and Claude `rate_limit_event` (status, reset time, no percent) as `limit_reading` outbox events.
- They land in `execution_totals.rate_limit_last` and a per-subscription latest reading `{at, pct?, status?, period, resetsAt}` on the binding.
- Screens show a reading's age; no reading is "unknown", never zero. A subscription's provider limit is a reading, not a budget.

**As built (slice 7).** The executor turns Codex `account/rateLimits/updated` (it carries no thread, so it was dropped) and Claude `rate_limit_event` into `limit_reading` events `{harness, readings: [{period, pct?|status?, resetsAt}]}`. The latest reading per subscription and period is read from those events (joined to the execution's `account_id`), so host ingest writes nothing outside its execution; `execution_totals.rate_limit_last` takes the run's last one. Readings are accepted only from the host the execution runs on, and a percent outside 0-100 is ignored. `subscription_limits` serves the Hosts page panel "Subscription limits"; `switchPct` skips a subscription in dispatch with "switch point N %; reading M % (period), K min old". Also with this slice: the executor reports its `FLEET_PROJECT_ROOTS` in each poll (`projectRoots`), and dispatch skips a host where the project's checkout sits outside them with that reason, instead of a failing run; an automatic take on task-linked work records `task.taken_from`.

#### Limit history, pool and projection

Owner request 2026-11-11: see how much limit is left, how it burns, and when resets land, per provider. **Built (coordinator, `go/coordinator/limits.go`):** history, burn, projection with reset steps, first empty, pool empty, next reset, pace, Low, `planWeight` and `lowPct` on `account_update`, all in the `subscription_limits` reply (`SubscriptionLimitsReply` in `contracts/ops.schema.json`). A projected line ends one period after the member's reported reset (the next reset is unknown). Not built yet: `read_limits` probes, `order: soonest_reset`, the PM signal and the Limits screen.

- **Periods.** One table maps provider window names to Fleet periods for run readings and probes alike: `five_hour` → `5h`, `seven_day` → `weekly`, `seven_day_<model>` → `weekly-<model>`; Codex windows are named from `windowDurationMins` (300 → `5h`, 10080 → `weekly`). Period length comes from the same table. Everything below works per (subscription, period).
- **Claude placement.** The `5h` and `weekly` windows apply to every selected model. A `weekly-<model>` window applies to its matching Claude model family in ordinary and reviewer placement, including that window's provider refusals and refresh decisions. In ordinary placement, `opusplan` can use both Opus and Sonnet. The `best` alias uses the Opus window on confirmed Claude Code 2.1.321 or newer. On older or unknown versions it can use Fable where available, so Fleet retains both Opus and Fable windows. For `default` or an omitted model, Fleet retains all model windows because Claude chooses the family at runtime.
- **Percent for Claude** (executor side built: `claudeLimitReading`). Claude's `rate_limit_event` carries `rate_limit_info.utilization` (0-1) next to `status`, `resetsAt` and `rateLimitType`; the executor keeps `pct` = utilization × 100. Claude then gets `switchPct` like Codex. A reading with no `utilization` stays status only and counts as unknown below.
- **History.** Every `limit_reading` event is already kept as an event document; history is those events, read per subscription and period over a window. No new table and no sampling. `latestReadings` stays the latest row of the same read. Each reading gains `source: execution | probe`.
- **Read without a run** (built: `go/coordinator/limits_refresh.go`, executor `go/executor/accounts.go`; the command is `account-inspect` with mode `limits`). Operation `subscription_limits_refresh {subscriptionId?}` (holder or owner) sends a `read_limits` command to one host with a ready binding, picked using the existing binding order with trust and online checks. The executor asks the vendor CLI on that host: Codex app-server `account/rateLimits/read`, Claude's control request `get_usage` (already 0-100; seen live with Claude Code 2.1.319: `rate_limits.five_hour`/`seven_day`/`seven_day_<name>` as `{utilization, resets_at}` or null, and per-model weekly limits as `rate_limits.model_scoped[{display_name, utilization, resets_at}]`, read as `weekly-<model>`), and Antigravity's `agy -p /usage` (agy 1.5.10, seen live 2026-11-25: tab-separated lines `<model group>`, `Weekly|Five Hour Limit Remaining`, `<n>%`, RFC 3339 reset; read as `weekly` and `5h` with `pct` = 100 minus remaining, model `gemini-models` or `claude-and-gpt-models`, a reset at the Unix epoch meaning the window has not started; no prompt is sent, so no quota is used). A binding that is not signed in makes `agy` print `Authentication required` on stderr; the read then fails at once with `not signed in`, not after the 60 s wait. A native-current login is read from its own home, as runs use it. The answer is a `limit_reading` event with `source: probe`, `subscriptionId` and `hostId`, accepted only from the host the command went to; `latestReadings` reads probe events by `subscriptionId`, run events through their execution. A harness with no such request answers `unsupported`. The screen's Refresh and agents can request a read directly.
- **Refresh during placement.** When an eligible subscription candidate has a blocking quota reading, dispatch requests the same native probe after the reading's configured age or reported reset. `FLEET_LIMIT_REFRESH_INTERVAL_MS` (default 300000) sets the age and the cadence of retries without a new reading. A new reported reset can make a probe due earlier. Placement reuses an unfinished probe on an eligible online binding. A probe on an offline host does not prevent using another eligible binding. A retry prefers the least recently tried eligible binding. A reading past its reset remains unknown and dispatch can place work under its existing rules while the probe runs. The probe records that placement triggered it.
- **Codex quota links.** Native `account/rateLimits/read` supplies the quota-owning provider account ID when available. An owner-approved link associates duplicate Codex routing records of one holder with one canonical quota record. Every ready binding must have matching native proof. A new authentication check requires a probe started after it. A catalogue-only observation that retained prior readiness does not invalidate authentication proof. A mismatch or missing proof restores independent accounting. Later matching proof can restore the link to its approved identity. Use a host-targeted refresh for each affected binding to re-establish proof. The owner explicitly unlinks to restore independent accounting. The audit records both the target and approved identity fingerprint.
- Quota aggregation shares only readings backed by matching native identity, in event order. A linked Codex run follows its native quota notifications with an identity-bearing limits read on the same session. A newer notification supersedes an outstanding read. At turn completion the native transport can briefly drain a pending quota read without changing the recorded turn outcome. An unsupported, refused or missing read leaves the original observation local. Original records retain observations that lack proof. The reporting routing account still acts on a newer local blocking reading on all its hosts and can ask for a native probe. Automatic refresh reuses eligible attempts for the verified group and records the original account that owns the selected binding. Routing names, host bindings, intake, take rules and execution history retain their original records. `subscription_limits` keeps each routing record addressable and identifies its effective quota account. Linked records render the same quota readings and count as one entry in the pool. No credential material is read or copied.
- **Read path.** Hub tools read limits by calling provider usage endpoints with stored OAuth tokens. Fleet does not, because it never holds or relays subscription credentials ([provider terms](#provider-terms)); the host's vendor CLI is the only reader.
- **Plan weight.** Setting on `managed-account`: `planWeight` (number, default 1). A plan that holds 2.5 times a base plan has weight 2.5. The owner states it; it is not read from the provider. Changes write `setting-change`.
- **Pool.** Per harness and period, over members with a known, unexpired percent: capacity = Σ `planWeight` × 100; left = Σ `planWeight` × (100 − pct), in weighted points shown as percent. Members without one are listed beside the pool with their weight, never counted as full or empty.
- **Burn.** Per member: Σ of drops in left between consecutive readings in the window ÷ window hours; rises (resets) add nothing and split nothing. Unit: points per hour. Pool burn = Σ member burn × `planWeight`. Fewer than two readings in the window: unknown. Window is chosen on the screen (1 h, 3 h, 6 h; default 3 h) and passed by agents.
- **Projection.** Each member's left falls at its burn until 0 and returns to 100 at its reported `resetsAt`, then falls at the same burn ("future usage same as now"; other assumptions not built). After that reset the next one is unknown, so the member's line ends there; Fleet never guesses a reset time. The pool line is the weighted sum and ends where its first member line ends. Derived: **first empty** = earliest time a member reaches 0 before its own `resetsAt`; **pool empty** = earliest time the pool line reaches 0; **next reset** = earliest member `resetsAt` and its restore (weighted points it adds back). Each is a time, "not before the line ends", or unknown. Projection is a view of history, never a budget or a refusal.
- **Pace.** Per member and period: elapsed share e = 1 − (`resetsAt` − now) ÷ period length; ahead when pct > e × 100 + margin, under when pct < e × 100 − margin, else on. Margin is a setting, default 5 points.
- **Low.** Setting `lowPct` per subscription, compared with left in every period, default off. Below it the member shows "Low" and dispatch adds a warning; it never skips (that is `switchPct`). Unknown readings never show Low.
- **Dispatch** (built: `person_settings_get`/`person_settings_set`, `go/coordinator/person_settings.go`). Order stays the §6 order list. Setting `order: list | soonest_reset` on the director (person), default `list`. `soonest_reset` sorts ready candidates by earliest weekly `resetsAt` among those with weekly left above 0, so limit about to reset is used first; every skip rule stays. While it is on, the screen shows the terms warning on round-robin across accounts ([provider terms](#provider-terms)). Fleet never spreads load to stretch limits on its own. The same settings hold `pins`, the person's pinned sidebar sections in order ([nav rail](../design-system/controls/nav-rail.md)); a set request changes only the fields it names. An agent may set every field except `order`, which only a person sets.
- **Preferences** (built: the same `person_settings_get`/`person_settings_set`). The person's app preferences live in the same settings document, so they follow the person to every device and agents read and write them through the same operations: `views`, saved list views `{list, name, view}` (system presets such as Tasks "Running" are fixed in the app and not stored); `focus`, the focused project ids (`-` is no project; empty is every project), which the app applies as the project filter of every project-scoped surface that names no project itself (Tasks and Conversations lists and the Overview counts through `filter.projectId` of `task_page` and `sessions_list`; Results through `projectIds` of `artifact_list`; Overview questions and problems and Delivery through `projectIds` of `questions_list`, `executions_list` and `delivery_status`); `focusPresets`, saved focus selections `{name, projects}`; `ignored`, project ids the person ignores (OR-34): with an empty focus the app sends them as the server-side exclusion of the same surfaces (`filter.excludeProjectId` of `task_page`, `sessions_list` and `list_membership`, null for `-`; `excludeProjectIds` of `artifact_list`, `questions_list`, `executions_list` and `delivery_status`, with `-`; `artifact_list` also takes null), so work outside projects and in projects missing from the person's project list stays visible; a view whose URL names a project sends no exclusion and shows it; an agent's reads leave nothing out unless it passes the exclusion itself; the picker does not offer them, a newly ignored project leaves the focus, and `search` leaves them out for that person unless the query names the project exactly (`project:<id>`) or is a code jump (an agent's search sees every project); `widths`, column widths in px by key, merged by key, `0` removes a key; `rowPins`, pinned row ids by list name, merged by list name, `[]` clears a list; `navCollapsed`, the navigation collapsed to icons; `panels`, whether each side panel ([side panel](../design-system/controls/side-panel.md)) is open by panel key (`session-context`), merged by key, a key left out open, keys lower-case slugs, at most 64; `navCounters`, the view each navigation counter counts by section ([nav rail counters](../design-system/controls/nav-rail.md)): a system preset or saved view name of that list for Tasks, Conversations and Delivery, `Last 24 h` or `Offline` for Results and Hosts, `-` for no counter, an unnamed section its default; merged by section, `""` removes a choice; `nav_counts` reads every counter of the person (an agent: its director) in one call. Single items change without resending a list: `viewPut` / `viewDelete` (by list and name), `rowPin` `{list, id, pinned}` (all required), `focusPresetPut` / `focusPresetDelete`, `ignore` `{project, ignored}` (both required; an absent `pinned` or `ignored` is refused, never read as false); the server applies them to the stored copy under the person lock, so concurrent saves from devices and agents keep each other. Each changed field writes one `setting-change`. `lastViews` keeps each section's last list view (`/<id>?<query>`) so the navigation returns to it; it is saved when the person leaves a section and is not audited as a setting change. `listGroups` keeps the list groups whose collapse the person changed, by `<section>:<grouping>` (`tasks:state`, `delivery:stage`; a view context with defaults of its own adds `-<context>`, `delivery:stage-merged`; `<section>:pinned` holds the Pinned group as `pinned`): only groups that differ from the page default, so a key is collapsed where the default is open and open where the default is collapsed. It is merged by list, `[]` removes a list; keys are checked (section id, grouping slug, at most 256 group keys of at most 256 bytes without control characters per list (an empty key is a group too), at most 64 lists), saved debounced and when the person leaves the section or the tab hides, and not audited. `timezone` is the person's IANA time zone: the app writes it from the browser (`Intl`) when it differs from the stored one, so it follows the device in use; an agent's start instructions name its director's zone and ask for times in it, and say UTC when it is unknown (empty); `Local` and unknown names are refused.
- **Preference notifications.** A new `setting-change` carries its authoritative audit `settingTarget` through the existing authorized change feed: `person:<email>` names the person whose preferences changed, independently of the actor that wrote them. Other known targets do not reload personal preferences. Missing or null target metadata from older changes/servers, a resync, or identity/grant validation retains a conservative reread. Metadata is captured from the audit row in its source transaction, including deletion; it does not change feed authorization or expose rows outside the viewer's existing RLS scope. Reads still defer behind queued local preference writes and apply only to the current authorized generation.
- **PM agents** (built: trigger change kind `limits`, `go/coordinator/trigger_focus.go`). `subscription_limits {window?}` gains per harness and period `pool`, `burn`, `projection`, `pace`; a trigger treats "first empty before next reset" as a signal and may propose a refresh or `order: soonest_reset`, never set it.
- **Reuse.** History and latest readings read the existing events. Run cost and tokens stay in execution records and the work query; telemetry spans are not used. New: the period table, the Claude percent, `read_limits`, `source`, `planWeight`, `lowPct`, `order`, and the derived pool, burn, projection and pace.

### 9. Budgets

Not built beyond Lab: experiments have `budgets` (`go/coordinator/lab.go`).

```text
budget { id, scope: person | project | experiment | connection, scopeId,
         unit, limit, period?: day | week | month, action: warn | pause | stop,
         setBy, setAt }
```

- Units: `usd`, provider `credits`, `tokens`, `trials`, `wall_ms`. Lab `pipe_calls` and `pipe_credits` become `calls` and `credits` with the connection in `scopeId`.
- Spend: sum of `connection_cost` measurements and token totals over scope and period, each with basis (`measured`, `estimated`, `subscription`, `unavailable`) and age. Person budgets attribute subscription-run tokens and wall time to the holder recorded on the run. Work without a subscription uses its recorded director. A subscription with missing holder evidence has no person attribution. An unmeasurable unit shows "unverifiable".
- Default action: `warn` for person, project and connection scopes; Lab experiments keep `pause`; `stop` only when the owner sets it.
- Storage: a `budget` table; Lab's experiment `budgets` move into it with `scope = experiment`.
- Enforcement: the coordinator computes reached budgets; dispatch applies project budgets and each candidate subscription holder’s person budgets to agent runs; the gateway applies them to API calls from a flag in its snapshot ([fleet-connections.md](fleet-connections.md) §6) and keeps the last flags while the coordinator is down.
- **Ask for more** creates an `operator_decision` question with the budget ID; the owner's answer writes the new limit, audited with both people.

### 10. Files on a person's machine

- Built: a project's `artifact_locations` lists stores by host; retention rule changes need confirmation (`placement.confirmRule`).
- Not built: a location change shows a preview (what moves, what is deleted where) and needs the project holder's or owner's confirmation.
- Not built: a new project gets `pds18` in `artifact_locations` next to the holder's store by default, so nightly backups continue; the holder may drop it after the preview.
- Not built: an execution needing files on an offline store waits with "files on <host> (offline)" instead of expiring after `artifactRetryWindowMs`.

### 11. Repositories and delivery

- Built: per repository `integration.mode: pr | direct`.
- Not built: `delivery.access: deploy-key | bot-collaborator | holder-rights` per repository. Recommendation shown: deploy key plus `direct` in a person's organization with no bot; bot collaborator plus `pr` when reviews are wanted. The owner's GitHub and private GitLab keep today's path. Holder rights run on the holder's host with their own git login and need no Fleet-held credential.

### 12. Screens

Built from `packages/ui` only, per `docs/design-system/owner-rules.md`.

- Built: hosts list and stores list filtered by row-level security.
- Not built: **Limits** on the Hosts page (replaces the "Subscription limits" panel), dark theme first: one card per harness and period (left of capacity, next reset with its restore, first empty, pool empty, burn over the window) with a chart over a chosen range (default one week back and one week ahead, moved by Today and arrows), switchable between left and burn, recorded line to now and projected line after it with a step at each member's reset; under it a table per subscription with each period (left, bar, reset countdown, pace, Low mark, reading age and `source`), per-model weekly periods as their own columns, row Refresh. No combined score.
- Not built: **Subscriptions** (`/subscriptions`): holder, harness, plan, intake, reading with age and reset countdown, hosts, take rule, comment, terms warnings. **Hosts:** holder, intake, placement, secret rotation. **Task and execution:** directed by, taken from, connection, route decision. **Project settings:** order list, file locations with preview, repository delivery. **Budgets** with spend, basis, age and Ask for more.

## Agent access to the web app

Agents (the orchestrator, a PM, development workers in worktrees) open the deployed `https://fleet.ufobe.com` without the owner signing in. Fleet project-browser uses the existing `ufobe-site-agents` service token from the [coordinator secret store](../configuration.md#coding-execution). Standalone Orca and local smoke scripts use their existing local credential.

- **Access.** Application `Fleet` (`d96d8ee0-0150-4f70-85d5-ac9b88af12b1`, domain `fleet.ufobe.com`) has policy `site-agents` (`b0ee3b61-7777-4779-bc97-29e027cac7bb`, `non_identity`, precedence 2, include service token `e5e8fd24-42b1-44cf-8b48-056119b70056`) next to `Fleet people` (`55aff54c-e181-4a53-be03-d016a8290b8c`). Nothing else changed; the `/api/hosts/*` and `/v1/call` applications keep their own policies.
- **Guard.** A service-token JWT has no `email` claim; it has `common_name` (the token's client ID). The guard sends `X-Fleet-Person: <common_name>` when `email` is absent; a `common_name` with `@` is refused.
- **Person.** `people.json` has `{"email": "site-agents", "name": "Site agents", "roles": ["operator", "architect"], "accessCommonName": "<client ID>", "grants": [{"kind": "*", "id": "*"}]}`. The coordinator maps a header equal to an `accessCommonName` to that person. Each entry is checked as strictly as the first people loader: an e-mail (a bare name only with `accessCommonName`), roles a non-empty list of `operator`/`architect` or `viewer` alone, `owner` true or false, grants `[{kind: project, id}]` or `[{kind: "*"}]`, no other keys. A malformed entry in the file is left out and named in one open question while everyone else loads; `people_set` refuses it. The file is re-read when its mtime, size or inode changes. The value lives only in the deployed file, never in Git.
- **Rights.** Grant `{kind: "*"}` is owner-equivalent (`fullAccess` in [people.go](../../go/coordinator/people.go)): scope `*` and every owner check, including [Humans administration](#humans-administration): it reads the management roster (`people_list` with `manage`), adds, edits and revokes humans (`people_update`), retries edge rules (`people_access_sync`) and links people to Telegram (`telegram_person_set`, never the owner's link), through the same MCP tools as the web app. It never edits or removes the owner's row and never grants `owner` or the full-access grant. Only the owner replaces the whole list (`people_set`). It is a setting: the owner narrows it by replacing the grant with project grants or by removing roles.
- **Actor.** Every request is the person `site-agents`: audit `actor`, `setting-change`, `directedBy` and telemetry show `site-agents`, never the owner. `me` returns `owner: false`.
- **Orca browser.** Run `deploy/infrastructure/agent-browser-open.sh` from the project workspace on the credential host. It opens a fresh embedded tab directly at the production Fleet origin and verifies `me` is `site-agents`. Use the returned page ID with every subsequent Orca command. It uses the installed agent-browser origin-scoped `open --config` capability; a temporary 0600 config is deleted after navigation. Credentials stay out of command arguments and output. No proxy, personal profile or interactive login is needed. Close the tab when finished; rerun the helper after Orca restarts or authentication expires. The host token expires after one year; an authentication failure requires checking the host access setup, not bypassing Access. This helper targets local Orca only and requires Python 3 and the installed Orca CLI.
- **Standalone scripts.** Attach `CF-Access-Client-Id` and `CF-Access-Client-Secret` only in a context used for the exact Fleet production origin. Follow the redaction rules in [AGENTS.md](../../AGENTS.md#opening-the-deployed-web-app).
- **Managed runs.** Open the production origin through project-browser and close it after the check. See [AGENTS.md](../../AGENTS.md#opening-the-deployed-web-app).
- **Smoke check.** `deploy/infrastructure/agent-access-smoke.sh` opens `/`, `/tasks` and `/lab`, then the `/api/ops` reads `account_list`, `me` (is `site-agents`) and `project_list` (not empty).
- **Gap.** After a restart with a malformed `people.json`, the people come from the `person` rows, which have no `accessCommonName`; agents get 403 until the file is fixed.

## Wall viewer

A screen that shows [Live](../design-system/pages/live.md) on a wall (a TV) reads without anyone signed in and may change nothing.

- **Person.** A `people.json` entry with roles `["viewer"]` and no other role, project grants only (`{"kind": "project", "id": "*"}` for every project, or named projects), `owner` false. A full-access or personal Lab grant, or `viewer` next to another role, is refused like any malformed entry. Its credential is a Cloudflare Access service token of its own with `accessCommonName`, as [agent access](#agent-access-to-the-web-app) describes; the token is the owner's to issue.
- **Rights.** [`authorize`](../../go/coordinator/main.go) lets a viewer make GET requests (pages, the change stream, downloads) and the read operations (`read: true` in the contracts) and answers 403 `A viewer may only read` to everything else before it runs, long reads such as `telemetry_summary` included. Reads keep their own gates: an architect read is 403 for a viewer. Scope follows the grants (`project:*` is scope `*`, as for an architect).
- **What the wall reads.** `analytics_live_indices` (hourly charts), `hosts_list` (bands, `load` gauges, `runs` in slot order), `executions_list`, `executions_runners`, `delivery_status`, `executions_ci`, `spend_summary`, `task_page`, `changes_since` and the stream.

## Slices

Slices 1-4 land before any non-owner host joins.

| Slice | Content | State |
|---|---|---|
| 1 Identity | guard header, owner flag, `person`, actors | built |
| 2 Host secrets and trust | `host` rows, per-host secret, derived host, `maySee` | built |
| 3 Visibility | scope per transaction, holder clause, role tags | built |
| 4 Holder and director | subscription fields, `directed_by`, `requested_by`, take, removal of Claude 403s, `setting-change`, `acp` | built |
| 5 Alina's Mac | onboarding runbook, store, deploy key, file locations with preview | not built |
| 6 Dispatch | late choice, claim, route decision, intake and budget shape | see [implementation notes](#6-dispatch) |
| 6 Stall alerts | subscription stall Problems | built |
| 7 Readings | `limit_reading`, limits view | not built |
| 8 Simon's PC | WSL2 executor with Claude allowed | not built |

Tests: the smoke in `tests/trial`.

## Provider terms

Sources reviewed 2026-11-10; not legal advice. They drive the warnings above.

- **Provider-safe:** own subscription, own machines, unmodified vendor CLI, work the person directs; several machines and parallel agents are fine within weekly limits. The owner's agents may do tasks for another person's project under those conditions. The holder is recorded on the run and the subscriber's login stays on the host.
- **Risky:** two people on one subscription or pooled accounts in one hub (Anthropic and OpenAI no-sharing clauses); Fleet storing or relaying OAuth tokens (Anthropic forbids intermediating Claude.ai credentials); round-robin across accounts to beat limits; third-party proxies for Claude or Antigravity OAuth (Google treats any third-party access to Antigravity as a breach and has banned accounts); datacenter or VPN sign-ins (reported, not a rule).
- **Alternatives:** Claude Team or ChatGPT Business seats; per-person or per-project API keys with budgets ([fleet-connections.md](fleet-connections.md)).
- Codex: OpenAI documents copying `auth.json` to headless machines but recommends API keys for automation.

## Open points

- Q1: confirm `take.projects` ships empty for the owner's subscriptions, rather than "on for projects he has a grant on".
- Q2: Simon and the owner get the same take rule as the owner and nothing more until use shows a need.
- Q3: holder of API key connections: every key is the owner's today; a person's own key would use the same `holder`.
- Q4: delivery per forge: the GitHub bot user and the private GitLab path need a check of which credentials Fleet would hold.
- No Team or Business seats now; `kind` allows them later. No native Windows executor: Simon's PC uses WSL2.

## Project creation and initial access

An authenticated operator, including a Fleet PM acting for that person, may create a project and edit granted projects. Creation atomically records revocable initial membership for that directing person; existing fullAccess administrators can also see it. Architect alone is not fullAccess. Initial membership does not grant another project, host enrollment, connection administration or people administration.

Only the existing owner access administrator may revoke initial membership. Colleague grants remain explicit grants managed through `people_set`. Both sources are shown separately; revoking one leaves independently held explicit/fullAccess rights. Immutable `created_by` is audit, not access. Removing a person from the valid people list revokes initial memberships in the same projection transaction; re-adding that email does not restore them. Unchanged reloads preserve membership. Alias/case normalization uses the existing canonical email identity; account reuse without an observable identity change requires explicit revocation by the administrator.

Access changes invalidate the effective grants version and resynchronize open streams after commit. No project data or successful creation notification is published before its transaction commits.

### Own projectless PM sessions

An authenticated person may create and inspect their own projectless session and linked messages, executions and change history. `directedBy` is server-derived immutable authority; request payloads cannot supply it or foreign session/execution linkage. This is not visibility of all projectless rows, shared definitions or another person's conversations. Existing privileged visibility remains unchanged. A projectless execution may run on its directing person's own host or an already privileged trusted host; it cannot borrow a different ordinary holder's host.

Removing a person from the accepted identity list revokes their projectless-session access; re-adding that email does not restore revoked session access. Reconnect and open streams resolve current identity/access and invalidate cached data. Initial project membership and projectless-session ownership remain separate from broader architect/fullAccess authority.

## Humans administration

The Humans workspace and its agent operations manage the Fleet roster and direct email rules in the Cloudflare Access group `fleet-people`. Sign-in requires both Fleet authorization and edge admission. The management roster reads current group rules on load and refresh. The rule status describes direct group membership. Actual sign-in also depends on the Access application, identity provider and other rules.

`people_update` records the requested edge change and commits Fleet authorization before contacting Cloudflare. It records removal intent before changing the roster file so interrupted revocations are visible after restart. Revocation takes effect in Fleet when the roster change commits. Cloudflare sync edits the matching direct Include email rule, preserves other rules and reads back a changed group. Group membership applies at edge sign-in. Fleet immediately denies revoked identities even if they hold existing Cloudflare sessions. Provider failure or an interrupted request leaves the edge change visible for retry, including revocations whose Fleet row is already gone. `people_access_sync` retries against the current roster without changing Fleet grants. Sync attempts and outcomes appear in `setting_changes` under `people`. Whole-file replacement and external file edits remain roster maintenance paths. Use Humans to change both systems.

The Fleet owner and full-access identities (`site-agents`) can read the management roster, add or edit humans, or revoke their access; the audit records the acting identity. `me` answers `managesPeople` for them, and the web app opens System › People on it. An agent session acts under its current director's authority and the audit records both identities. Only the owner replaces the whole roster file. The owner and machine identities are read-only in this workspace. Human edits are versioned and preserve other rows, including private machine mappings. Effective access identifies owner authority, explicit project grants, and initial project membership separately. An architect may receive the all-projects grant without owner authority. Simon's approved roster entry is an architect with all-projects access and personal Lab. Alina's approved roster entry remains scoped to Dizign.

A personal Lab grant is independent of project membership and the architect role. Personal drafts belong to their author and may be submitted for an architect's review. An architect confirms the submitted variant and destination before publication. Publication adds or reuses a catalogue method backed by the selected shared pipeline and sets the project recommendation. It records no link to the private draft. The existing shared Lab remains architect-operated. Private trial execution, bots, conversations and custom pipeline definitions are planned separately; the personal draft and promotion flow only uses shared pipeline revisions.

### Coordinator configuration

On PDS18, the owner sets `FLEET_CLOUDFLARE_ACCESS_ACCOUNT_ID`, `FLEET_CLOUDFLARE_ACCESS_GROUP_ID` (the account-level `fleet-people` rule group UUID) and `FLEET_CLOUDFLARE_ACCESS_API_TOKEN_FILE` (an absolute path) in `/home/fleet/.config/fleet/coordinator.env`. Put the token alone in the named file (mode 0600, owned by the coordinator service user), then restart `fleet`. Scope the token to the Fleet Cloudflare account with Access Groups Write and a bounded expiry. The existing service reads these settings and release installation preserves them. Rotate the token in its host file and restart `fleet` to load it. Verify the Humans roster can read the intended group before adding or revoking a person.

When all three settings are unset, Humans gives manual Cloudflare instructions. Partial or invalid settings show a sync error and preserve the Fleet change for retry. Once enabled, make automated changes through Humans and coordinate any dashboard edit with the owner because Cloudflare replaces the group's rule list on update. Keep human admissions in direct email rules and manage owner or machine access separately.

### Provision the architect account

In Humans, add Simon with the owner-confirmed sign-in identity, Architect, all projects, and Personal Lab. Verify the row still identifies Alex as owner, Alina with the Dizign grant, and Site agents as a machine identity. Verify the direct email rule in Cloudflare Access. In manual mode, add the same email in Cloudflare first. Confirm actual sign-in as Simon, inspect the resulting project and Lab access, and verify that Simon cannot open Humans administration. No release installs environment-specific roster records or changes the edge policy.
