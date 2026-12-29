# Work allocation and balancing

Balancing is the one place that decides where new work runs and on what: which host, which subscription (account) and which harness and model. Automatic placement and operator steering use the same operations from interfaces, agent sessions and HAL0, the owner's PM bot (fleet.md R2, R7). The owner chose the shape on 2026-11-25 ([decision](design-system/decisions.md#2026-11-25-balancing-lives-on-live-as-items)).

## Requirements

What people must be able to do, in the owner's words where possible. Each line names what already exists.

| # | Requirement | Today |
|---|---|---|
| B1 | **Take a resource out.** "Nobody touches the Mac now": a host or a subscription takes no new work while the others keep working. Running work finishes where it is. It comes back on command or at a time given with the command. | `balance_set` changes host or subscription intake with an optional return time and reason. See the [canonical intake terms](designs/fleet-people-access.md#terms), including `spare` behavior. |
| B2 | **Pin a project.** "This project runs only here, only on this account": a project lists the hosts and subscriptions it may use; nothing else runs it. | `placement.only` restricts agent placement. Its host list also applies to script steps. The project's `subscriptions[]` bounds and orders subscription candidates when set and `environments[]` names checkouts. |
| B3 | **Personal subscriptions stay personal.** A person who connects their own subscription uses only it, and nobody else's work runs on it unless that person lists the project in its take rule. | Dispatch applies the holder and take rules. `balance_view` returns the holder, visible `take.projects` and whether the caller can use the subscription. [People and access](designs/fleet-people-access.md#6-dispatch) |
| B4 | **See quota that will go unused.** A subscription with quota left that resets before current use would spend it is visible, with how much and when, together with the work it could take. | `balance_view` exposes the expected-unused figure and queued work through the agent tool. Readings and burn come from `subscription_limits`. The Balancing screen shows these suggestions. |
| B5 | **Prefer or avoid an agent kind.** "Antigravity wherever possible", "keep Claude for what needs it": a preference can order candidates or split new conversations by agent kind within placement requirements. | Harness and model preferences order new model-class starts within one model tier. Balancing previews the first ordinary coding model and identifies settings that leave the coding order unchanged. Subscription preferences order ready accounts within the existing routing tiers. The director can also select `soonest_reset`. |
| B6 | **A profile names a kind of model, not one model.** A profile says what kind of model its work needs ("a model that can code"); the candidates for that kind are listed once and shared. | Built. The coding worker uses the shared `coding` class. Fixed profiles and existing session bindings retain their pair. |
| B7 | **Limit how much runs on a host.** At most N at once on a host. | Built: `maxConcurrent` (`hosts_update`), defaulting to 6 concurrent runs per configured host when unset or reset to `null` (bounded by fresh observed CPU count when lower, and requiring a fresh load observation when unset). Explicit host caps take precedence without overwriting stored host settings. A pipeline host job counts once it runs; a script step handed to its host and queued in the executor does not, so a host with queued steps still takes agent runs and shows its true running count. The holder or owner can approve one [recovery task](contracts/fleet-operations.md#emergency-delivery) for one slot over the limit (`rescueTaskId`). |
| B8 | **See the balance one item at a time.** Each host, subscription, model class and pinned project shows its effective state and why, on Live. | `balance_view` reports project and task load, observed host capacity, subscription usage, project restrictions, spend and budgets. The Balancing screen shows these suggestions. |
| B9 | **Change it by voice.** HAL0 applies every change the screen can make, says what it moved, and can undo it. | The [owner-delegated preference operations](contracts/persistent-bots.md#owner-delegated-agent-type-preference) support preview, approval and application for installation agent-type preferences. General agent balancing and HAL0 voice integration remain pending. |
| B10 | **Explain.** Every queued run shows why it waits; every started run shows why it went where it went. | Built: `route_decision`, `waitReason` and `waitDetail`. The detail can name other hosts, their paths and accounts, so a reader with a project scope gets the short text of the task page instead (`viewerWait`), from `route_decisions` only the time and the chosen host, harness and model, and from `host_diagnosis` and a stalled hand-out (its Problem, the stall list and the task) the same short text. |
| B11 | **Accounts are understandable.** "Only 2 real Codex accounts, yet Fleet shows several": one screen says which real accounts exist, on which hosts each is logged in and whether that login works, the rules in plain words for which account a task takes, and the picks as they happen, with controls. | `balance_view` groups verified quota links into one subscription with its host logins, quota readings, project and task usage, and routing record IDs. The Balancing screen shows the group and its per-host logins. |
| B12 | **A conversation stays where it lives.** Each harness used by a conversation has its own home host and login. A continuation on that harness tries its home first and moves only on a forcing condition or an explicit choice. | Built in dispatch. A harness with no history in the conversation is placed as new work. |
| B13 | **Coverage.** An execution host has a ready login for each enabled harness with a subscription in intake and with limit left that can sign in there. | One Problem per host and harness opens after ten minutes without coverage and closes after two clean checks. Duty offers “Sign in on <host>” and “Leave empty until reset”. |

Constraints that hold for all of them:

* **Changes govern new work.** A change never moves, stops or switches a running process. Moving running work is an explicit interruption with continuation or handoff ([execution continuity](execution-continuity.md#continuation-and-handoff)).
* **A preference never relaxes a requirement.** A profile, task or project that requires a harness, host or subscription keeps it; if that resource is out, the work waits with the reason visible instead of silently moving. The same holds for a [zero share](#owner-set-shares-and-account-lines): a new conversation whose profile fixes the excluded kind waits and never fails or moves.
* **A conversation can name its first subscription preference.** A person or a [subscription-testing profile](designs/fleet-people-access.md#explicit-conversation-subscription) can set it. Ordinary agent starts and forks use balancing. A continuation can leave a paused home under the home placement rule below.
* **No invented limits.** Fleet adds no caps, thresholds or quotas of its own. Every number in balancing is one a person set or one Fleet measured.
* **Fleet suggests, a person decides.** Fleet keeps automatic fallback inside the project’s subscription order list and any placement allowlist. It shows quota that will go unused, and HAL0 offers the matching preference; a person confirms.
* **No rule engine.** Balance state is fields on the items it concerns, not a separate list of rules ([people and access](designs/fleet-people-access.md) keeps the same line). The words *out*, *only*, *prefer*, *avoid* and *cap* name those fields.

## Registered execution resources

Register a host's identity and connection, available environments, OS, software, harnesses and configured account references. Observe availability, last contact, active work, CPU, memory, disk and other relevant capacity. Separate configured capabilities, observed readiness and unknown state.

A host may initially expose one default environment. Additional environments on the same host share its physical capacity; registering them does not create additional resources. Account quotas may likewise be shared across several hosts.

## Balance state

Each field belongs to the item it concerns. Each carries `until` (a time, or none), the person who set it, the time and a short reason; the audit journal keeps the previous value (`setting-change`), so undo restores it.

| Field | On | Values | Effect on new work |
|---|---|---|---|
| **intake** (B1) | host, subscription routing record | `in`, `out`; a host also `spare` | See the [canonical intake terms](designs/fleet-people-access.md#terms). |
| **only** (B2) | project settings `placement` | `{hosts?: [host], subscriptions?: [subscription]}` | The project's work starts only on listed hosts and subscriptions. An empty or absent list leaves that side open. |
| **preference** (B5) | subscription; harness and model for the installation, with director narrowing | `prefer`, `default`, `avoid` | Reorders candidates that pass every requirement (see below). `avoid` is used only when no `prefer` or `default` candidate can start now. |
| **take** (B3) | subscription | `{projects: [project]}` | Enables work for the listed projects to take the subscription under the existing access rules. |
| **cap** (B7) | host | positive integer or none (default 6) | Existing `maxConcurrent`. When unset or reset to `null`, configured hosts default to 6 concurrent runs (bounded by fresh observed CPU count when lower). Explicit values take precedence. |
| **model class** (B6) | agent profile | class id | The profile's harness and model come from the class's candidates. |

Who may set them follows existing authority: a host's or subscription's holder (or the owner) sets its intake, cap, preference and subscription take rules; a project operator sets the project's `only`; the owner and people with a full-access grant set the installation's harness and model preferences; architects edit model classes.

Installation preferences apply to every new conversation that uses a model class ([owner decision, 2026-12-09](design-system/decisions.md#2026-12-09-installation-balancing-preferences)). A director can avoid a kind or model or prefer one the installation has not set to Avoid. Normal or unset personal preferences inherit the installation value. Avoid on either the kind or model places that candidate in the Avoid preference tier. Each tier keeps the model class order among candidates with equal preference.

`until` is either a time or "until reset", which resolves to the subscription's next `resetsAt` when set. When it passes, a background pass writes the previous value back with its own audit row.

### Owner-set shares and account lines

Target for [T-FLT-928](https://fleet.ufobe.com/projects/FLT/tasks/T-FLT-928), approved [2026-12-09](design-system/decisions.md#2026-12-09-balancing-amounts). The installation sets one distribution of ten whole tokens across agent kinds. Zero excludes that kind from every new conversation ([owner decision, 2026-12-13](design-system/decisions.md#2026-12-13-a-zero-share-excludes-the-kind)): class-backed starts, fixed profiles, the PM profile, bot and system profiles and reviewers, pipeline steps included. With shares unset, Prefer, Normal and Avoid retain their existing order.

Use the conversation ID for the same weighted draw in preview and placement. If the drawn kind cannot start, try the remaining permitted, positive-weight kinds in descending weight order, using existing class order for ties. Store the drawn kind, the cause of any fallback and the actual kind in `route_decision`. The last-ten strip reads those decisions for the ten most recent actual starts. Each draw stands alone without a history window, debt or catch-up.

A fixed profile takes no part in the draw. When its kind has a zero share, its new conversation waits with the reason "Agent kind has no share for new conversations" (cause `placement:balance-shares`, a passing cause: the run starts when the share returns, and a pipeline or Lab step is not failed for it). A saturated route at a zero share also waits on the share. A class-backed start is the exception to the exclusion only when no kind with a share can take it ([zero share ends and never strands a task](designs/fleet-people-access.md#6-dispatch)). A binding refusal or a reached stop budget keeps its own disposition and reason. A review is a conversation of its own, so the zero share applies to it even when an agent started it. A zero share does not move a continued conversation off its kind: a continuation, fork, native resume, handoff and a non-review child keep their placement rules, and the next new conversation uses a permitted kind. A class-backed continuation leaves its kind only when that kind cannot serve it, for example when its subscriptions are paused or used up ([readiness and placement](contracts/execution-and-dispatch.md#readiness-and-placement)). The shares then choose among the other kinds as for a new class-backed start, a zero share included. Shares never relax trust, grants, a project's `subscriptions[]` or `only` lists, or a host's harness setting.

A class-backed start under a zero share resolves as follows. *Unusable*: no subscription applies, paused, out of quota, host out or updating, or no route. *Saturated*: slots or load full only.

| Kinds with a share | A zero-share kind | Result |
|---|---|---|
| A route can start | any | Starts by the draw and weights; no override |
| All unusable | a route ready | That route starts; `route_decision` records the override |
| All unusable | none ready (paused, out, saturated) | Waits; nothing is bypassed |
| One kind only saturated | a route ready | Waits on the share |

Use the account's existing `switchPct` as the quota line. Both changes use Balance preview, apply and undo. An operator applies “six Antigravity, four Codex until Friday” with one `balance_set` mutation after previewing. Send `item: {kind: "installation", id: "balancing"}`, `field: "weights"`, `value: [4, 6, 0]` in Codex, Antigravity, Claude order and one resolved return time. A zero share requires `until` at most 7 days ahead (else 400 naming `until`). The earlier shares apply from that time, read at the moment of use, and the sweep audits the restoration, as for harness preferences. The balance view and `balance_view` show the end time, who set the shares and what returns, to every reader. A null value restores preference order. For a subscription, pass `field: "switchPct"` with a percentage to set the quota line or null to clear it.

Check a 4/4/2 distribution over 1,000 synthetic conversation IDs for sampling error and verify that an unavailable kind passes its share to the next ready kind by weight. Compare the deployed last-ten strip with the recorded route decisions.

### Accounts and logins

Use [people-access terms](designs/fleet-people-access.md#terms) for **subscription (quota group)**, **login (binding)** and **routing record**. The balance read combines a real account and its host logins (B11):

The balance view shows each subscription group's holder, harness, intake, preference, take rule and quota readings, plus each host login's state (`ready`, `not logged in`, `unavailable` or `unknown`) and any reason. Provider limits belong to the quota group, not an individual host login. Planned (owner decision, 2026-12-09): per `(host, agent kind, account, project)` combination readiness (`works`: `yes`, `no` with cause, or `unknown`) in `balance_view`.

Placement picks a routing record and a ready login. Fleet groups records linked by `account_quotas_link` while their native identity proof remains valid. The canonical record supplies combined readings and subscription preference. Intake effects for the quota group and each routing record follow the [canonical terms](designs/fleet-people-access.md#terms). The read reports holder and take rules from visible records.

Binding identity lookup checks eligible commands newest first and stops at the newest command with a qualifying limits event.

### Model classes

A model class is a named, ordered list of candidates, each `{harness, model, effort?}`. The ordinary coding class (`coding`) has Codex, Antigravity and Claude in that order. The recovery class (`coding-recovery`) has Codex and Claude. Delivery recovery still uses it for a stronger model on the existing harness. The PM class (`strong`) has Codex and Claude and serves the `pm` profile and project PM bots using it. Fleet operations duty has its own class (`fleet-ops`) with Codex GPT-6.2 Sol first and Claude Sonnet as fallback.

System › Balancing reads the saved order for those roles independently of `balance_view`. Coder and PM can move an agent first for new conversations through the existing model-class save, repository publication and revision conflict checks. Undo restores the previous content immediately as a new revision. A release of the undone revision keeps the restored order active and sends it back through definition publication. Recovery shows its order read-only, and review placement still follows [Fleet Review placement](designs/fleet-conversations.md#fleet-review-placement). The order is the class default, subject to eligibility, active preferences and shares. The Balancing editor can set Prefer or Avoid with an optional return time. Standing preferences persist until changed. Model classes live in `config/model-classes/<id>.json`.

A profile fixes one harness and model only when its work needs that harness: `codex-image` (built-in image generation), `pins-qualify-codex`, `pins-qualify-claude` and `pins-qualify-antigravity` (qualification of that CLI), the `doc-reader-*` profiles (one per harness by design), the standard reviewers `claude-reviewer` and `codex-reviewer` (chosen by [Fleet Review placement](designs/fleet-conversations.md#fleet-review-placement)) and the harness-named verifiers. One worker, `coding-worker`, serves all three harnesses; [Compare the agent programmes](agent-programmes.md) says how to compare them. Any other fixed profile is fixed by default only and is due to become class-backed. See [definition editors](designs/fleet-definition-editors.md).

* A profile names `modelClass` instead of `harness` and `model`. A profile that still names one harness and model is a class of one; nothing changes for it.
* A profile may still require a harness (`harness` with `required: true`); then only that harness's candidates count.
* For a class-backed profile, `model` and `effort` belong to the class. Omit `harness` unless it is required. A candidate that cannot satisfy the profile’s harness-specific requirements is skipped. For profiles that support several harnesses, `harnessSettings` supplies the native settings keyed by harness. The coding worker keeps its existing Codex settings and uses sandboxed `accept-edits` on Antigravity. When the profile leaves the instruction role open, the selected harness supplies its native role.
* The execution pins the class revision at enqueue. The order in that revision is the architects' default. The director's effective harness and model preferences reorder candidates within that tier at first claim. Legacy coding revisions cannot route to `gpt-6-luna`, `claude-haiku-4-5-20251001` or `gemini-4-hydrogen-low`.
* A candidate must meet the profile's requirements on the chosen host (tools, Code Mode, skills, sandbox). The existing capability filters in dispatch apply unchanged. A login whose probed model list lacks the candidate's model is skipped. In the standard tier (`coding`) an Antigravity login with no probed model list is skipped too, so the run falls to the next candidate; Codex and Claude logins without a list start as before. A run that waits while such a login is skipped raises the stall problem of that login's model cause (`subscription:<id>:model:<model>`) wherever the login ranks; its text says the login has no probed model list and to inspect the login again (`account_connect`), not to change a setting.
* The chosen harness and model are fixed on the session at its first start. Until then the run has no harness. A continuation keeps them, as it keeps its native session, unless its harness cannot serve it ([readiness and placement](contracts/execution-and-dispatch.md#readiness-and-placement)); another harness is a handoff.

### Expected unused quota

For each subscription period with a reading, `expectedUnused = left − projected use until resetsAt`, from the readings and burn rate `subscription_limits` already derives. It is a measurement, never a threshold: no reading means unknown, never zero. A subscription with expected unused quota and queued work it could run is a *suggestion*: Balancing marks it and HAL0 offers "prefer `<subscription>` until reset". Nothing changes until a person confirms.

`balance_view` reports expected unused quota in percentage points over the selected window, 24 hours by default. A negative result means projected use exceeds the remaining quota. A missing or expired percent, reset time or burn estimate leaves the projection unknown. An account with no visible reading has no period rows and an unknown quota state.

## Placement and selection

1. Resolve task requirements, explicit choices, project rules, access and balance state.
   **A continuation goes home first (B12).** For a run that continues a conversation, the candidate for the selected harness and model on that harness's last host and login is tried first. A harness without a home uses new-work placement. It moves only when forced: the run asks for another host or subscription, the home lacks a tool or the platform the run needs, the worker asked to avoid the home, its route is down, the host is removed, offline past the hold or updating past `continuationHostWait`, the login is not ready, the account is out, rejected or over `switchPct`, the home's last poll carries a failed [Antigravity sandbox write probe](contracts/execution-and-dispatch.md#readiness-and-placement) and the run needs that capability, or [a paused, full or overloaded home can safely yield to another host](contracts/execution-and-dispatch.md#readiness-and-placement). Otherwise the continuation waits. An offline or updating home has a 15-minute hold, and so has a home whose sandbox write capability is absent without a failed probe. A host that changed its version less than 3 minutes ago counts as updating for a run that needs a harness, forge login, tool or executor capability it does not report yet: its first report comes before its first checks. The start of a review waits for such a host too. Preferences, `spare` and ordering apply to new conversations and to forced moves only. A move records its forcing reason in `route_decision` and in the balance read when the previous route is visible to the caller. The run's line in the conversation then says “Moved from X to Y: reason”, without the reason for a reader with a project scope; a bot with a spare host gets no such record and no line, because a turn on its spare is its normal state.
2. Find eligible candidates `(harness, model, subscription, host)`. Requirements filter: trust and grants, the project's `subscriptions[]` and `only` lists, intake `out`, host harness `allowed`, readiness, capabilities, `switchPct`, online, overload, cap and budgets (the existing order in `rankCandidates`, `go/coordinator/dispatch.go`). An alternate harness must come from the profile's model class and meet its requirements, not merely be installed.
3. Try the conversation’s named subscription first when eligible. Record any skip in the route decision and order the remaining candidates:
   1. Harness and model within the selected tier: `prefer` first, then `default`, then `avoid`. Ties keep the model class order. An avoid on either dimension takes precedence, then a prefer on either dimension.
   2. Subscription: keep the configured Codex default, managed and unmanaged routes in their existing tiers. Within a tier, apply subscription preferences (`prefer`, `default`, `avoid`) when available. If the director selected `soonest_reset`, keep its reset ordering.
   3. Host: honor an explicit host. Otherwise, within the same harness, model and subscription rank above, prefer the lowest active agent run count divided by effective host slots across all eligible subscription and host pairs. For new `coding-worker` conversations, compare routes with fresh CPU observations by available CPU headroom first. The score is the observed CPU count minus one-minute load, weighted by the fraction of effective slots still free after active reservations. Retain the existing positions of routes without a fresh observation and use utilization to break headroom ties. Break utilization ties with the existing subscription order (director's own before other eligible subscriptions, then the project's `subscriptions[]` or account registration order), followed by coordinator and host registration order. Retain the positions of routes whose effective slot count is unknown. Among equally ranked routes, a host with more load than cores goes after the others. Spare hosts remain last for new work and forced moves. A headroom-based route decision retains the observation time, slot availability, CPU headroom, score, winning reason and placement trace.
4. Start the first candidate that can start now. Reevaluate queued work when availability, load or balance state changes. Record the candidates, skips and winner in `route_decision`; with no candidate, the execution waits with the first skip as its reason. A Paused subscription, or a route the project or director may not use, names the wait only when no other route is refused for anything else; otherwise the wait names the refusal whose end starts the run. After two minutes History and Live’s Just now say once that the start waits, with that reason.

Placement requests a [native quota probe](designs/fleet-people-access.md#limit-history-pool-and-projection) when a candidate’s reading reaches the configured age or its reported reset. Placement and `balance_view` mark readings older than six minutes stale and report how many minutes ago they were read. Stale readings do not support expected-unused estimates.

Antigravity applies the Gemini group to `gemini-*` models and the Claude and GPT group to other named models. An unknown model checks both groups. An Antigravity turn that ends with a provider quota rejection records the five-hour rejection for its model group and fails with a quota reason. Placement honors the rejection until its reported reset and checks quota before sandbox write readiness. A fresh usage observation remains visible while the rejection is active. Deleting the reporting project leaves the account’s active rejection in effect.

### Queue priority

A placement pass tries queued runs in the order they were queued, except that neighbours alike in what they ask for trade places (`go/coordinator/queue_priority.go`), in every project. The order admits nothing: every requirement, hold, permission, limit and budget above still decides each start.

- Neighbours are alike when they share the project, the task priority class and the requested harness, model, host and account. An urgent run, a run of no task (chat, bot) and a run of unknown age keep their slot, and no run passes them.
- A run queued 15 minutes or longer goes before every younger neighbour, oldest first. Younger runs go by the number of tasks that accepting their task alone would make ready, then by age.
- That number counts direct `blocks` dependents of the same project that are queued, or waiting on the dependency only, not held or scheduled, with every other blocker ready. Further levels count nothing.

### Host-only paths in the task

A task whose text names an absolute path that exists on one platform only is placed on a host of that platform, or its data ships in `FLEET_INPUT_DIR`. The rule holds for the first start of a work run only: a review, and a later turn of a conversation that has already run on a host, scan no text, so a path quoted there keeps nothing from starting. A review that finds no route names the first skip and its reason.

- One tokenizer collects the named paths (`taskNamedPaths`). A path starts at a host-only prefix at the text's start, after a separator, after an opener, or after `= , ; :` (`path=/home/...`); a `file://` URI (with `localhost` or a drive letter) counts, percent-decoded, without its query. After an opener (ASCII, typographic and CJK quotes, guillemets, brackets, a Markdown link target) the path runs to the matching closer on the same line, spaces included. Otherwise it ends at the next separator: any Unicode white space, line or paragraph separator, or invisible format character (zero-width space and joiners, word joiner, byte order mark), or a CJK mark (`。、，；：！？…`). Trailing punctuation in any script is dropped, never `/ \ _ - * # % @ ~`. Each path counts once. A path with a placeholder part (`...`, `…` or one that starts with `<`, as in `/home/<user>/x`) names no real path and does not place the run.
- The `"cwd"` member of a JSON record (`"cwd":"/home/..."`, also escaped inside another string) is sample data and does not place the run. Apart from placeholders it is the only such form: the text around a path cannot tell a sample from a path the run needs, so `cwd=/home/a/b`, other JSON fields and prose all place the run, as does the same path written elsewhere in the text.
- `/home/` and `/root` exist on Linux hosts, `/Users/` on macOS (`darwin`; in any case, as `/users/`, and matched against the host's list in any case), and `X:\` or `X:/` on Windows (`win32`). A task naming paths of two platforms fits no host, in either order, unless an attachment ships one of them.
- An attachment waives a path only when its file name is the path's last component, and one attachment waives one path. Any other attachment waives nothing.
- The task text scanned is the turn message plus the linked task's title and expected outcome. What Fleet writes itself into a duty bot's wake (the batch of items, a trigger's generated heading and the operations digest, records they quote included) is recorded with the message at admission and not scanned. The rest of the message, such as a trigger's own instruction, is scanned; a message without that record is scanned whole.
- A host reports `hostPaths`, a bounded list of the homes under `/home`, `/root` and `/Users` and their direct children, hidden ones included (never the owner's private folders). The list starts with `/`, so an empty scan is still a list; an unreadable home is listed as `<home>/*` and an unreadable `/home` or `/Users` as `<parent>/*`, and what is below either passes as unobserved; a scan the 4,000-entry cap cut sends no list. A path on the host's platform is placed there only when its home and first child are listed; a host that sends no list is unknown and is checked by platform only. Deeper components are not observed.
- A host of another or unknown platform is skipped with `host_path_missing` and the path in the reason; the task waits with that reason, never starting where the path is absent. A review refused for want of a compatible route, where a named path ruled out a candidate, returns every candidate's reason to the caller.
- A path a usable `files` grant of the task's project serves is not host data: it is the server's own path, read through `files_list` and `files_get`, so placement ignores it. Usable = ready, unexpired, audience includes the run's director. Covered = `contract.ChrootPath`, the file gateway's own function, accepts the path inside a granted folder, by its server path or its `/<folder name>` alias (none when the name is a top-level system directory, in any case: home, Users, root, etc, var, tmp, opt, srv, mnt), on a path boundary (`/home/a/runtime` covers `/home/a/runtime/logs`, not `/home/a/runtime-other`; `//` and `./` parts fold). Placement keeps uncovered paths and paths with an expired or foreign grant in the host check. A `..` segment remains in that check, including terminal `..`, a decoded `file://` form, and a percent-encoded parent segment in a bare path (`%2e%2e`, `%2e.` or `.%2e`, in any case). Placement preserves bare spelling for diagnostics and treats other percent-bearing names literally.
- Worker rules forbid `find /`, `find ~` and other home-wide searches: a worker opens a path the task names directly and reports it missing when it is absent.

### Host overload

Linux memory readings respect cgroup v2 limits. Total memory is capped by the smallest visible limit. Free memory is capped by the smallest remaining headroom in the cgroup hierarchy.

New placement reserves 2 GiB for the run and for each assigned run that started less than 5 minutes before the reading. It keeps the greater of 10% of total memory and 3 GiB free after reservations. Admission also refuses a fresh reading with one-minute load above 1.25 times the CPU count or memory PSI `some avg10` at or above 5%. A new sample reevaluates the refusal. Missing pressure fields are unknown. Swap occupancy is diagnostic. Paging alone refuses nothing: a host can page while no work waits for memory.

These numbers are Fleet's own values. The installation setting `capacity` replaces single ones for every host ([`balance_capacity_set`](contracts/persistent-bots.md#capacity-numbers-of-placement)). A number that is not stored, does not read or is out of range is Fleet's own. A refusal names the number in force.

A memory reservation refusal says what the host has free after its reservations and what a start needs, which is the reservation for the run plus the floor. A refusal due to observed pressure names the observed signal. Running work follows its own stop instructions and resource guards.

After a confirmed out-of-memory failure, automatic recovery can make one attempt on an eligible alternate with a fresh, strictly larger free-memory budget. Task and delivery recovery share this rule. The ordinary workspace, task requirements and access rules still apply, including when delivery recovery ranks alternate routes before admission. Dispatch reevaluates current routes without a host pin from the preliminary ranking. A conversation's explicit bindings still apply. Dispatch rechecks a queued delivery recovery from before this rule using the last started primary run in that task conversation. Only a temporary delivery host selection may be discarded. When dispatch ends the retry without a host, it retains the evaluated candidates and their refusals in `route_decision` with no winner and includes the refusals in the Problem. Delivery recovery includes its route refusals when none can be admitted. If the retry fails before starting or runs out of memory again, Fleet surfaces a Problem. Ordinary recovery remains available after a successful run or an unrelated failure after launch.

A retry that placement refused before any host got it is not a second attempt. Fleet proves this from stored records: the run has no host, no start time and no start command, and every routing decision for it has no winner. Such a retry gets one replacement in the same conversation, and it does not count against the recovery turns. The replacement is admitted only when placement can start it at that moment, so unchanged conditions spend nothing. An eligible alternate comes first. When there is none, a person's explicit retry may use the failed host, only while its fresh free-memory reading is strictly above the reading at the failure. Freshness, load, memory reservations, access and workspace rules still apply. For an open draft, `problem_get` and `problem_recover` give the same refusal, with the current host refusals. A replacement that is refused in turn gets no other. A retry with a start command, an unconfirmed outcome or a real second out-of-memory failure is never replaced.

### Admission with stale host observations

A host without a load observation waits for its first observation. An online host whose load or memory reading is stale can take new agent runs or pipeline scripts only when it has room under its effective concurrency cap and passes the [memory reservation check](designs/fleet-host-cleanup.md#memory-reservations-for-placement) against the last measured free memory. The cap comes from the host setting, or Fleet's default of 6 bounded by the CPU count in a fresh load observation. A reading is stale at the existing two-minute boundary. Missing or unusable memory readings cannot establish room for a reservation. A stale reading without a usable memory baseline or effective cap blocks new assignments.

Subtract the candidate's start amount and the reservations for assigned runs that the last reliable memory sample could not yet reflect. Elapsed time alone releases no reservation. Without a reliable acquisition time, keep all assigned reservations. A refusal identifies the missing or stale observation and explains the unavailable or exhausted capacity. A fresh observation reevaluates waiting work through the existing dispatch path. This applies to new assignments, including continuations and pinned or default script routes. Running work continues.

A task may permit several harnesses or require a specific one. Changing a preference does not relax a requirement. If the only required resource is unavailable or out, the work waits with the reason visible rather than moving.

### E2BIG

Fleet retains typed `E2BIG` from the native harness spawn boundary on the original execution. A shadow comparison groups confirmed
failures by logical trigger, destination conversation, host and comparable launch generation, independent of request and schedule slot IDs.
The first comparable failure is the reference for later comparisons. A matching successful spawn exposes a possible false positive and
leaves that reference intact. An alternate host remains independently eligible. Missing generation or comparison evidence stays unknown.
Legacy failure text is eligible only for historical replay.

The observation has no authority over placement, starts, queued intents or cursor advancement. Before enforcement, verify that an
unhanded start returns to placement when the failure settles first. When first handoff wins and the reply is lost, reconcile the same command.
Keep each affected subject durable before advancing a shared cursor. Reconcile uncertain preparation effects before retry or alternate placement.

## Operations

Agents get every capability first (fleet.md R7); the web screen uses the same operations.

Calls use the director's existing grants and the resource checks below. Fleet records writes against the agent and the person it acted for. Agents use the [owner-delegated preference operations](contracts/persistent-bots.md#owner-delegated-agent-type-preference) for installation agent-type preferences. `balance_set` and `balance_undo` are open to an agent with its director's rights, except a [general bot](contracts/persistent-bots.md#general-bots).

| Operation | Does | Authority |
|---|---|---|
| `balance_view {project?, window?}` | Every item with its effective state: hosts (intake, cap, running of slots), accounts (intake, preference, reading, `expectedUnused`, who may use it, and each login with its host and state), configured model preferences (own or inherited, visible without model class access), model classes (effective candidate order for the caller), agent kind preferences with installation values and each effective preference marked own or inherited, installation preference previews (first ordinary coding candidate and whether the setting changes that tier’s current order), projects with `only` lists; each with `until`, set by, reason and `queuedAffected`. Plus visible queued runs and their wait reasons, the open suggestions, the placement order in plain words, and the latest picks and moves with their reasons. | Person; rows filtered by existing visibility |
| `balance_summary {}` | Counts of occupied slots, queued task runs and out-of-intake hosts, with the same visibility and counting rules as `balance_view`. See [Balance summary](#balance-summary). | Person; rows filtered by existing visibility |
| `balance_set {item, field, value, preferenceScope?, until?, reason?, dryRun?}` | Writes one field above, with its audit row and wakes dispatch. With `dryRun`, writes nothing and returns what would change: queued runs that would move or wait, running work left as is. Without it, returns the same report and the change id. For a harness or model, the default scope is `installation`. Pass `preferenceScope: "director"` to narrow the caller’s own work. | As in [Balance state](#balance-state) |
| `balance_undo {change}` | Restores the previous value and wakes dispatch. If that field has changed again, returns a conflict. | Same as the change |
| `hosts_update {id, name?, intake?, maxConcurrent?, rescueTaskId?, harnesses?, autoUpdate?}` | Updates host settings, including the [display name](designs/fleet-people-access.md), intake, cap, the approved recovery task and harness placement. | Host holder or owner |
| `route_decisions {execution}` | Why a run waits or went where it went. | Existing |
| `route_health_list` | State, cause, last and next test, what happens now and what proved it, of each observed route; an unlisted route is healthy ([route health](designs/fleet-route-health.md)). | Existing |
| `definition_*` with kind `model-class` | Read and edit model classes. | Existing definition authority |

Host cap and resource intake use the existing host and subscription settings. Project restrictions are saved as a project revision. An expiry restores the standing setting and adds an audit row. Newer edits take precedence.

HAL0's daily brief names open suggestions.

## Balance summary

`balance_summary` reports, for the requested project, the agent runs of project work, tasks and conversations: `running` and `queued` count each once. Model and harness qualification runs (an experiment, no task) are never part of that count or the project queue: they form the separate `qualification` entry of `groups`. Each group lists its waits as `{reason, count}`, and each wait carries its own recorded cause with its own time: a quota wait with its reset time, a paused subscription with its resume time. One reason never stands for all, and a quota observation never hides a pause: the pause of the subscription a run is pinned to is read from the subscription when the summary is built, also for a scoped caller, who gets the time without the name. Scoped callers get the category and time, not names outside their scope. Reporting only: the summary changes no run state, admission, dispatch or pause.

Home, Live and Wall share one browser read per document. The change feed keeps the ten-second minimum between refresh starts. Changes and feed resyncs during an active read request one follow-up after it settles. A hidden tab defers that refresh until visible, and a closed view drops it when no reader remains.

Example reply (invented), two task runs on Codex and eight qualification runs waiting:

```json
{"running": 2, "queued": 0, "hostsOut": 0,
 "groups": [
  {"kind": "task", "running": 2, "queued": 0, "waits": []},
  {"kind": "qualification", "running": 0, "queued": 8, "waits": [
   {"reason": "Waiting for Antigravity quota, resets Dec 14, 21:00 UTC", "count": 6},
   {"reason": "Subscription fleet-primary is Paused until Dec 15, 15:10 UTC", "count": 2}]}]}
```

## Interface

Balancing lives at `/system/balancing`. Live and the System tree link to it. Project Setup opens it scoped to that project. In the agent kind editor, the preview shows the first ordinary coding model before Apply. This is the class order before project, account and host eligibility is checked. See the [Balancing page](design-system/pages/balancing.md) for layout and controls. Live and wall mode read the three current counts from `balance_summary`. The browser coalesces change-feed refreshes within ten seconds on Live and five seconds on Balancing. Changing scope or window and reading back a setting write use the normal immediate read.

Stage one shows the ordinary coding model order and per-agent preference effects. The target for a live placement preview is for `balance_view` to evaluate a synthetic new coding conversation using the caller's effective director settings, project scope and the same candidate ranking and start eligibility as dispatch, without starting work, reserving capacity or writing a route decision. It returns the winner or wait reason, start availability and reasons by agent kind, active runs by kind, and visible queued runs grouped by wait reason. The reply returns subscription-equivalent values for the time window in mutually exclusive groups: movable work by agent kind, and one locked group for continuations or profiles fixed to one harness. Use recorded execution facts and the same visible `execution_spend` rows as Spend. The two locked conditions count once when both apply. Unclassifiable rows remain unknown.

Accounts use the verified identity groups in B11 and count runs across every visible routing record in each group. Quota and reset belong to the group, with ready and unfinished logins listed by host. Group intake uses the existing canonical setting. A missing reading is unknown. Existing controls are presented as agent preference, account intake and computer intake. Each supports a return-time preset, Preview, Apply and Undo. New-conversation steering uses the existing placement rules, including the documented forced-continuation exceptions. Recent picks and advanced controls remain accessible. Cost totals remain on Spend.

The API takes `24h` or `7d` for spend and burn by execution start and reading time. `now` shows spend on active executions and leaves the burn projection unknown. Active assigned agent runs reserve a slot, including runs preparing to start. Preparing host jobs show as queued without reserving a slot. Unassigned work appears in project queue counts and may affect several candidate hosts. The host readings carry their sample time and stay unknown when missing or stale.

Spend uses the same pricing as `spend_summary`. Project, subscription and API-key rows preserve measured, estimated and subscription-equivalent figures. Spend without a visible account or recorded key association stays unattributed. Subscription usage orders projects and tasks by observed tokens and then execution count. Budget spend uses each budget's own period.

Preview compares eligible routes for visible queued agent runs against a snapshot of capacity and settings. Before and after routes describe placement under those conditions. The write returns the same preview and wakes dispatch, which evaluates the queue again against live conditions. Running executions continue on their assigned host and login. Both Preview and Apply return one warning line naming hosts that would lose their only usable login for a harness.

HAL0 voice integration remains pending.

## Running work and disconnection

Routing changes govern new assignments, including new steps and trials. They do not imply that active processes moved, stopped or changed harness. Moving active work requires an explicit supported interruption and continuation or handoff; keep the outcome visible.

Use connected eligible resources for new work. An offline host's current execution remains unconfirmed until reconciled, not automatically eligible for duplicate execution elsewhere. Follow [disconnection rules](deployment.md#disconnection-behavior).

Reserve and account for work already admitted across shared host capacity and account quota pools, including laboratory children. Apply configured quota and capacity policies to automatic balancing; estimated or missing measurements stay explicit. Newly available capacity does not authorize unlimited work.

## Explainability

Show eligible resources, active balance state, load, quota information and placement reasons. Human and agent queries expose the same state. Balancing uses understandable ordering rules; a learning optimizer is not required. Ordering can be tuned later from retained work evidence and Lab experiments.

## Open

* **Subscription cap.** A per-subscription "at most N at once" was not requested; add it as a `cap` on subscriptions when someone asks.
* **Out with exceptions.** "Keep general work off the Mac but allow work that names it": today `out` stops every new start, and an explicit host choice waits. Add an exception list only if this is asked for again.
