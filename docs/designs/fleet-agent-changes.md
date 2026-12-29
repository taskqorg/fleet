# Agent access and infrastructure changes

Proposal; one part is built: `host_read` on the coordinator's own host ([section 6.4](#64-host_read)). Owner request 2026-12-13 (T-FLT-982): agents should make access and infrastructure changes themselves, and the owner approves in Fleet instead of doing the change by hand. This page inventories what exists, names the gaps, and proposes the smallest additions. Owner decision D1 (2026-12-11) holds: no new service, table or poller where an existing loop owns the fact. Secrets never pass through an agent's context. Existing owners of the facts: [project access](fleet-project-access.md), [project apps](fleet-project-apps.md), [people and access](fleet-people-access.md), [connections](fleet-connections.md), [project publishing](../contracts/project-publishing.md).

Sources: operation table rows in `go/contract/ops_*_gen.go`, `go/coordinator/approvals.go`, `audit.go`, the `question` and `audit_log` tables read on 2026-12-14 (UTC) through the `fleet-postgres` grant. Not verified live: GitHub's behavior for App permission requests and the provider URLs below; each is marked "verify".

## 1. Inventory

Columns: **Auth** is the contract's caller rule (`owner`, `architect`, `person`, `project:<id>`, `holder:<x>`). **Agent** is the contract's exposure: `tool` is offered to agent runs, `bound:` is bound to the run's own session or project, `no` is never offered. An agent run acts for its director, so `tool` with Auth `owner` reaches the operation only when the director holds that role; a worker's director normally does not (observed in Q-FLT-1651: the worker had no write to project settings).

| Operation | Auth | Agent | What it changes | Approval record today |
|---|---|---|---|---|
| `approval_ask` | person | bound:session | Nothing itself: a card before a radical action | Question with `data.approval {action, what, where, version, rollback}`; answer, answerer and time in `question`; owner-only actions: `keys`, `access`, `app`, `money` |
| `access_grant_ask` | person | tool | Asks a DB or files grant | Card `action: access` (owner only), grant state and `audit()` rows |
| `access_grant_check` | person | tool | Re-probes a grant | `audit()` on the grant |
| `access_grant_revoke` | owner | tool | Removes a grant on server and PDS18 | `audit()` on the grant |
| `access_grant_people` | owner | tool | Grant audience | `audit()` (`people`, `groups`) |
| `access_server_add` | owner | tool | Records a server, pins its host key; `moved` takes a new address or key and stops its grants until the check | `audit()` (`access-server`, `access-grant`) |
| `access_server_move_ask` | person | tool | Asks the owner to move a server; nothing moves before Approve | question and `audit()` of the move |
| `access_onboard` | person | tool | Starts key or login onboarding | Opens a key request card |
| `connections_key_request` | architect | tool | Asks for a key value | Question kind `secret`; answer is `{connection, fingerprint, state}` only |
| `connections_key_add` | owner | no | Stores a key value | `audit()` key row with fingerprint |
| `connections_set_access` | holder:connection | tool | Who may use a connection | `setting-change` |
| `connections_set_tools` | owner | tool | Provider tools granted | `setting-change` |
| `connections_token_create` | owner | no | Personal token, value shown once | `audit()` |
| `project_update` | project:projectId | bound:project | A new project revision, including `integration.*` | Revision plus `setting-change` |
| `project_app_ask` | project:projectId | tool | Asks an app | Card `action: app` (owner only) |
| `project_app_set`, `_rotate`, `_revoke` | owner | tool | Active app settings and keys | `setting-change` |
| `project_app_key_take` | person | tool | One-time key hand-out | `taken_at` |
| `apps_edge_setup` | person | tool | Cloudflare service token and Access policy, by the coordinator's Cloudflare token | Card, then `audit()` per step |
| `service_grant_ask`, `_maintain` | project / owner | bound / tool | Machine grant on the Fleet Access app | Card, `audit()`, provider readback |
| `people_update` | owner (full access ok) | tool | Roster, Cloudflare Access result reported apart | `audit()` (`people`) |
| `account_update` | holder:account | tool | Subscription pause, switch, take | `audit()` (`account`) |
| `hosts_register`, `hosts_rotate_secret` | owner | no | Host secrets | `audit()` |
| `setting_changes` | person | tool | Reads `setting-change` rows (before and after) | It is the read side |
| `publishing_*` (publish, review, merge, `rerun_failed`, `publishing_report_blocker`) | task-bound | tool | Branch, PR, merge, CI rerun by the publisher App | `audit()` target `publishing`, `publishing-ci` |

What this gives. Writes already have one record, `audit_log` (`target, field, previous, value, actor, on_behalf_of, at`), written only through `audit()`, with the acting execution and its director. A card already has one shape: a `question` of class `owner_action` with the exact scope in `data.approval`, answered only by an approver, and never by the asking conversation (`requireIndependentJudge`). `setting_changes` shows before and after. Nothing here is missing as storage.

What it lacks:

- `approval_ask` is a gate in front of an action the agent then does itself. It does not apply a change on approval, so the approver must be the actor or the agent needs its own grant. It records no diff, expiry or readback, and its `what` and `where` are free text.
- Settings writes (`project_update`, `connections_set_access`) are immediate for whoever holds the role. A worker without the role cannot propose one for approval. Q-FLT-1651(b) stalled here.
- No operation reaches a provider where the person must act, and none carries a link, exact values and a readback. Q-FLT-1651(a) and Q-FLT-1615 stalled here.
- No route runs a fixed, audited recipe as root on a server that is not a project data server. Q-FLT-1649 stalled here. The provisioner covers only `fleet-provision` recipes.

## 2. Changes done by hand in the last 14 days

Source: `question` rows of class `owner_action` asked since 2026-12-08, 90 of them; about half are generic delivery-recovery cards (rebase, take over a draft, `no eligible route`) that Fleet withdrew or the owner answered with a delivery choice. Those are not access or infrastructure changes and are out of scope. The rest:

| Kind of change | Examples (question) | Done by | Tool exists? |
|---|---|---|---|
| GitHub App permission and installation approval | Q-FLT-1615 (Self-hosted runners read, reader App, installation 192198276); Q-FLT-1651 (Actions read and write, publisher App, installation 186749078) | Owner in GitHub settings | No |
| Project integration setting | Q-FLT-1651(b) `integration.ciRerun.workflowBlobSha` (no longer a setting: the publisher compares the workflow file itself) | Person with project write | `project_update` exists; the worker had no role |
| GitHub key replaced | Q-ALL-1569, Q-FLT-1603, Q-FCNR-1 | Owner pasted a key | Yes: `connections_key_request` (works; keep) |
| Root run on the CI guest | Q-FLT-1649, Q-FLT-1645 (`pool.sh 4`, T-FLT-972) | Guest administrator | No |
| Read evidence on PDS18 (journal, script hash, mounts, disk, DB count) | Q-FLT-1648, Q-ALL-1570, Q-ALL-1466, Q-FLT-1333 | PDS18 operator | No; only DB reads exist (`fleet-postgres`) |
| Credentials installed on a host | Q-FLT-1355 (`gradus-gitlab` SSH key and `glab` token on windows) | Owner on the host | No (secret; part is class c) |
| Subscription sign-in | Q-ALL-1568, Q-FLT-1410, Q-ALL-1506 | Owner in System › Access | OAuth consent; person required |
| Browser site access grant | Q-CBZ-410, Q-CBZ-412, Q-CBZ-466 | Owner in the protected credential store | Intent in project settings; credential install is by hand |
| DB write or read grant | Q-CBZ-467, Q-CBZ-468, Q-FLT-1589 | Owner approved a card | Yes: `access_grant_ask` (works) |
| Roster role, subscription pause | 12-13 `people_update`, `account_update` by `site-agents` | Coordinator through Fleet ops | Yes; seconds |
| Server package on a native worker | Q-CBZ-419 (Bun 1.3.13 in pds18-native runs) | Operator | No |
| Operator-only task operations (resume, link dependency, reopen) | Q-FLT-1353, Q-FLT-1364, Q-FLT-1539 | Owner or PM | Ops exist; callers lacked the role |
| GitHub runner groups, Cloudflare Access, DNS | No owner_action question in these 14 days; the task text names them | Unknown from the records | `apps_edge_setup` and `service_grant_*` cover part of Cloudflare |

The audit log of the same 14 days shows two writers beside the coordinator's own passes: `site-agents` (people, accounts, connections access and tools, host keys) and agent executions (project and definition revisions, connection keys). So the pattern is already in use: an operator-grade actor applies, the log keeps the actor. What is missing is the same for a worker, with the owner's approval in between.

## 3. Can a tool do it?

| Change | API? | Result |
|---|---|---|
| GitHub App permission change | No (verify): permissions are edited only in the App settings page; the page asks the signed-in person for sudo confirmation | Person required |
| Approving the permission update on an installation | No (verify): the installation owner accepts in the installation's settings page | Person required |
| Reading the result | Yes: `GET /app/installations/{id}` with the App JWT answers the installation's current `permissions`; the gateway already mints that JWT and already compares permissions | Readback possible with no person |
| GitHub runner groups | Yes (verify scope): org runner-group REST with an `admin:org` token | Tool possible; token is owner-class |
| Project integration settings, roster, subscription, connection access | Yes: Fleet's own operations | Tool possible; approval needed |
| Cloudflare Access applications, policies, service tokens, DNS | Yes: Cloudflare API with the coordinator's token (`apps_edge_setup` is the pattern) | Tool possible; scope of token to extend by owner once |
| Root run on a server or guest | Yes by SSH recipe; the provisioner pattern (restricted `command=`, fixed argument checks) fits | Tool possible after one owner enrollment of the guest |
| Server packages | Same as root run: a fixed recipe per package | Tool possible, narrow allow-list |
| Subscription sign-in | OAuth consent in the browser | Person required |
| Secrets (keys, SSH keys, tokens) | The value is the thing the agent must not see | Owner pastes into Fleet; existing `connections_key_*` path |

### Shortest hand-off where a person is required

One card, one click away, and the agent continues without a second question. The card is a question of class `owner_action` whose `data` holds a typed `ownerStep`:

- `link`: the exact page (GitHub App permissions: `https://github.com/organizations/<org>/settings/apps/<slug>/permissions`; installation approval: `https://github.com/organizations/<org>/settings/installations/<id>`; verify both on first use).
- `values`: the exact fields to set, copyable, such as `Repository permissions › Actions: Read and write`, and "keep the existing permissions". Never a secret.
- `readback`: a named, existing read and the expected value, such as `github-installation-permissions(186749078).actions == write`. Fleet evaluates it on the loop that already observes the fact (the gateway's installation read, a host check, a publisher readiness check). When it matches, Fleet answers the card as done, records the observed value in `audit()`, and wakes the asking session. A mismatch after the person says "done" leaves the card open and shows the observed value next to the expected one. The agent's wait is on that one card; it never asks again.
- `expiresAt`: past it, the card withdraws and the agent is woken with `expired`.

No poller is added: the readback runs in the work kit queue or observation pass that owns that fact. The question table already stores `data`, state and answerer; `audit_log` stores `previous` and `value`.

## 4. Safety classes

An agent never approves a change that raises its own access, and never answers a card it asked ([`requireIndependentJudge`](../../go/coordinator/approvals.go)). Fleet decides the class from the change kind, not from the agent's wording: a registry in code names, per kind, the class and the readback.

| Class | Rule | Examples |
|---|---|---|
| a. Agent alone | Reversible, inside the run's own project grant, readback proves it, no new authority for anyone | Re-probe a grant (`access_grant_check`); read a project setting; dev-only settings of its own project that `settings.risks` rates `free`; read-only evidence recipes (journal tail, file hash, mount list) on enrolled hosts |
| b. Owner approval in Fleet, then Fleet applies | Changes shared state or others' access but is reversible and has a readback; the approval card shows the diff; Fleet applies it as the approver and reads it back | `integration.*` project settings; roster role change; subscription pause, switch or take; connection `access` and `tools`; a new DB or files grant (today's card); a fixed root recipe on an enrolled guest; Cloudflare Access policy or DNS record through the coordinator's token; GitHub runner group membership |
| c. Only the owner, never through an agent's hands | Secrets, money, authority of agents, or anything that bypasses a check | Key values; machine tokens; `hosts_register` and secret rotation; budget raises; merges that bypass required checks; changing `settings.risks`, `settings.approvals` or the owner-only list; any change that widens the asking agent's own grants, roles or approvers; GitHub App permission changes and installation approval (provider demands the person) |

Rules that make the classes hold:

- A kind is raised to class c when the diff widens the asker's own authority (its project's grants, its connection access, its role, or the approver list). Fleet computes that from the before and after of the change, not from the agent's claim.
- The approver of class b must be a person with the project role the kind names, and not the director chain of the asking execution when that chain includes the person's own agent acting on the same change. The existing independence check covers the session; this adds the director chain.
- A change is applied for exactly the card's diff. A different diff is a different card (the same rule `approval_ask` uses).
- The card's approval expires. An answer after `expiresAt` is refused with 409.
- Secrets never enter the card or the agent's context: values stay in `connections_key_*` and in the host's own files; the card names a fingerprint.

## 5. Approval record

One record per change, built on what exists.

- **Request and approval**: the `question` row (class `owner_action`, `data.approval` extended). It already stores who asked (`asked_by`, the execution), the session, the project, `asked_at`, `answer`, `answered_by`, `answered_at` and `state`. Extend `data.approval` with: `kind`, `target`, `diff` (`[{path, before, after}]` computed by Fleet at ask time), `expiresAt`, `rollback` (the inverse change, computed from `before`), `readback` (the named read and expected value).
- **Apply and readback**: `audit_log` rows through `audit()`: `previous`, `value`, `actor` (the coordinator pass or the approver), `on_behalf_of` (the asking director), plus an `applied-from` field naming the question code and a `readback` row with the observed value and time. `setting_changes` already lists them.
- **Rollback**: the stored inverse, run as a new card of the same kind only when the readback failed or the owner asks; the first apply never rolls back silently. `setting_changes` shows the before value, so a person can also revert by hand.
- **Where shown**: the card in Needs you, on its task and in the asking conversation (as today); the change in project History through the existing change stream; `setting_changes {target}` for the diff history. No new screen.

What `approval_ask`, `setting_changes` and the audit log lack for this, in one list: typed `kind` and a computed diff; apply-on-approval; expiry; stored readback; an inverse. Everything else is reused. No new table: the additions are JSON fields in `question.data` and new field names in `audit_log`.

## 6. Build first, in order

All five are one mechanism, `change_ask`, with four executors. Each tool is the agent-facing form: `change_ask {requestId, kind, target, set, reason}`. Fleet answers the card's state like `approval_ask` and reads it with the same `requestId`.

1. **`change_ask` for Fleet settings (executor: Fleet operation).** The card shows the diff of the setting; on approval Fleet calls `project_update`, `people_update`, `account_update`, `connections_set_access` or `connections_set_tools` as the approver and reads the value back. Removes: Q-FLT-1651(b) (`workflowBlobSha`, which is no longer a setting), the operator-only task operations (Q-FLT-1353, Q-FLT-1364, Q-FLT-1539), the 12-13 roster and subscription changes that waited on the coordinator.
2. **`change_ask` with `ownerStep` (executor: a person, with link, values and readback).** The typed card of section 3, first for GitHub App permission and installation approval, with the installation-permissions readback; then runner groups when the token is not owner-class, subscription sign-in (readback: the account check passes) and the browser site-access grant. Removes: Q-FLT-1651(a), Q-FLT-1615, Q-ALL-1568, Q-FLT-1410, Q-ALL-1506, Q-CBZ-410, Q-CBZ-412, Q-CBZ-466.
3. **`change_ask` for a host recipe (executor: the provisioner on an enrolled guest).** Enroll the CI guest and PDS18's operator account once as an access server; each recipe is a fixed, strictly validated command on the allow-list (`ci-pool <n>` for `pool.sh`, `pkg-install <name>` for an allow-listed package). Removes: Q-FLT-1649, Q-FLT-1645 (T-FLT-972), Q-CBZ-419.
4. **`host_read` (class a).** Read-only recipes; no card; each call is audited. Built for the coordinator's own host, [below](#64-host_read). Not built: the provisioner recipes on an enrolled host (`sha256 <path>`, `mounts`, `disk`) with redacted output stored as a task artifact. Removes: Q-FLT-1648, Q-ALL-1570, Q-ALL-1466, Q-FLT-1333.
5. **`change_ask` for a provider API (executor: the coordinator with a held provider token).** GitHub runner groups and Cloudflare Access and DNS records, using a narrow token held in the secret directory the way `apps_edge_setup` holds Cloudflare's; the agent sees the diff and the readback, never the token. Removes: the runner-group and Cloudflare/DNS hand steps the task names (no owner_action question for them in these 14 days, so this is last).

Two stalls that no tool removes, by design: the key paste (`connections_key_request` already minimizes it) and the host credential install of Q-FLT-1355 (secret material, class c).

### 6.4 `host_read`

Owner decision 2026-12-14: an agent proves a delivery that needs the coordinator's log or PostgreSQL activity through a Fleet tool that answers numbers only. The owner replaced its rule for logs on 2026-12-24: agents, outside agents included, read the logs of named services through [server commands](fleet-project-access.md#server-commands), recorded per call. `host_read` keeps answering numbers only and stays closed to outside agents. Still in force: no root on a host, `fleet-agent` does not join `systemd-journal`, and no database role gets `pg_read_all_stats` or `pg_monitor`. The coordinator needs no new right: it reads the journal of its own systemd unit as its own Linux user, and its own database role sees the query text of its own sessions in `pg_stat_activity`.

`host_read {recipe, …}` ([`host_read.go`](../../go/coordinator/host_read.go)) has two recipes. The reply never carries a log line or query text.

- **`journal-counts {pattern, from, to?}`.** `pattern` is an id of the fixed list in code (`hostReadPatterns`); each id names one literal substring. A free string is refused, because guessing strings would let an agent probe the log. Adding a pattern is a reviewed code change. `from` and `to` are epoch milliseconds (UTC); `to` defaults to now, must not be in the future, and the window is at most 24 hours. The reply has the first and last journal timestamp seen in the window (the covered part), the line count, the matching line count, and both counts per 10-minute bucket aligned to the UTC clock.
- **`db-activity`.** One sample of the coordinator role's sessions in the coordinator's database: the sample time, the sessions, the active ones, and for each matcher of the fixed list in code (`hostReadMatchers`) the active queries and the age in seconds of the oldest. A matcher names one typed query of `go/coordinator/queries`.

| Pattern id | Literal |
|---|---|
| `context-deadline-exceeded` | `context deadline exceeded` |
| `managed-account-row-lock` | `could not obtain lock on row in relation "managed_account"` |

| Matcher id | Query |
|---|---|
| `work-stalls-view` | `WorkStallsView` |

**State.** `state` is `ok` or `unavailable` with a `reason`; an unavailable reply has no counts. The journal is unavailable when the coordinator does not run on Linux as a systemd unit, `journalctl` is missing, fails or exceeds its time limit, or the window holds no line of the unit: zero lines prove no coverage, so they are never answered as zero matches. The activity sample is unavailable when a session's query text is hidden from the role.

**Authority.** The existing model decides ([project access](fleet-project-access.md#fleets-own-database)): the coordinator installation belongs to project `fleet`. A person calls it with full access (the owner). An agent execution calls it when the execution's own project is `fleet` and its director sees that project; this covers verification runs and project agents alike. An outside agent connection and any other project's run get 403. Every admitted call writes one `audit_log` row before it reads (target `coordinator:host-read`, field the recipe, value the arguments, project `fleet`, actor the execution or the person).

**Not built.** A windowed activity mode backed by periodic samples (to prove "no `WorkStallsView` query older than 2 s for an hour" from one call); until then a verifier samples repeatedly. The CI guest is out of scope.

## 7. Decisions that are the owner's

1. **Adopt one `change_ask` mechanism, extending `approval_ask`, over separate tools per kind.** Recommended: adopt. Plus: one card, one record, one readback rule. Minus: a bigger first change than a single new op. Alternative: one tool per kind; recommended against, it repeats the card logic six times.
2. **Fleet applies a class b change as the approver on approval.** Recommended: yes, for the registry's kinds only. Plus: the agent needs no role of its own. Minus: the approval is the whole authority; a wrong diff is an owner error, so the diff must be exact. Alternative: the agent applies after approval with a short-lived grant; recommended against, it adds a grant to expire.
3. **Class c list.** Recommended: exactly section 4 (keys, money, host secrets, risks and approvers, widening the asker, App permissions). Add or remove kinds later through the same card with the owner as sole approver.
4. **Who may approve class b.** Recommended: the owner plus people named in `settings.approvals` for that kind, never an agent, never the asker's director chain. Today's default also lets a project operator approve; for class b recommended: restrict to the owner until the first month's records show no misuse.
5. **A coordinator-held admin token for providers** (item 5 of the build list). Recommended: not yet. It puts `admin:org` class authority on PDS18; build items 1 to 4 first and decide with the evidence of how often runner groups and DNS actually change.
6. **Approval expiry.** No number is proposed (the owner sets it, as for grants today, `expires_at`). Recommended: a default only if the owner names one; until then a card has none and the agent's wait ends when the card withdraws.

## 8. Not covered

- Live GitHub behavior of permission requests, the exact settings URLs, and the installation read shape are marked verify and are not checked here.
- Per-operation reachability for a worker was read from the contract and one observed refusal (Q-FLT-1651); each operation's real gate is a code check this page did not enumerate.
- No access, setting or permission was changed for this proposal.
