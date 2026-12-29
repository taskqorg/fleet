# Project resource access

One standard for giving Fleet agents access to a project's own resources: its production database (MySQL or PostgreSQL), files on the project's servers, and the state and logs of its services there. Every project goes through the same steps, so access is never set up by hand: a server is enrolled once, a grant is asked, the owner approves it once, Fleet's provisioner applies a fixed recipe on the server, and a probe proves that reading works and writing fails. Agents and people use the same operations ([agentic first](../../fleet.md#principles)). Code in `go/coordinator`: `access_grants.go` (operations, card), `access_states.go` (grant states), `access_work.go` (the provisioner's queue), `access_provision.go` and `access_ssh.go` (SSH work), and `fleet-provision.sh`, the server side, embedded in the coordinator for enrollment and updates.

[API connections](fleet-connections.md) reach HTTP providers with keys. Server resource grants use SSH. [Server grants](#server-commands) run named commands on a server. [YouTrack grants](#outside-agent-youtrack-access) use the project's existing connection. [Site grants](#outside-agent-site-operations) run a site's catalog operations through its `project-http` connection.

## Agent Site Access

The optional `agentSiteAccess` project setting carries only intent. In `web` mode each target declares a stable ID,
canonical HTTPS origin, `verify_read_only` or `operator` scope, project roles, authentication kind, and a same-origin
readiness probe. Target IDs are unique within a project. Targets can share an origin and scope, including when
they represent different principals. Authenticated probes assert the application identity. Only GET, HEAD, and
owner-approved read-only POST probes are permitted. A run can select an eligible target by `siteTargetId`.
Without an explicit selection, Fleet uses an eligible `defaultTargetId` or the sole eligible target. If several
targets are eligible and there is no eligible default, Fleet requires an explicit selection.
Explicit `not_a_web_app` is quiet. Without the setting, applicability is unknown and produces no site-access attention.

A project revision cannot authorize credentials. The owner grants the exact target, scope and role/profile bindings in
the coordinator's protected credential store. A read-only target requires a site-enforced read-only principal or policy.
Host observations are scoped to the project, target and authority generation. Rotation, expiry, loss of an eligible host
or a changed binding invalidates its older observations. A run must be eligible on its own host. Browser permissions
are checked again when used.

`project_context`, `project_detail`, `project_view` and `project_readiness` share the [project readiness](../contracts/execution-and-dispatch.md#project-readiness) answer.
`project_readiness {mode: "status"}` reads stored evidence and starts no jobs. Its default mode still queues the
environment checks. `projects_view` exposes a summary. Credential values, credential paths and raw probe responses
stay private. Declared site gaps use one passive Problem per target until the
target recovers or ceases to apply. Project setup readiness does not substitute for live task verification.

See [configuration and cutover](../configuration.md#agent-site-access-configuration) for the owner-managed store.

An access approval either starts Fleet's authorized provisioner or states the exact owner-only installation
step in the original question. Keep installation and readiness in the existing Problem until verified, with
no second owner question for the same grant.

For the owner-managed browser store, declare the intended targets first. The Problem owner bot uses
`problem_escalate` with `kind: "authority"` and `siteAccessTargets` set to those target IDs. Fleet renders the
approved scope in that question. An open request for the same target
configuration and role bindings covers retries and overlapping requests. So does an approval while the grants of the
requested targets are in force; otherwise a request makes a new question. Submit only newly
requested targets. A declined or withdrawn question leaves the scope available for a new decision.
Telegram opens the same Fleet question so the owner sees the complete text before answering.

**The approval is the grant.** When the owner, in person, approves the question, the same transaction writes one
`access_grant` row per target (kind `site`, `payload.siteKey`: the hash of project, target and role bindings). It
serves a target that needs no credential and a `cloudflare_access` target. No file is written. The row names no people
and no operations, so `site_call` never uses it. The answer is refused when the target, its roles or its grant changed
after the question. A new approval of a target revokes its earlier row.

- **Own token per site.** A `cloudflare_access` target needs a Cloudflare Access service token of its own in
  `project-browser/<project>.<target>.access.json` (`clientId`, `clientSecret`, mode 0600). Without it the question is
  refused with the file's name. The account that opens Fleet itself (`site-agents.json`) serves only Fleet's own site,
  and its client ID in a site's file is refused. So is a token when `site-agents.json` cannot be read to compare. A
  question or approval is also refused when another target's token or grant file holds the same client ID, or one of those files cannot be read.
- **What the owner reads.** For each site: the address, whether runs may act or are to only look, how they sign in, and
  that there is no end date. Fleet cannot prove that a site enforces reading only, so the question says "not enforced
  by the site".
- **Taking it back.** The owner revokes the row under Access in the project's setup (`access_grant_revoke`). New passes
  and new requests of running browsers stop at once. A pass already handed out ends within 24 hours.

**A grant file stays the owner's.** Where `<project>.<target>.grant.json` exists, it alone decides and Fleet never
changes it; the question says that it exists. A `verification_header` target always needs that file. For these the
question gives the coordinator host, file, fields and readiness check, and approval records consent only.

**One question for several projects.** A person with access to all of them names the other projects' targets as
`<project>/<target>` in `siteAccessTargets`. A run asks for its own project only.

### Site passes

Owner decision of 2026-12-24: Fleet signs in to a declared site, and a script or agent on an owner-held host gets a pass for that one site. A pass lasts 24 hours and renews itself. The site's key stays on the coordinator.

- **Command.** `fleet-executor site-pass <project> <target> --out <file>` writes a Playwright `storageState` file with mode 0600; `--curl` writes a cookie file for `curl -b`. It prints the origin, until when the pass is valid and what to do when the site still asks to sign in, never the pass itself. On an installed host the program is `~/releases/current/fleet-executor`.
- **Every run calls it first.** The pass is kept in `~/.config/fleet/site-pass` and answers at once during the first half of its life; once an hour the command confirms it with Fleet, so a changed site or a withdrawn grant reaches the host within the hour. After half its life the command asks the coordinator for a new one, so a pass handed out has at least 12 hours left with a 24-hour session. While Fleet or the site cannot answer, or an edge page answers instead of Fleet, a kept pass that is still valid goes on; only a refusal from Fleet itself ends it. A silent Fleet then costs one wait of 5 seconds, and the command asks again after 5 minutes. A long script that lands on a sign-in page calls the command once with `--renew`, loads the pass and repeats that one request.
- **Who gets one.** A host the Fleet owner holds, listed in the project's environments, for a project whose `execution.tools` has `browser`. The host's Fleet secret proves the host. A Fleet run cannot read that secret and uses project-browser.
- **Sign-in.** Only a `cloudflare_access` target gives a session. The coordinator makes the target's readiness request with the grant's credential, follows no redirect, checks the expected identity and takes the host-only `CF_Authorization` cookie. When that page is open to everyone, Access sets no cookie there: after the check passed, the coordinator makes one GET to the root of the same origin with the same credential and takes only the cookie from it. A root that answers 429 or 5xx without a cookie proves nothing about the credential: the host keeps its pass and asks again later. The cookie has no domain attribute, so no browser or curl sends it to another host. Its life is the session duration of the site's Access policy for service tokens, read from the cookie's own token; a grant's `expiresAt` ends the pass earlier.
- **Other targets.** A `none` target needs no pass. A `verification_header` target has no session: the header itself is the key, so the command refuses and names project-browser and `site_call`.
- **Change and revocation.** The coordinator keeps the last pass of a target in memory with its grant generation. A changed grant, credential or target signs in again; a missing or invalid grant gives no pass. A session already handed out lives until it ends; to end it at once, revoke the Access session in Cloudflare.
- **Record.** Each issue is an audit row on `site:<project>/<target>` with the host, its holder, the origin and the end. A kept pass used again on the host is not a new issue. The server span of a machine login's request says in `fleet.site_pass` whether its Access token is a pass this coordinator issued since its start (`issued`), another one (`other`) or `absent`; the token itself is recorded nowhere.
- **Host checks.** A host that checks a target without a run gets no credential either: the coordinator signs in and answers the reason code, and the host adds that its browser starts. A `cloudflare_access` target counts as verified only when that sign-in set the session cookie, so a dead credential shows here even when the readiness page is open; the launch check of a run reads the readiness page only, because its browser sends the credential itself. Only a run that holds the target receives the credential, in its executor.
- **Refusals** read `No pass for project <id>, target <id>: <cause>. Next: <step>.`
- **Fleet's own site.** Project `fleet` has the built-in target `web` from `project-browser/site-agents.json`. It stands while the project declares no `agentSiteAccess`, or only [restricted verification targets](#restricted-fleet-verification-target) and the [screenshot policy](../contracts/managed-browser.md#site-access-grants) of `web`. Any other declaration replaces it.

Code: `go/coordinator/project_site_pass.go`, `go/executor/site_pass.go`.

### Restricted Fleet verification target

A check that needs a Fleet viewer uses its own target and identity. The `web` target signs in as `site-agents`, which has full access also in a read-only session. A run's `role` picks its profile; the rights on the site are those of the identity that signs in.

Project `fleet` keeps everything else as without a declaration while every declared target has `explicitSessionOnly: true`, none has the ID `web` and a `screenshots` setting, if any, names `web`. Then `web`, the browser of runs that name no target and the delivery checks do not change. A run that named a target never falls back to that browser: without a valid grant it has no sign-in, also after the grant is revoked or the declaration removed. Until the target exists, `session_start` answers 409 `target_not_declared`.

**Provide** (the Fleet owner, or a person with the named right):

First, every host of project `fleet` runs a release with this rule: an older executor takes its browser away from all Fleet runs as soon as the target or the `screenshots` setting is saved.

1. `service_grant_ask` with a `fleet-machine-…` name, `role: "viewer"` and `projectIds: ["fleet"]`; approve it. The name is the identity the site answers. See [machine service access](#machine-service-access).
2. Take the client ID and secret once. On the coordinator write `project-browser/fleet.<target>.access.json` (`clientId`, `clientSecret`, mode 0600). Do not use the `site-agents` pair.
3. A person adds to project `fleet` in `agentSiteAccess` (mode `web`): `id` (not `web`), `origin` `https://fleet.ufobe.com`, `roles` `["worker"]`, `scope` `verify_read_only`, `authKind` `cloudflare_access`, `explicitSessionOnly` true, `expectedIdentity` the grant name, `probe` `POST /api/ops/me`, status 200, field `email`.
4. The Problem owner bot calls `problem_escalate` with `kind: "authority"` and `siteAccessTargets: ["<target>"]`; the owner approves.
5. Start a task-linked session with `role: "worker"`, `access: "read"`, `branch: false` and `siteTargetId` set to the target. In it, `project_context` shows `siteAccess.forCaller` available. In the browser check that `/api/ops/me` answers the grant name with `owner: false` and role `viewer`, that Live loads, and that `people_list` with `manage: true` answers 403. A redirect or an edge error proves nothing.

**Take back:** revoke the site row (`access_grant_revoke`), a person removes the target, delete the access file, and revoke the machine grant (`service_grant_revoke`). Each step alone stops new sign-ins of the target; the last one also ends the identity.

## Machine service access

A managed machine grant binds one Fleet person to one Cloudflare service token of 8760 hours and one exact Service Auth policy on the existing `fleet.ufobe.com` Access application. Use `service_grant_ask` with the `fleet-machine-…` name, a stable request ID, a reason and the project that owns the approval conversation. Explicit `role` is `operator` or `viewer`. Use `projectIds` for named projects or `allProjects: true` for every project, including Fleet and projects created later. The approval names the exact role, projects, authority and revocation path. Approval requires the Fleet owner grant. The approval records consent to provision the credential in its private store.

Fleet creates and verifies the token and its exact policy using the existing protected Cloudflare account authority. Successful readback enables the Fleet roster binding, with the service token's verified common name. Changes in account, application, policy, token or effective Fleet binding remain visible. Fleet records commitment to send at the provider boundary. An interrupted job that never reached that boundary can recover on its next claim. The enrollment tag identifies the token and a private, reserved policy name ties readback to that dispatch. Once Fleet records the dispatch, an uncertain create stays pending until definitive provider evidence settles it. Fleet can recognize a late object during revocation without repeating the create. Before deletion it reads each found object by ID and verifies its exact ownership and binding. The hourly work kit rechecks grants and renews verified bindings within 30 days of expiry. The owner can request renewal in System › Access. Fleet confirms a renewal by provider readback with the same policy, token, client ID and secret version where available.

System › Access shows role, scope, expiry, last provider use and enrollment state. When the designated machine secret store and installer are ready, the Fleet owner takes the client ID and secret there once. The coordinator keeps the pending credential in its private secret directory until transfer. The database records only nonsecret metadata and consumption. Reconciliation confirms removal of the pending file and reports cleanup failures. A second take returns 409, including after an uncertain delivery. Treat missing credentials as a recovery issue and revoke and re-enroll. Keep credential values out of chat, repository history, logs, artifacts and browser persistence.

A machine identifies itself at Access with the client-ID and client-secret headers on each Fleet API call. It uses the Fleet origin for writes. A live authenticated call proves credential installation, while Cloudflare's last-use timestamp shows provider activity. Use [machine PM authority](fleet-people-access.md#machine-pm-authority) for allowed operations. In production, verify scoped task and conversation work, explicit refusals, anonymous Access denial and the reported grant state. An agent run started through this connection uses the [agent tool boundary](fleet-pm-agent.md#1-rights-director-never-the-profile) at execution time. Project connections and publishing still require their own grants and execution evidence.

An external PM can use [`fleet-watch`](../../go/watch/README.md) to read one page of its scoped `changes_since` feed. The caller owns scheduling, deciding whether changes need attention, and checkpointing Fleet's cursor after it processes the page. A `resync` reply requires the caller to reread its current Fleet scope before it checkpoints the replacement cursor.

Revoke the exact identity in System › Access. Fleet removes its roster authority immediately, revokes its managed run credentials and queues cleanup of its exact Cloudflare policy and token. A cleanup error leaves Fleet access revoked. After cleanup the owner opens Restore and approves the previous role and scope in one confirmation. Fleet records a new approval and provisions a fresh enrollment. A scope change needs a separate enrollment request. The prior credential remains revoked and the new credential follows the same designated-store handoff.

### Existing viewer grants

Requests that omit role and scope keep one-project viewer enrollment through the trusted operator. Existing grants keep their pinned provider IDs and verification flow below.

#### Enroll and verify

1. For a new `fleet-machine-…` identity, call `service_grant_ask` with its project, name, request ID and reason.
   The Fleet owner approves the exact scope in the existing decision flow.
2. The trusted operator provisions the provider objects and installs the credential in the encrypted store of its
   service. This host delivery is operator-owned. Use the Fleet account authority and the existing application. Attach a
   dedicated Service Auth policy with a single Include rule naming that token. The public people roster contains the
   machine name, its Cloudflare client ID as `accessCommonName`, role `viewer` and one project
   grant.
3. As the Fleet owner, call `service_grant_enroll` with `projectId`, `name`, `applicationId`, `policyId`,
   `serviceTokenId` and the nonsecret `enrollmentReference`. Fleet pins the configured account and supplied IDs.
   Repeating the same enrollment is safe. The worker verifies the token by ID and name, the exact application
   domain and audience, the attached policy, and the grant's effective Fleet roles and projects. It checks for
   additional Service Auth bindings in the account, including rule group references.
4. Read `service_grant_status` with `projectId` and `name`. Wait for adoption and fresh provider and binding
   verification. Providers can report prior token activity. Fleet shows its timestamp separately from the latest
   check and the last confirmed expiry. For live acceptance, check
   that the exact machine is admitted on its authorized routes, unrelated operations are refused and the anonymous
   request is blocked at Access. Persist only the check results and times.

#### Refresh and recover

The work kit checks enrolled grants hourly and queues automatic renewal within 30 days of expiry. The owner may
queue a fresh check or renewal with `service_grant_maintain` and action `check` or `renew`. Give each manual renewal
a stable `requestId` and reuse it on retry. Read that exact attempt with `service_grant_status` and the same ID.
Fleet persists the pre-refresh expiry and dispatch before calling Cloudflare's refresh endpoint. Success requires an
independent provider lookup with advanced expiry, the same token and client IDs, the configured duration, and the
same application, policy and viewer binding. The refresh endpoint preserves the secret. If Cloudflare reports its
version, Fleet compares it too. The live acceptance check repeats the trusted credential probe after the renewed
expiry has been verified.

An explicit provider refusal names the failed operation in the attempt. Fix the existing account authority or
provider binding, check the grant again, then use a new renewal request ID. After a timeout, interruption or stale
lookup, Fleet only reads back the outstanding attempt. `verified_by_readback` records the observed expiry
advancement in the recorded dispatch interval when acknowledgement was lost. An unconfirmed attempt blocks another
refresh. The owner may pause the grant and use `close_unconfirmed` with the exact request ID once in-flight work has
settled and trusted provider activity confirms it is safe to retry. Resume with `resume`. Expired tokens require an
owner recovery decision.

Pause renewal during an authorized rotation or access removal. The trusted operator rotates the exact existing token
when separately approved, installs the replacement in the existing encrypted service credential and reloads the
service. Check the original token and client IDs and the live service probe before resuming. For suspected exposure,
follow the provider's revoke procedure immediately. For removal, revoke the exact Access policy and remove the public
viewer binding through the trusted operator. Fleet pause only stops future refresh dispatch.

## Terms

- **Access server:** a project server Fleet may provision, `{id, address, via?}`; `via` names the jump server it is reached through.
- **Enrollment:** the owner's one action per server: running the installer Fleet shows, as root. It installs `/usr/local/sbin/fleet-provision` and the provisioner's key limited to that command.
- **Provisioner:** the coordinator's `access-work` queue on PDS18. It alone holds the provisioner key (`<FLEET_SECRET_DIR>/access/provisioner/id_ed25519`) and runs recipes over SSH.
- **Recipe:** one fixed, idempotent operation of `fleet-provision` (below). Nothing else runs as root.
- **Command login:** the user `fleetcmd` of a server, for [server commands](#server-commands) only. It has a key of its own per server and no root login.
- **Server grant:** one resource of one project at one level on one server: `{project, server, kind, level, scope}`, and for a database the people whose outside agents may use it.
- **Probe:** the check after every provisioning: read works, write fails (for a write grant: an empty write works, its read-only tables and hidden columns are refused).

## Model

- `access_server`: `id` (a name such as `pds9`), `address` (`host` or `host:port`), `via` (another server's id, nullable), `host_key` (the pinned key, learned on first contact and shown to the owner), `enrolled_at`, `checked` (the last check: time, fleet-provision version, error).
- `access_grant`: `id`, `project_id`, `server_id`, `kind` (`mysql`, `postgres`, `files`, `youtrack`, `site` or `server`), `level` (`read` or `write`, plus `comment` for YouTrack), `scope` (`{database, tables}` for `mysql`; `{database, tables, exclude?, readOnly?, columns?, actorSettings?, denyFunctions?}` for `postgres`, where the lists beside `tables: ["*"]` form a [deny list](#people-on-a-grant-and-writes); `{paths}` for `files`; `{youtrackProject}` or `{youtrackProjects}` for `youtrack`, with the binding or the resolved project IDs in the payload and a null server; `{target, operations}` for `site`, with a null server; `{services}` for `server`), `people` (roster emails, in `payload`), `reason`, `request_id`, `asked_by`, `question_id`, `state`, `expires_at` (an owner field, asked as `expiresAt` and shown on the approval card; empty means no expiry, no invented number), `probe` (the last probe), `credential` (the fingerprint of the key or password; never a value), audit through `audit()`.
- `access_work`: one row per grant with pending provisioner work (`provision`, `probe`, `revoke`), on the work kit with `attempts`, `next_attempt_at`, `last_error`.

### Grant states

| From | To |
|---|---|
| `asked` | `provisioning` (approved), `declined`, `withdrawn` |
| `provisioning` | `ready` (probe passed), `failed` (recipe or probe failed), `revoking` |
| `ready` | `provisioning` (re-provision, rotation), `failed` (a later probe failed), `revoking` |
| `failed` | `provisioning` (retry), `revoking` |
| `revoking` | `revoked` |
| `declined`, `withdrawn`, `revoked` | none |

## Operations

- `access_server_add {id, address, via?}` (owner or full access): records the server, learns and pins its host key (through `via` when set) and answers the owner with the command for first enrollment or one-time legacy bootstrap. A server behind `via` is allowed on the jump server first (recipe `jump-allow`). A changed host key is never accepted silently: re-adding with a different address, jump server or key is 409 unless the call says `moved: true` ([a moved server](#a-moved-server)).
- `access_server_move_ask {projectId, id, address, via?, reason}` (a full-access person's agent): asks the owner on one card for the same move.
- `access_server_check {id}` (person): runs `version`, `mysql-databases` and `pg-databases` over the provisioner key and records the result (the version, the database names of both engines, PostgreSQL ones as `postgres:<name>`); the first success sets `enrolled_at`. A reported version of 5 or later that is older than the embedded script triggers `self-update`. The check reads the version again over the pinned SSH connection and records the observed version and any update failure. If readback fails, the current version is unknown. A newer installation is left in place.
- `access_grant_ask {projectId, requestId, server, kind, level, scope, reason, people?, groups?, expiresAt?}` (person or agent tool): creates the grant `asked` and an approval card (an `operator_decision` question, or the agent's own question in its conversation, with `data.approval` action `access`, owner-only like `keys`) that states the exact recipe: the OS user, the database user, the GRANT statement, the paths and the level. Idempotent by `requestId`; a changed scope withdraws the old card; a changed expiry needs a new `requestId`. Answering Approve moves the grant to `provisioning` and queues the work; Not now declines it. Several lines of one project go on one card: the same asker stores each with `later: true` (no card yet) and names them in `with` (at most 20 `requestId`s) on the last call. Each line stays its own grant with its own recipe and number. Approve gives every line, `Approve except 2, 3` declines the numbered lines and gives the rest, Not now declines all; any other answer is refused and the card stays open. No operation on one grant ends or reissues a card it shares: revoking such an asked line, or changing its scope, is refused and changes nothing. The owner strikes the line in the answer; a changed line is asked with a new `requestId`. Telegram shows such a card with a link to Fleet only and accepts no answer to it.
- `access_grants {projectId?}` (person or agent tool): the grants the caller may use and their servers, as [Who reads connection details](#who-reads-connection-details) sets it; never a credential value. The row policy on `access_grant` limits every read to the caller's projects first. A server awaiting first enrollment or last observed on a version below 5 carries `enroll` for a full-access person only. Legacy servers bootstrap once through that same command. Subsequent upgrades run through the check. Every write to `access_server` and `access_grant` is a change (kinds `access-server`, `access-grant`), so screens and agents reread at once.
- `access_grant_check {grant}` (person or agent tool): queues a probe of a ready grant, which gives no right, or provisioning again of a failed one. `provision: true` provisions a ready grant again (it stays `ready` while that runs), so tables added since the approval of a `postgres` grant on `["*"]` become readable (the exclusions still apply). A failed probe switches the grant off only on a verdict of too many rights (`may …`): its last line cannot tell an outage from a lost right. A failed probe that left the grant on reads `no_answer`, not `refused`.
- `access_grant_revoke {grant}` (owner or full access): withdraws an asked grant with its card; otherwise runs the revoke recipes and moves the grant to `revoked` (a failed revoke stays `revoking` and runs again on the next call).
- `access_grant_people {grant, add?, remove?, addGroups?, removeGroups?}` (owner or full access): adds or removes roster emails and group assignments on a resource grant. A person added must be on the roster with access to the grant's project. Each change is an `audit()` row on the grant (field `people` or `groups`, in the project's history) and republishes the gateway snapshot. A re-ask with the same `requestId` keeps the existing audience. In the app: the project's Setup facet, Access, open the grant and edit its audience.

The agent reads the grant's state from `access_grants` with its `requestId`, like `approval_ask`. A grant the asker may not use is not listed there; `access_grant_ask` with the same `requestId` answers its state.

### Who reads connection details

Owner decision 2026-12-13 (Problem P-2676), in force: `access_grants` returns only the caller's own usable grants with kind, level, scope, state and whether the check passed. Address, host key, credential and recipe are read only by the owner. Servers are listed only where the caller has a grant. One function decides it (`accessOwnerRead` in [access_grants.go](../../go/coordinator/access_grants.go)): the owner and a Fleet run directed by the owner read the full form; every other caller, every outside agent connection included (the owner's too), reads the short form.

| Field of the reply | Owner / full access in Fleet | Everyone else |
|---|---|---|
| Grants listed | every grant, every state | only grants the caller may use (audience rule of [`my_access`](#grant-audiences)), never `revoked` or expired, and through an outside agent connection a `files` grant only when the project offers its connection ([outside-agent connections](#outside-agent-connections)) |
| Grant id, project, server id, kind, level, scope, state, expiry, connection, request id, created time, own source | yes | yes, with `redacted: true` |
| Probe | `at`, `ok`, steps, error | `at`, `ok` only |
| Recipe, OS user, database role, credential fingerprint, asker, reason, approval question, error, audience (people, groups, effective) | yes | no |
| Servers listed | every server | only a server carrying one of the caller's listed grants |
| Server id, enrollment time, time and result of the last check | yes | yes, with `redacted: true` |
| Address, port, jump server, host key, `enroll` command, check version, steps, error, database names | yes | no |

Scope stays in the short form because the grant's user needs it: the tables to query, the paths to list. A run reads as the person that directs it. The short form has its own schema types (`AccessGrantRead`, `AccessServerRead`); the other operations keep `AccessGrantView` and `AccessServerView`. `access_grant_ask`, `access_grant_check` and `access_server_check` are outside this change and still answer the full form to a person who may call them; narrowing them is a follow-up task.

## A moved server

A server record keeps its id when the machine moves (a new address, jump server or host key).

- **A person** calls `access_server_add` with `moved: true`. **An agent** calls `access_server_move_ask`: Fleet reads the new host key and asks the owner on one card with the old and new address and both fingerprints. Nothing changes before Approve, and Approve changes nothing when the record is no longer what the card showed as old. A repeated ask answers the open card.
- **The move** pins the new key, marks the server not enrolled, and answers with the install command (`access_grants` shows it too). Each of its grants becomes `failed` and serves nothing, and its projects read that item as not set up, so the [start gate](../contracts/execution-and-dispatch.md#project-readiness) holds their new work from its next readiness pass (within a minute). A database write grant is not a readiness item, as before.
- **Until the check** a moved grant runs nothing, whether it is retried or approved later. A run or a check counts only for the route (jump server, address and key) it took, so one still on its way during a move is run again or refused.
- **The check.** When `access_server_check` passes on the new server, every approved, unexpired grant the move stopped is provisioned and probed again with the same scope, without a new approval. A grant whose database or folder is not there stays `failed` and its error says so; a missing folder does not stop the project's other grants. A `server` grant needs `fleet-commands` installed there first; its error says how.
- **The old server** is not touched. The record names its address in `formerAddress` (earlier ones stay in the audit): it may still hold Fleet's users, keys and database users for an administrator to remove.
- **Behind a jump server** (`via`, omitted: the one the server is behind now), the ask lets Fleet's own key reach the new address on the jump server before it reads the key. The old address stays allowed, so live access is untouched before Approve, and the card says so. When the jump server itself moved, move it first, then call `access_server_add` with `moved: true` for each server behind it.
- **Not covered:** one project moving to another server Fleet already knows. Revoke its grants and ask for them on that server.

## Recipes

The provisioner key is installed as `restrict,command="/usr/local/sbin/fleet-provision"` in root's `authorized_keys` (the install never changes `PermitRootLogin`; it warns when root logins are off); the command reads `SSH_ORIGINAL_COMMAND`, checks every argument against a strict pattern and refuses anything else. Secrets (a database password) come on standard input, never in arguments.

| Recipe | Effect |
|---|---|
| `version` | Prints the installed version. |
| `self-update <sha256>` | Receives the running coordinator’s embedded script on stdin. Verifies its SHA-256, Bash syntax and a strictly higher declared version, then atomically replaces the installed executable. Keeps the provisioner key line and grants in place. |
| `mysql-databases` | The server's MySQL database names, nothing else (`access_server_check` shows them), so a grant can name its database without anyone reading the application's configuration. |
| `os-user <user> <pubkey> <paths>` | A system user without a shell; SFTP only (`ForceCommand internal-sftp`), chrooted to `/srv/fleet/<user>`, each path bind-mounted read-only (`files` read) or read-write (`files` write) under it by its last name (two paths with one last name are refused before anything changes; a mount of another folder is replaced); TCP forwarding only to `127.0.0.1:3306` and `127.0.0.1:5432`, no forwarding of local sockets (the jump server's block too). Keys in `/etc/ssh/fleet-keys/<user>`. |
| `mysql-user <user> <database> <tables> <level>` | `CREATE USER` for `127.0.0.1` and `localhost` with the password from stdin; `SELECT` on each table (`read`), plus `INSERT, UPDATE, DELETE` (`write`). Revokes every other privilege of that user. |
| `probe-mysql <user> <database> <table>` | As the user, `SELECT 1 FROM <table> LIMIT 1` must work. For `read`, planning an `INSERT` that supplies no explicit column values must be refused by privilege. The plan runs no write and works with generated columns. |
| `probe-files <user> <path>` | As the user: listing works; creating a file fails for `read`. |
| `pg-databases` | The server's PostgreSQL database names (no templates), nothing else. |
| `pg-user <user> <database> <tables> <level>` | As the `postgres` superuser, password on stdin: a login role `NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOINHERIT BYPASSRLS` (a grant reads whole tables; row policies scope the application's own people, not a grant) with `default_transaction_read_only = on` (`read`) and `statement_timeout`; `CONNECT` on the database, `USAGE` on schema `public`, every other table privilege revoked, then `SELECT` (`read`) or `SELECT, INSERT, UPDATE, DELETE` (`write`, with `USAGE, SELECT` on the schema's sequences for serial columns) on each table. `<tables>` is a name list, or `*` followed by rules: every table of `public` that exists at provisioning, but `-name` (no privilege at all), `=name` (`SELECT` only) and `%name:col:...:!col` (by column: `SELECT` on every column but the `!` ones, `UPDATE` on the plain ones for `write`, no `INSERT` or `DELETE`). Example: `*,-sessions,=email_sends,%app_users:banned_until:!password_hash`. Two `pg_hba.conf` lines at the top, marked `# fleet:<user>`: `host <database> <user> 127.0.0.1/32 scram-sha-256`, then `host all <user> all reject`; the server reloads and a rules error restores the file. |
| `probe-pg <user> <database> <tables> <level>` | As the user over `127.0.0.1:5432`, `SELECT 1 FROM <first table> LIMIT 1` must work. For `read`, the user must have no effective `INSERT` privilege on that table or any of its columns. For `write`, an empty `DELETE` must work on a writable table and be refused on each read-only table. Each hidden column, an empty `DELETE` on a by-column table, and each excluded table must be refused. |
| `revoke-mysql <user>`, `revoke-pg <user> <database>`, `revoke-os-user <user>` | Drop the database user (for PostgreSQL: end its sessions, `DROP OWNED` in the database, `DROP ROLE`, remove its `pg_hba.conf` lines); remove the OS user, its mounts, keys and sshd block. |
| `jump-allow <name> <pubkey> <host:port>`, `jump-deny <name>` | On a jump server: one `fleet-jump` user line per key, `restrict,port-forwarding,permitopen="<host:port>",…`; `jump-allow` adds a target and keeps the others (sshd reads only the first line that matches a key). |

An sshd file that sshd does not take is put back as it was (a new one is removed), and the error names the server fault. When `sshd -t` passes and `systemctl` cannot reload, the recipe sends one HUP to the sshd listener and checks that it wrote its pid file again (version 8; `revoke-os-user` keeps the file removed).

For updates, the provisioner SSH key authorizes the sender. The coordinator alone holds that key and computes the digest from its embedded script. The server verifies transfer integrity against the supplied digest. It trusts the key holder to select the script bytes.

### Tables given

The tables a PostgreSQL grant gave are its items. A grant with a named list has that list. A grant on `["*"]` keeps one in its payload (`givenTables`), recorded when the rights are given and renewed when they are given again. Every provisioning and probe reads each given table as the grant's user over the OS user's forward ([projectdb](../../go/projectdb/projectdb.go)), before `probe-pg`, and names those the server refuses (`tables refused: …`, a refusal that stands until a probe reads them; the readiness answer does not repeat the names). A provisioning that cannot read the tables for another reason leaves that to `probe-pg`. A table added later is not an item until it is given, and a dropped one is not a refusal. The first check of a grant that has no record yet records the tables readable then.

Database probes use the grant's credentials and loopback endpoint. The MySQL probe reads only its temporary option file, bypassing global options, the administrator's `~/.my.cnf` and login paths. MySQL administrative recipes use the server's Debian maintenance file when present. Otherwise they pin the root account and socket transport while allowing the local configuration to supply root's password and socket path. Both administrative paths bypass login paths and inherited credentials. The PostgreSQL probe sets the user, database, host and port explicitly and uses its temporary password file. PostgreSQL administrative recipes use the local `postgres` account and database role. Both PostgreSQL paths clear inherited client connection settings. On an enrolled server, run `access_server_check` to install and confirm fleet-provision 6 before retrying a grant affected by client defaults with `access_grant_check`. The retry uses the existing approval.

Names follow the project: OS user `fleet-<project>` (shared by the project's grants on that server; its mounts are the union of its live files grants), database user `fleet_<project>_<6 hex of the grant>` (one per grant). Credentials are created on PDS18 under `<FLEET_SECRET_DIR>/access/<project>@<server>/` (0600, coordinator user, in the encrypted backup with the other secrets) and only their fingerprints reach the database.

The coordinator's own probe also logs in as the OS user over the same path agents will use: an SFTP subsystem handshake for `files`, a forwarded connection to `127.0.0.1:3306` that must answer the server greeting for `mysql`, and a forwarded connection to `127.0.0.1:5432` that must answer an SSL request (`S` or `N`) for `postgres`.

## Personal data

A project setting `data: public | internal | personal` (default `internal`) is shown on the grant card. For `personal` projects nothing leaves Fleet's infrastructure but the agent's own model provider, which reads what the agent reads. Not built: the gateway refusing third-party providers (OCR, image, search uploads) for a `personal` project's runs unless the owner allows one; masked columns in the database providers (the owner declined them for now, 2026-11-26): a grant leaves secret-bearing tables out by its scope instead.

## Audit, expiry and revoke

Every ask, answer, provisioning, probe and revoke is an `audit()` row on the grant. Revoke is one operation that removes the credential on the server and on PDS18. A grant past `expires_at` serves nothing: the hub stops offering it at once, and the next gateway snapshot (any change publishes one) drops its access, so its calls are refused. Not built: a pass that revokes expired grants on the server, and rotation (`access_rotate`: a new credential, provision, probe, then the old one removed).

## How agents use a grant

The owner chose option A (2026-11-26): `fleet-gateway` serves each ready grant as an API connection, so credentials never leave PDS18 and every query is on record.

- **Connection.** Each ready grant opens its own connection with provider `project-<kind>` and `access.projects: [<project>]`. Fleet tries `<project>-<kind>`, then `<project>-<server>-<kind>`, then appends the level and, if needed, a number. A live grant reserves its name through provisioning, failure and cleanup. A revoke pauses its connection after cleanup if no other live grant still needs it. At startup, Fleet separates legacy names shared by live grants and restores an open connection for each ready grant without running a provisioner recipe. The grant currently selected to serve a shared name keeps that name when it belongs to the same project and provider. If provisioning settles before startup repair finishes, a settling grant with a shared reservation takes a fresh name and the grant already serving the legacy name keeps it. System › Access lists it as kind grant with its grant's state (ready, provisioning, failed, revoked) and the last call (`accessGrantItem`). After the serving gateway confirms [the failure classes capability](fleet-connections.md#call-outcome-class), ready grants use the connection health evidence and show caller rejections as information. With that capability, Check calls `sql_schema {maxRows:1}` for PostgreSQL or MySQL and `files_list {path:"/"}` for files. For a grant that is not ready it returns the grant state without a gateway call.
- **Owner tokens.** A personal connection token ([owner connection tokens](fleet-connections.md#4-per-run-tokens)) may name an access connection when the person minting it may see every project the connection is open to; that is how the owner's and `site-agents`' own Claude Code and Codex sessions read a project's database.
- **Profiles.** Every agent run of a project asks for `project-access` (`runConnections` at dispatch), which expands at minting to the run project's access connections (`accessExpand`). It does not depend on the profile's `connections` list, because a session keeps the profile snapshot it started with, and an approved grant must still reach it. The profiles' own `project-access` entries are kept for readers.
- **Snapshot.** For these connections the snapshot carries `access` (`GatewayAccess`): the hops (address and pinned host key), the OS user, the key file and password file names under `<FLEET_SECRET_DIR>/access`, the database user, database, tables and paths. A connection without a ready grant gets no `access`, and its calls are refused (`access-missing`).
- **Gateway** (`go/gateway/access.go`, `sftp.go`). The gateway logs in as the grant's OS user through the jump server, keeps the login while the access stays the same, and dials again after a failure.
  - `sql_schema` lists the granted tables' columns.
  - Each gateway admits up to `max_concurrent_sql_reads` SQL reads across its database connections (default 8 in `gateway.json`). A saturated gateway answers `503 sql-read-busy` before the query starts. Retry after earlier reads finish. This refusal records gateway contention and leaves the database grant's health unchanged. Admitted calls occupy a slot through the response write. The PostgreSQL scanner and parser share one WebAssembly runtime at a time, including when a write needs the parser.
  - `sql_query {sql, maxRows?}` runs one statement in a read-only transaction that is rolled back (for `postgres` also with `SET LOCAL statement_timeout` to the call's remaining time; and with `SET LOCAL jit = off`, because compiling could take longer than the read). It cancels the read when the row or reply limit truncates the result. The statement must be `SELECT`, `SHOW`, `DESCRIBE`, `EXPLAIN` or `WITH`, on every grant: writes go through `sql_execute` only. For `postgres` a `;` inside a string literal, quoted identifier, dollar quote or comment does not make a second statement (PostgreSQL's parser counts them); for `mysql` any `;` before the end is refused.
  - PostgreSQL messages larger than 32 MiB are refused before buffering with `reply-too-large`. Narrow the selected fields or split a large value into smaller slices. A write whose result hits this limit before commit is rolled back.
  - `sql_execute {sql, maxRows?}`: a PostgreSQL write grant only, called through the outside agent hub ([below](#people-on-a-grant-and-writes)). The answer holds columns and rows as text, and `truncated` when `maxRows` or the connection's reply limit (16 MiB at most) stopped it.
  - PostgreSQL SQLSTATE classes 42, 22 and 21 are caller rejections, as is statement timeout 57014. Authentication, connection, resource and database availability errors use `access-db-unavailable`. Other driver failures that cannot be attributed to the caller remain service failures.
  - A PostgreSQL `sql_query` with an unknown column (42703) also answers the columns of the tables it names, from the same view as `sql_schema`, so only what the role may read. An unknown table (42P01) answers the granted table names. A table outside the grant (42501) names `sql_schema`, or on Fleet's own database the tool that serves it (for example `problem_get`). The outside agent hub passes on these hints and the database's reason for every other PostgreSQL class 42 refusal (syntax, types, functions). That reason can repeat a value the caller may already read. A refused read of another class, or of MySQL, keeps only its code there.
  - `files_list {path}` lists a folder. A missing file or folder uses `file-not-found`. Other file refusals use `file-refused`. `files_get {path}` streams one file to the run's input folder, as YouTrack attachments are streamed. `artifact_save` takes a file from the input folder as it is, so the agent passes it to a project pipeline (`pipeline_run` inputs) without copying personal files into its worktree. A path is the server's own path under a granted folder, or `/<folder>/...`; nothing else is reachable.
- **Audit.** Every call's spool line carries `detail`: the SQL text and row count, or the listed or downloaded path.

## Grant audiences

Project resource grants and connector access may name direct roster emails in `people` and [person groups](fleet-people-access.md#person-groups) in `groups`. Fleet expands the current member list when checking access. An audience is the union of its direct people and group members. Project resource access also requires access to that project. Connector project and experiment allowances remain independent access paths.

`access_grant_people` changes both lists in one operation. Removing the last assignment from a read grant is refused when it would open the grant to the whole project. An assigned group with zero members continues to restrict the audience. The existing PostgreSQL write scope and outside-agent transport restrictions apply to both kinds of assignment.

`access_grants` shows the grant's audience and whether a person is covered directly or by each matching group. Named connector grants carry the same sources for Fleet runs. `my_access` shows the current person's project membership and effective grants with the same source information. Both answer the access table (`table`): one row per person and live grant of every kind with project, kind, level, scope in words (tables, paths, YouTrack project, or the site target and its operations) and its expiry (`expiresAt`) and that person's last call through the outside agent hub or a Fleet run's `site_call` (`access_grant_call`, kept with each such call that resolved a grant). The owner reads every person (a read grant that names nobody shows one `project roster` row); everyone else reads their own rows. A YouTrack or site grant's row shows effective access, as the hub and the person's runs use it (a site grant also when `outsideAgents` is off): a person whose project access ended, whose site target is no longer open to the project, or who is a viewer on a write grant has no row. The table reads the hub's serving inputs once per project and reuses each person the audience resolved. The project Setup facet lets the owner change group membership and grant audiences. The My access facet shows the caller's effective access.

## People on a grant and writes

Owner decision of 2026-12-11: an outside agent may write to a project's database through a per-person write grant with a deny list. It replaces the 2026-12-10 rule "live DB writes: no".

- **People.** A read grant with an empty audience serves the project roster. A database write grant with an empty audience serves nobody. The hub resolves the [audience](#grant-audiences) at each call.
- **Deny list.** A PostgreSQL write grant on `tables: ["*"]` gives full DML on every table of `public` except: `exclude` (no access at all: tables with sign-in secrets), `readOnly` (`SELECT` only: audit and delivery trails the agent must not erase), and `columns` (`{table, update, hide}`: `UPDATE` on exactly `update`, `SELECT` on every column but `hide`, no `INSERT` or `DELETE`). The provisioner (`pg-user`) applies table and column privileges in one transaction. Wildcard write grants cover ordinary and partitioned tables. Views are outside the wildcard write scope because they can reach restricted tables with the view owner’s privileges. Database triggers run with the writer's privileges, so a trigger that writes into a read-only table makes that write fail; such a table belongs outside `readOnly`.
- **Who reaches it.** Only the outside agent hub's tokens of the listed people carry a write connection. `project-access` in a Fleet run leaves write grants out, and the gateway snapshot drops them from every other token, personal connection tokens included.
- **Hub tool.** `sql_execute {projectId, sql, maxRows?, connection?}` is listed only to a person a PostgreSQL write grant names. `sql_query` stays read-only for everyone.
- **Gateway.** `sql_execute` runs one statement that starts with `SELECT`, `INSERT`, `UPDATE`, `DELETE` or `WITH`, and commits it. Before the database, it refuses everything else (DDL, `TRUNCATE`, `GRANT`, `REVOKE`, roles, `SET`, `RESET`, `COPY`, `CALL`, `DO`, `LOCK`), `SELECT ... INTO`, and calls of refused functions: a fixed list (`set_config`, server file and large-object functions, `dblink`, other sessions, session advisory locks, `query_to_xml` and the like) plus the grant's `denyFunctions`. Literals, quoted identifiers, dollar quotes and comments are read as the database reads them. In the same transaction it sets `fleet.actor`, `application_name` (`fleet:<email>`) and each of the grant's `actorSettings` (for example `app.actor_email`) to the caller's Fleet person, taken from the token, so the application's triggers and logs show who wrote. `statement_timeout` is the call's remaining time, as for reads. The answer holds `rowsAffected`, `committed`, and the columns and rows of a `RETURNING` clause or `SELECT` (at most `maxRows`, default 100, at most 500). A failing statement is rolled back. If the connection loses the commit acknowledgement, the outcome is unknown. Verify the write before retrying. A client disconnect after dispatch leaves the write governed by the gateway's timeouts so Fleet can collect its receipt. The hub removes whole returned rows when it reaches its reply cap and keeps the commit status and affected row count.
- **Record.** The hub and gateway derive the same audit call ID before running the statement, so the hub can reference the gateway record even if the receipt is lost. Without a receipt, the hub leaves the affected row count unknown. Each call uses that ID in two records: the gateway's spool line (statement, row count, person) and the hub's `tool_run` (person, agent connection, MCP session, project, connection, statement and row count in `detail`).
- **Enrollment.** The deny-list rules need fleet-provision 4; older scripts need the one-time version 5 bootstrap and keep serving existing grants.
- **Revoke.** Remove the person (`access_grant_people`), or revoke the grant (`access_grant_revoke` removes serving authority and drops the database role, then pauses the connection if no other live grant needs it). Removing a person from the roster ends their agent connections.
- **Application API.** Calls into the application's own API (merges with its checks) go through [site grants](#outside-agent-site-operations) once the site publishes the operation.

## Outside-agent YouTrack access

Use `access_grant_ask {projectId, requestId, kind: "youtrack", level, people, reason}` and the existing owner approval. The project must allow outside agents and have a connected YouTrack project binding. When more than one YouTrack project is bound, specify `scope.youtrackProject` using the bound project key. Fleet records the chosen binding and immutable YouTrack project ID. Read grants can activate at approval. For comment and write grants, Fleet provisions and checks the project-scoped Fleet Outside Access app through the bound connection before activating the grant. The connection must grant every tool for the requested level; comment and write also need `project_apps` and `project_app_attach`. A revoked grant leaves the shared app available for other grants. A direct or group audience is required at every level, and an empty audience serves nobody.

**A grant that lists its projects** (coordinator decision of 2026-12-25 under the owner's accepted round "every service, one way through Fleet"). `scope.youtrackProjects` names 1 to 50 YouTrack project keys, bound to a Fleet project or not. The reason: agents work across YouTrack projects, most of them without a binding, and a person's machine otherwise needs its own YouTrack connection, which reaches every project. The list is the whole access: an empty or missing list never means every project, and Fleet refuses `*`. The owner's card names every key and person. After approval Fleet resolves the keys to immutable project IDs, once, and every call is checked against those IDs. An unknown key keeps the grant waiting. Such a grant installs no app in the listed projects, so the YouTrack user needs no administration right there: Fleet reads the issue's project, then writes the comment by the issue's immutable ID.


The ask checks stored preconditions only and makes no YouTrack call: outside agents allowed, one unambiguous binding, the connection allowed for the project, and every connection tool the level needs. A failing ask is one 400 listing every missing item with its fix. Approval is never rolled back. A precondition that fails after approval, or a provisioning call YouTrack refuses (for example the connection user lacks rights), leaves the grant waiting: state `provisioning` with its work kept, the error naming the missing item, and the next try five minutes later (through `kitSchedule`). `access_grant_check` tries at once. Once the cause is fixed the grant activates with no second approval. Only a cause no retry can fix fails the grant.

| State | Meaning | Leaves when |
|---|---|---|
| asked | Stored preconditions held at the ask; the card awaits the owner. | Approved (to approved-waiting or active), declined, withdrawn. |
| approved-waiting (`provisioning`, error set) | Approved; a fixable precondition or setup call failed. | Fixed: next try or `access_grant_check` activates it. Cause no retry fixes: failed. |
| active (`ready`) | Preconditions and setup hold. | Revoked. |
| failed | Outside agents no longer allowed, or the approved binding gone (a grant that lists its projects has none). | `access_grant_check` retries after the cause is undone; revoke. |

- `read` offers `youtrack_issues_search`, `youtrack_issue_get`, `youtrack_issue_comments`, `youtrack_attachment_get` and `youtrack_projects`, which lists the granted projects only. `comment` adds `youtrack_comment_add`. `write` adds `youtrack_issue_create`, `youtrack_issue_update` for issue summaries and descriptions, and `youtrack_command`.
- One call works in one YouTrack project: `youtrackProject`, or the prefix of the issue key. Naming neither is refused when several projects are granted.
- `youtrack_command {issue, query}` sets fields that hold one state, one enumeration value or one user, as pairs of a field and its value (`State In Progress Assignee fleet-agents`). Fleet reads the pairs against the fields of the issue and writes them through the granted project's issue; the command text never reaches YouTrack, because a YouTrack command can also move an issue or link it to an issue of another project. Moves, links, tags and a comment with the command are refused.
- `youtrack_attachment_get` answers the file in the reply, up to 1 MiB, and never stores it as an artifact, which everyone on the Fleet project could read. Fleet first finds the attachment in the lists of the issue and of its comments and checks the size given there; an attachment on neither list is refused like one that does not exist. Uploading an attachment is not served: the hub cannot read a file on the caller's machine.
- Fleet checks the person's current project access, audience, grant state, expiry, binding and project connection on each tool list and call. Calls use the project's existing YouTrack connection through Fleet. Only the bound or listed remote projects can supply issue data or receive mutations. Search and comment read responses are scoped by their immutable project metadata. For a bound project the comment handler checks the issue against its project in the same YouTrack transaction as the write. Issue moves and caller-supplied destination fields are outside this tool surface. Fleet records interrupted or ambiguous writes as unknown and does not resend them.
- A search takes a small syntax, and Fleet writes the YouTrack query from it: `project: {KEY} and (<terms>)`, then the sort order, joined by `and` after a group, because YouTrack does not parse it otherwise (tried live on 2026-12-25). The terms are plain words (sent quoted), `#Unresolved`, `#Resolved`, `#Unassigned`, and the fields State, Priority, Type, Assignee, Executor, reporter, created, updated and resolved date with one or more values (`State: {In Progress}, Open`, `State: -Done`, `updated: 2026-12-01 .. 2026-12-24`); `sort by:` takes updated, created or priority. `Assignee: me` means the YouTrack user of the connection, `fleet-agents`. A search YouTrack does not accept answers 400 with a hint. `project:` may only repeat the called project. A value of several words needs braces: a plain word after a value without braces is refused with that hint, so `State: In Progress` never becomes another search. Before the search Fleet reads the current key of the granted project by its immutable ID and refuses when the key changed since the approval. Every term narrows the search; there are no operators, groups, quotes, tags, saved searches or links, and any other text is refused before the call. When a returned row is not of the called project, Fleet refuses the whole reply instead of returning a shorter page.
- Attribution in YouTrack: the shared `Fleet Agents` login writes every comment, so Fleet ends each one with a blank line and the [signature](../contracts/signature.md#where-it-stands) of who wrote it; the agent cannot remove it. `Not built:` until then the line is `— <name> (<email>) via Fleet` (the email alone when the person has no name).
- History per tool (defined terms). **Recorded query**: the caller's `query` string exactly as received, with only NUL characters removed (PostgreSQL `jsonb` refuses NUL). No trimming, no length cap, no replacement or dropping of any other character (U+FFFD included). The query sent to YouTrack may be trimmed to build the search; that never changes what History records. **Recorded issue**: the caller's `issue` string exactly as received (same NUL rule) while the call is refused or before the issue resolves; once the call resolves the issue it is the issue's readable ID (`idReadable`, for example `CBZ-386`). Every `youtrack_*` entry stores its `detail`: `issues_search` stores `query: <recorded query>`; `issue_get`, `issue_comments`, `comment_add`, `issue_update` store the recorded issue; `command` stores the recorded issue and `; command: <query>`; `issue_create` stores the new issue's readable ID once created. The same text is recorded on success and on every refusal path: invalid or unknown arguments, denied project, missing or revoked grant, ambiguous binding. The History title shows it: `Outside agent · youtrack_comment_add · CBZ-386`.
- Each call, including a refusal, records the Fleet person and outside agent connection in history. `access_grants` lists the grant and `my_access` shows effective access. Revocation takes effect for subsequent lists and calls on existing sessions. An in-flight call can finish.
- Install first, then temporarily grant the shared assistant `comment` access to `cs` (CBZ). Verify discovery, search, issue read, a test comment and its attributed Fleet history, refusal outside CBZ, and tool disappearance and refusal after revoke. Record the evidence on the task. Simon's grant follows confirmation of this proof and the owner's rollout decision.

## Outside-agent site operations

Owner decision of 2026-12-18 (round 1, proposals 1 to 4 and 10): a person's outside agent runs a site's own admin operations through Fleet; the site's credential stays on PDS18.

- **Grant.** `access_grant_ask {projectId, requestId, kind: "site", level: read|write, scope: {target, operations}, people|groups, expiresAt?, reason}`. `target` is a `project-http` connection open to the project ([project HTTP](fleet-connections.md#project-http)); `operations` lists 1 to 100 operation names of the site's catalog. No server. A direct or group audience is required; an empty audience serves nobody. The approval card names the target, the operations, the people and the expiry. Approve makes the grant ready at once (nothing to provision); revoke ends it at once. A site grant owns no connection: the restart's connection repair covers only `mysql`, `postgres`, `files` and `server` grants.
- **Catalog.** The site answers `GET /api/admin/catalog` with `{"operations": [{name, method, path, access: "read"|"write", ownerOnly}]}` from its own registry. `path` is canonical and may hold `{param}` segments. The target's policy must allow `GET /api/admin/catalog` and each operation's route. `access` is the one write criterion: a `write` operation needs a write grant; a `read` entry with PUT, PATCH or DELETE contradicts itself and is refused (`site-catalog-invalid`) before any request. A `read` entry may use POST only when the site guarantees it cannot write: the site runs it read-only for the agent principal (for example a read-only database transaction), so a write fails and rolls back. The site owns that obligation.
- **Hub tool.** `site_call {projectId, target?, operation, params?}` is listed only to a person a ready, unexpired site grant names (a viewer: read grants only). Its description names each grant's target, level, operations and until when it is valid. Fleet refuses before the gateway an operation the person's grants on that target do not list (`site-operation-not-granted`) and a person or project without such a grant (`no-site-grant`). A refusal names the cause, a grant of that person that expired, was revoked or awaits approval included, and the next step.
- **Gateway.** The hub calls the gateway's `site_call` with the coordinator's own token for the project, passing the operation, params, the person's email and the grant's level. A connection with the sole tool `site_call` serves only this route; an existing `http_request` grant also enables the hub route. The gateway reads the catalog with the target's credential, then refuses an operation the catalog does not name (`site-operation-unknown`), an owner-only one (`site-operation-owner-only`), a write operation on a read grant (`site-operation-not-granted`) and a route the policy does not allow (`http-route-not-granted`). A path's `{param}` takes the param of that name (a plain id); the rest is the query of a GET or HEAD, or the JSON body of a write. A catalog that does not answer or parse is `site-catalog-unavailable` or `site-catalog-invalid`.
- **Identity.** Each request carries the target's credential, `X-Fleet-Actor: <person email>`, `X-Fleet-Call-Id: <call id>`, `X-Fleet-Grant-Level: read|write` and, for a call of a Fleet run, `X-Fleet-Run: <execution id>`, so the site can also enforce read-only by grant. The credential header may not be one of the headers `site_call` sets (`Accept`, `Content-Type` and the four `X-Fleet-*`); such a policy is refused (`http-policy-unavailable`) before any request. The site trusts the Fleet headers only from its one agent principal, the target's credential, and writes the person into its own logs.
- **Record.** The hub and gateway derive one call ID from a nonce, as `sql_execute` does. The hub's `tool_run` records the person, agent connection, MCP session, project, target, status and `detail` `grant: <id>; target: <name>; operation: <name>; call: <id>; status: <n>`; the gateway's spool line records `operation: <name>; <method> <catalog path template>; actor: <email>`. Neither records params (path values included; refusals name the template too) or reply bodies. The call is one execution, `call:<call id>`, in either order: the first of the hub's record and the gateway's spool line inserts it (the line with the person from its detail as author, so a call survives a hub crash or a rolled-back audit); the hub's record then takes it over, and a line after the hub's record only adds its key accounting, once. The row's outcome (state, outcome, status, error) comes from whichever record knows it: a hub that lost the answer (`unknown`) never replaces the gateway's confirmed result. The hub's `detail` status and the access table's last-call outcome show that final result too; a late import changes only its own call's outcome, never a newer call's.
- **Sign-in.** The agent connection renews itself: an access token lasts one hour, and the client exchanges its refresh token for a new pair without the person. Each exchange gives the new refresh token another 30 days, so only a connection unused for 30 days signs in again (`agentHubTokenRefresh`, [agent_hub.go](../../go/coordinator/agent_hub.go)). A client that lost the answer of a renewal may present the same refresh token again within two minutes, while the token that replaced it was not used; both are then replaced by one new token, the access tokens issued before end, and `audit_log` gets one row (`renewed-again`: connection, client, time). Any other second use of a refresh token revokes the connection.
- **Not built.** File uploads through signed URLs; site labels in the web app's Access and Setup views; the access table on System › Access and the My access facet in the web app, which reads `table` once its design card is chosen ([OR-62](../design-system/owner-rules.md#rules)).

### Site operations from Fleet runs

Owner decision of 2026-12-24: both doors into Fleet give the same abilities. An agent run of a project calls the operations of that project's site grants that name the person directing it, with the tool, checks, refusal codes and catalog above (`runSiteCall`, [agent_hub_site.go](../../go/coordinator/agent_hub_site.go); the run's side is [run_site_call.go](../../go/coordinator/run_site_call.go)).

- **Who.** The run's person is resolved at each call, so a grant approved, changed, expired or revoked while the run works applies to its next call. A run reaches only its own project. A Lab trial, a pipeline step, a run without a person and a run that works for a bot ([persistent bots](../contracts/persistent-bots.md)) have no `site_call`: it is not offered to them, and a call is refused. A read-only run (a reviewer) uses every grant at level `read`. The project's `outsideAgents` setting does not apply: a run is not an outside agent.
- **Known before the start.** A run whose person has such a grant gets `site_call`, whose description names each target, level, operations and until when the grant is valid, and `my_access`. When Fleet cannot read the grants at the start, the run starts without the tool, its instructions say so, and the coordinator log has the error. Each reply carries `grantExpiresAt`.
- **Reply.** A refusal before the gateway is a tool error that starts with its code. Once the gateway was asked, the reply is `{callId, target, operation, outcome, status, result?, errorCode?, reason?, grantExpiresAt?}` whatever the outcome.
- **Sent once.** The host resends a request whose answer it did not read. A resent request joins the first call and gets the same answer. For a write grant Fleet also claims the call before it sends it, so after a coordinator restart the resent request is refused (409) with what to check, and the site never gets a write twice from one tool call.
- **Record.** One execution per call, as for the hub, with the run as its parent and the run's task and session; it has no agent connection. The gateway's spool line adds `run: <execution id>` before the person. Params and replies are not recorded.

## Outside-agent connections

Owner decision of 2026-12-24: both doors into Fleet give the same abilities. An outside agent uses its project's API connections and files grants through the hub, with no key and no local server on the person's machine ([agent_hub_connections.go](../../go/coordinator/agent_hub_connections.go)).

- **Same rights, defined.** An outside agent of a person may use a connection on a project when all three hold: the project admits outside agents (`outsideAgents`); its setting `outsideConnections`, a list of connection names, names the connection; and a Fleet run of the project directed by that person could hold it now (`runConnectionAllowed`, [connection_tokens.go](../../go/coordinator/connection_tokens.go): the connection's access, its people and groups, and for a files grant its state, audience and expiry). A files grant that names people or groups is served only when they include every person of the project, because a file read here becomes an artifact the whole project can read; people with full access to Fleet are not counted, they read every project. A viewer directs no runs, so a viewer has none. `outsideConnections` is empty by default: nothing opens until the owner names it (a change needs Fleet administration access).
- **Not served here.** Databases, Bugsink, YouTrack, sites and [server commands](#server-commands) keep their own hub tools with narrower checks. Telegram belongs to the coordinator. `http_request` of a project HTTP connection, tools only the coordinator may call, and tools that upload a local file are left out.
- **Tools.** `connection_tools {projectId, connection?}` reads the offered connections with their rules, tools, argument schemas and expiry. `connection_call {projectId, connection, tool, arguments}` calls one. Two tools serve every provider, so names never collide and the tool list stays short. The description of `connection_call` names each connection, its tools and until when it is valid; those of `sql_schema`, `sql_query` and the YouTrack tools name the same for their grants. `my_access` lists the connections of each project.
- **Gateway.** The call uses the agent connection's own gateway token, whose connections the snapshot computes from the same rule, as for `sql_query`. The gateway serves from its last snapshot. The hub itself needs the coordinator and its database, so unattended scripts keep their own gateway tokens.
- **Large replies and files.** A file (`files_get`), or a reply above 64 KiB, is stored as an artifact of the project, as an input by reference of a pipeline is, and is then readable by the people of the project, those who join later included. The answer is `{artifactId, name, mediaType, size, sha256, url, urlValidUntil}`. `artifact_get` of an artifact above 1 MiB answers the same.
- **Download link.** `GET /mcp?file=<token>` serves one artifact for 15 minutes, as an attachment, to whoever holds the link, while the person still has the project through an outside agent and the agent connection that got the link stands: disconnecting the agent ends its links. Fleet keeps only the hash of the token, in memory: a restart ends the link, and `artifact_get` gives a new one.
- **Refusals.** `connection-not-offered` names the connections that are offered, the possible causes and the next step; `tool-not-offered` names the tools. A provider's refusal is passed on in its own words, up to 2,048 characters. An unknown outcome says what to check before a repeat.
- **Lost answers and repeats.** After dispatch a client that disconnects does not cut the call. Its reply is then stored as an artifact, whatever its size, and the call's entry in `history_view` names the artifact. When the hub lost the gateway's answer, the gateway's spool line gives the call its real end, and History shows that as a second entry. While a call runs, the same call (connection, tool and arguments) of the same agent connection is refused with `already-running` and the next step, and the reply of the running one is stored too; its caller still gets a small reply directly. The list of running calls is in memory, so a coordinator restart ends it.
- **Record.** One `tool_run` per call with the person, agent connection, MCP session, project, connection, the provider's own tool as `tool` (`hubTool` says `connection_call`) and `detail` `tool: <name>`, with `path: <path>` for a files grant and `artifact: <id>` for a stored reply. Arguments and replies of providers are not recorded, except a reply stored as an artifact.
- **Spend.** A provider call is one execution, `call:<call id>`, as for `site_call`: the hub names the id with a nonce, which the gateway takes from an agent connection's token on every tool. The first of the hub's record and the gateway's spool line inserts it; the hub's record gives it the project, person and detail, and the line its usage, tokens and key, once. So connection, project and person budgets, prices by `<connection>/<tool>` and per-tool figures count the call as they count a run's. A file read has no usage and keeps the hub's record alone. A call refused before the gateway names its connection only in `detail` and does not count as a call of it.

## Server commands

Owner decision of 2026-12-24 (one access through Fleet): agents do routine server work through named commands in Fleet, not through root SSH. Agents may read the logs of named services, and each call is recorded. This replaces the rule of 2026-12-14 that an agent gets numbers only and that outside agents get nothing from a server's log. [`host_read`](fleet-agent-changes.md#64-host_read) stays for its counts and the database activity.

- **Grant.** `access_grant_ask {projectId, requestId, server, kind: "server", level: "read", scope: {services}, reason, people?, groups?, expiresAt?}`. A service is a unit name without `.service`: `caddy` for a system unit, `cyprusbz/cyprusbz-web` for a unit of the user `cyprusbz`. A grant names 1 to 100 services. `["*"]` is the whole host, for the infrastructure project. A grant that names nobody serves the project's roster, as a read grant on a database does. A server behind a jump server is refused.
- **Check.** Approve queues the check: the command login answers and the server knows every named service. If `fleet-commands` is not installed there, the grant is `failed` and its error is the installation step with the public key. After the installation `access_grant_check` makes it ready without a second approval. The access work queue does this check only; calls never pass through it.
- **Two callers, one route.** Every run of the project gets the connection `<project>-server` through `project-access`. An outside agent gets the same tools from the hub, with `projectId`, and `server` when the project has grants on more than one. Both reach the gateway, which checks the grant's services before it sends anything.
- **Several grants work together.** For one project, server and person, the ready grants add up: any of the caller's connections to that server reads the services of all of them, and only services of write grants are restarted or released. The gateway adds the grants whose connections the caller's token holds, so each grant's people are judged on their own, and a grant that ended or was revoked takes away only its own services. A list holds at most 100 services; `omitted` names the rest. Grants on different servers never mix. The instructions of each connection name its server, project and services, so a run can tell two servers apart.
- **Refusals** name the cause and the next step: the services the caller's grants cover together, which level is missing and how to ask for it, a server that did not answer, or a server whose `fleet-commands` is too old.
- **Record.** Every answer and refusal of a server command starts with `call`, the id under which the call is recorded; a call refused before the command (unknown tool, no grant or an ended one, no login to the server) carries no id. The gateway's spool line and the hub's `tool_run` hold the person, server, command, service, time window, filter and number of lines, never the lines. The server's own log (`authpriv`, `fleet-commands`) names the command, service, person and call.

| Tool | Answer | Right on the server |
|---|---|---|
| `server_state {service?}` | Omit `service` first to list the current server's exact service IDs with state, start time, memory and restarts (for the whole host: every running or failed service and the Docker containers). Pass an exact returned `service` ID for its running release and the last things systemd said about it. | System units: none. Units of a user: the kernel's process groups (none) and the journal. Release: passage through `/srv/<user>` to read where `current` points. Docker's list needs root: `sudo` allows exactly `docker ps --all --no-trunc --format json`. |
| `server_logs {service, lines?, since?, until?, filter?}` | The newest matching lines, oldest first: the last hour and 100 lines unless asked otherwise, at most 500 lines, 40 kB and 20 seconds of reading. `truncated` names the limit that stopped it. | Group `systemd-journal` |
| `server_timers {}` | Last and next run of the timers that start a granted system service, and how it ended. For a user's service, its last events only, never the next run. | None; the journal for a user's service |
| `server_host {}` | Disk, memory, swap, load, start time. Whole-host grants only. | None |

**Changes.** A grant of level `write` adds the two commands below. It names 1 to 100 services, never `["*"]`, and the people or groups who may use it; without anybody it serves nobody. Their runs and their outside agents get the commands. A read-only run, a reviewer, a pipeline step and a [bot's run](../contracts/persistent-bots.md) do not.

| Tool | What it does | Right on the server |
|---|---|---|
| `server_restart {service}` | Restarts the service and answers its state 3 seconds later. | System unit: `sudo` allows exactly `systemctl restart <unit>.service`. Unit of a user: `sudo` starts `fleet-commands as-service` as that user, not as root. |
| `server_release {service, action, release?}` | The server's own `tight-release`: `status` lists the releases, `rollback` returns to the previous one, `activate` switches to a listed one, with its health check and automatic return. It moves every service of that user together. New code still comes from the project's CI. A rollback does not undo database migrations. A service without a release command, every system unit included, is refused for each action. | `fleet-commands as-service` as the service's user |

- The server has the last word: it changes only the services a person named with `--change` at the installation (`/etc/fleet-commands.json`, owned by root). The grant's check compares both lists, and a missing service makes the grant `failed` with the command to run.
- A change runs apart from the connection, so a lost connection or a restart of Fleet does not cut a release in half. After 45 seconds the answer is `running` and the job goes on.
- A change is sent once. When its answer is lost the outcome is `unknown` (`server-change-unconfirmed`), and the caller reads `server_state` before it repeats the change. A restart of the gateway through itself always ends this way.

**The program.** [`fleet-commands.py`](../../go/coordinator/fleet-commands.py) is all that the command login can start. sshd names the command in `SSH_ORIGINAL_COMMAND`; the arguments are one JSON object on standard input. No argument reaches a shell or is a path. The gateway uses the key `<FLEET_SECRET_DIR>/access/server-commands/<server>/id_ed25519`, one per server. The provisioner's root key is not involved.

**Masking is best effort.** Before lines leave the server the program masks the usual shapes of secrets: a value after a name such as password, pass, token, secret, key or cookie, also as a command option; `Authorization` values of any scheme; session ids, sign-in codes and long hexadecimal strings in URLs; credentials in URLs; private keys; known token formats; and long strings that mix upper case, lower case and digits. A secret in another shape passes, so a program must not log secrets, and a grant for logs is given with that in mind. Personal data is not masked. The filter searches the masked text, so it cannot be used to guess a masked value.

**Installation**, once per server and again for a new version, by a person as root. Fleet has no command that installs or updates it:

```sh
install -o root -g root -m 0755 fleet-commands.py /usr/local/sbin/fleet-commands
/usr/local/sbin/fleet-commands --self-test
/usr/local/sbin/fleet-commands install <public key from the grant's error> <address the gateway comes from> [--change <service>...]
```

`--change` replaces the whole list of services Fleet may change; without it Fleet changes nothing. `install` creates the user `fleetcmd` (group `systemd-journal`, no password), a key line that belongs to root and works only from the gateway's address (`127.0.0.1` on the gateway's own server; two addresses with a comma), the `sudo` rules for Docker's list and the named changes, and the passage right on each `/srv/<user>` that has a release link. Run it again after a new service gets its own `/srv` folder. `/usr/local/sbin/fleet-commands uninstall` removes all of it, the program included. It ends the logins of `fleetcmd` that are still open. If a step fails, it does the others, names what is left and keeps the program, so a person can run it again.

**Going back.** A release of the coordinator from before this kind does not know the provider `project-server`. The gateway refuses a whole snapshot that names an unknown provider, so new grants and tokens would stop reaching it. Before such a rollback revoke every `server` grant, then delete each of their connections (`connections_delete`; a revoke only pauses it), and only then roll back. After the next release ask again; the installation on the servers stays.

**Not built.** Logs of Docker containers; the next run of a user's own timers. These still need a person's SSH.

## Project HTTP access

Enroll REST APIs using the [project-http connection policy](fleet-connections.md#project-http). The connection's
`access.projects` names the projects whose runs can call it. The run's `project-access` request discovers these
connections alongside the SSH-backed grants. Fleet checks the project at token minting and removes access from
published tokens when the grant is removed. A token with no project, including a local agent's personal token,
cannot use a project HTTP connection. A [site-only connection](fleet-connections.md#project-http) is available only through a site grant and the hub's catalog tool.

## Fleet's own database

Fleet reads its own production PostgreSQL the same way, so no agent and no person runs `ssh pds18 psql` for a read.

- **Server.** `pds18`, the coordinator's own server, is an access server like any other: `access_server_add {id: "pds18", address: "127.0.0.1"}` (the provisioner and the gateway run there, so they log in over the loopback) and the owner's one enrollment as root.
- **Grant.** Project `fleet`, kind `postgres`, level `read`, scope `{database: "fleet", tables: ["*"], exclude: ["connection_key", "run_token", "host", "telegram_link"]}`: every table but those carrying credential, token or host secret material (key and token fingerprints, run token hashes, host secret hashes, unused Telegram link codes). Secrets themselves live in files under `FLEET_SECRET_DIR`, never in the database. The grant covers schema `public` only, so the old rows that migrations save (`fleet_saved.migration_row`) stay out of it. A later table that carries such material goes to `exclude` through a new grant (a new `requestId`), and the old grant is revoked once the new one is ready.
- **Connection.** `fleet-postgres`, open to project `fleet`'s runs and to the personal tokens of people who see project `fleet`. Every query is a spool line with its SQL text and row count.

## Options

- **A. Gateway providers (chosen).** `fleet-gateway` holds the credentials and reaches the server over SSH with the grant's OS user; agents get `sql_query` and `files_get` tools on their run token; queries are audited in the spool.
- **B. Cloudflare Access.** A tunnel on each server and a service token per project; the run gets the token and the database password.
- **C. Host credentials.** The executor gives a run its project's key and database password, like repository keys.

## Verification

`go test ./coordinator -run 'Access|FleetProvision|WhatARunMayHold|DesignTransitions'`: scope checks (including `postgres` exclusions), the excluded tables in the script's argument, personal tokens, a grant's people and groups, host key learning and pinning against an in-process SSH server, `fleet-provision.sh --self-test` for the argument checks, the connections and sites a run may hold, and the state table. `go test ./gateway -run 'Access|WriteStatement'` runs without a database: `sql_query` runs every statement, a write hidden in a `WITH` included, in a read-only transaction that never commits, on a write grant too; `sql_execute` needs a write grant and the caller's person; DDL, settings and refused functions are refused by the parser. `TestFleetProvisionPGWriteRecipe` runs `pg-user` and `probe-pg` unchanged against a throwaway PostgreSQL. The live checks are the DAM pilot (grants on pds9 through the jump server, probes green, the agent reading) and `fleet-postgres` (a dev session's `sql_query` reads `schema_migration`, an `INSERT` is refused, both on the spool). `go test ./gateway -run SiteCall` checks that only the coordinator token reaches `site_call`, the catalog refusals (a write on a read grant and a contradictory read entry send nothing; GET and POST reads pass), the actor, call-id, grant-level and run headers, header auth and refused credential headers that collide with them, and a spool without params, path values or replies. For server commands the same two test runs cover the scope, the program's `--self-test` (masking, service names, times), and the gateway's refusals, arguments and record against an in-process SSH server.
