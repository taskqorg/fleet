# Fleet view URLs and list data path

## Overview

This specification defines the operator app's URL codec and live list path for filter, grouping, search and selection changes. It has four parts:

1. **URL view contract.** One grammar for filters, grouping, search, presets, the focused row and the checked rows. A shared codec (`parseView` / `formatView`) used by the app and the coordinator, and a `view_link` operation for agents.
2. **List data path.** The normalized entity store implemented in `app/src/store.ts`, following [operator-app](fleet-operator-app.md) decision D4. Lists keep their rows on screen while new data loads, the list element is created once, and search sends one request per typing pause.
3. **`task_page` query.** A side table `task_derived`, kept by Postgres triggers, so a page read no longer computes four subqueries for every task in the table.
4. **List rules.** Rules for the list path, checked live on the deployed site.

The [stack toolchain](fleet-stack.md#toolchain) is canonical for Node/pnpm, exact dependencies and shared stores; this topic does not retain the superseded vendoring/Bun proposal.

### Terms

* **Task:** a unit of production work (`task` table). **Execution:** one run of an agent for a task (`execution` table); the latest execution is the one with the highest `seq`. **Harness:** the agent runtime of an execution (`codex`, `claude`, `antigravity`); the list column "Agent" shows it. **Host:** the machine an execution runs on. **Question:** an open decision addressed to the operator (`question` table).
* **Conversation:** the operator app's name for a session (`session` document); the Conversations view reads `sessions_list`.
* **Operation:** a named coordinator function in one table, served as `POST /api/ops/<name>` to the browser and as MCP tools to agents. The browser calls it through `op()` in `app/src/api.ts`, typed by name from `contracts/ops.schema.json`; the coordinator dispatches it in `runOp`. Read operations (`READ_OPERATIONS`) run in a read transaction without a write lock.
* **`task_page`:** the operation that returns one page of the task list, plus counts per state and group summaries. **`list_membership`:** the operation that takes up to 1,000 changed ids and a list definition and returns which of them belong to that list now, with their rows and the list's counts. The client never decides membership itself (D4).
* **Change feed:** every write to a watched table adds a row to `change` through the trigger `fleet_change` (migration 8); the browser receives these over `/api/stream` and asks `list_membership` about the touched ids.
* **Scope:** the coordinator's write lock. Most writers hold GLOBAL; host ingest of one execution holds only that execution's scope and runs in parallel ([data foundation §12](fleet-data-foundation.md)). Row-level security limits every query to the projects in `fleet.project_ids`; request reads use the person scope under [people and access](fleet-people-access.md#2-visibility); background work uses its documented service authority.
* **Entity codes** such as `T-FLT-42` are decided in [design-system D17](../design-system/decisions.md) and allocated per [data foundation §2](fleet-data-foundation.md); they do not exist in the database yet.

## Rationale

A filter change must not clear counters, remove the list or discard the reader's anchor. The normalized store keeps the previous rows while the requested list loads, and the server remains the authority for membership. Derived task values avoid recomputing execution/question subqueries across the whole task history for every page; counts and search still depend on the matching set.

The earlier TypeScript/PGlite measurements explained this design choice; they do not establish current Go/PostgreSQL production performance. Current measurements name their fixture, head and environment, following §4.

## Goals

* A filter, grouping, search, preset or selection change keeps the filter bar, counters and current rows on screen. New data replaces them in place; the list element is never re-created after the first load.
* Back, Forward and returning to a view through the nav rail show the last known rows in the first frame, then refresh in place.
* Search sends one request per typing pause (no key for 300 ms); a newer request supersedes the older one.
* `task_page` over HTTP: median under 300 ms at 20,000 tasks for each filter and grouping case. Counts and search stay proportional to the matching set (see §3).
* Every view state is in the URL in one canonical form. A link opens the same list, the same focused row and the same checked rows for any operator with access.
* The last list view of each section (`/<id>?<query>`, without `focus` and `sel`) is the person setting `lastViews`, saved when the person leaves the section or the tab hides; the navigation opens a section at it, so leaving and coming back keeps sort, grouping and filters.
* A personal menu view points to the existing saved view and opens its scoped URL, including the captured project and filters. Delivery keeps its scoped project. Problems reads its severity filter and History reads its actor filter through their existing request paths.
* Agents build and read view links through one operation, with the same code the app uses.

## Non-Goals

* Holding the full active task set in the browser for local filtering.
* Derived columns for `sessions_list` (same pattern; next slice). The brief's goal for `sessions_list` is narrowed to the client part (Conversations uses the new store).
* Server-stored short links (`?s=<hash>`): added only when a real URL length limit is hit.
* Bulk actions. This design defines `sel`, a checkbox per row and keeps checked rows in the URL; the actions themselves are separate work.
* Entity code allocation and resolution. The codec passes codes through unchanged; resolving them (`entity.resolve`) and the redirect direction are the D17 slice's work.
* Node toolchain changes (vendoring, shared binaries, Bun trial).
* Full-text search indexes. `q` stays a substring match.

## Open Questions

* **Eviction of cached lists.** The store keeps the ordered ids of visited lists in memory. Whether and when to drop them is decided from a measurement of real memory use, not a number chosen now; until then a list's ids are dropped when the page reloads.
* **Live Postgres numbers.** Targets are set on a local database. Production is re-measured after rollout with per-operation timing.

## Critical User Journeys (CUJs)

### CUJ 1: Change a filter without losing the screen

* **Given:** `/tasks` shows 100 rows grouped by priority, with counters.
* **When:** the operator clicks the "Failed" counter.
* **Then:** the URL becomes `/tasks?state=failed` (a new history entry); all counters stay visible with their counts; rows stay visible with an "updating" mark; within one server round trip the rows are replaced in place; the list element is the same DOM node; no skeleton appears.

### CUJ 2: Send a view to another operator

* **Given:** the operator has the "Needs me" preset active, grouped by agent, with task A focused and tasks B and C checked.
* **When:** they copy `/tasks/<A>?group=agent&preset=Needs%20me&sel=<B>,<C>&state=failed,waiting` and another operator opens it.
* **Then:** the second operator sees the same filters, grouping, focused row and checked rows, whatever presets they have saved. Rows they cannot see are absent; the link does not fail.

### CUJ 3: An agent links to a view

* **Given:** an agent wants to point the operator at failed tasks in project `fleet`.
* **When:** it calls `view_link` with `{ view: { view: "tasks", state: ["failed"], project: ["fleet"] } }`.
* **Then:** it receives `{ url: "https://fleet.ufobe.com/tasks?project=fleet&state=failed", path: "/tasks?project=fleet&state=failed" }`; calling `view_link` with `{ url }` returns the same view.

### CUJ 4: Type a search

* **Given:** `/tasks` is open.
* **When:** the operator types "hero" with less than 300 ms between keys.
* **Then:** one `task_page` request is sent after the pause; rows stay on screen while typing; the URL ends as `/tasks?q=hero`; one Back returns to `/tasks`.

### CUJ 5: Back and forward

* **Given:** the operator went from `/tasks` to `/tasks?state=failed` to `/tasks/<A>?state=failed`.
* **When:** they press Back twice.
* **Then:** each step shows the earlier list in the first frame from the store, then refreshes in place.

## Technical Plan (Architecture)

### 1. URL view contract

```text
/<view>[/<focus>]?<key>=<value>&...      keys in alphabetical order, defaults omitted
```

* **Views and structured keys.** The [shared vocabulary](../../contracts/vocabulary.json) defines the selectors, keys, enumerated values and defaults.

  | `view` selector | Optional structured keys |
  | --- | --- |
  | `tasks` | `group`, `preset`, `project`, `q`, `sel`, `sort`, `state`, `triage` |
  | `conversations` | `archived`, `group`, `origin`, `preset`, `project`, `q`, `sel`, `sort`, `state`, `steps` |
  | `results` | `project`, `q`, `state` |
  | `delivery` | `group`, `preset`, `q`, `sel`, `sort`, `state` |
  | `projects`, `hosts`, `overview` | None |

* **Common fields.** Every selector accepts `focus`, a nonempty string placed in the second path segment, and `extra`, a map of string-valued query parameters. The codec passes a focus ID or code through without resolving the record.
* **Saved project scope.** Tasks, Conversations, Delivery and History saved under All projects use `scope=all`. This keeps the saved scope when the current focus changes, while still excluding ignored projects. An explicitly named project takes precedence. Older links without the marker continue to use the current focus unless they name projects.
* **Keys, tasks view:**

  | Key | Value | Default (omitted) | `task_page` input |
  | --- | --- | --- | --- |
  | `group` | `priority`, `state`, `project`, `agent`, `host`, `none` | `project` | `group` |
  | `preset` | preset name, a label only | none | not sent |
  | `project` | array of project IDs or `null` for work outside projects | receiver’s project focus | `filter.projectId` |
  | `q` | search text | empty | `filter.search` |
  | `sel` | array of checked row IDs | empty | not sent |
  | `sort` | `changed`, `created`, or either prefixed with `-` for descending order | `-changed` | `sort` |
  | `state` | array of task states | all | `filter.state` |
  | `triage` | `unacknowledged` | all | `filter.untriaged: true` |

* **Conversations.** `archived` and `steps` are booleans. The URL writes true as `1` and omits false. `steps: true` sets `filter.listed: false` to show hidden pipeline and Lab steps. `origin` and `state` are arrays of conversation origins and states. The default group is `project` and the default sort is `-activity`. `toPageParams` passes the filter, group and sort to `sessions_list`.
* **Results.** `state` is an array of artifact states (`stored`, `pending`, `failed`, `deleted`). Additional Results filters (`task`, `execution`, `media`, `since`) and its `group` and `sort` travel in `extra`. See [Results and the artifact viewer](fleet-conversations.md#results-and-the-artifact-viewer).
* **Delivery.** `q` searches the list and accepts a `project:fleet` search term. `state` is an array of delivery stages. The default group is `stage` and the default sort is `since`. The app also reads `range`, `at` and `release` from `extra` for its pace and release views.
* **Lists.** JSON inputs use arrays. The URL joins their sorted, de-duplicated values with commas and encodes embedded commas, `%` and `&` as `%2C`, `%25` and `%26`. A `null` project becomes `-` in the URL. A project ID of `"-"` becomes `%2D`.
* **Canonical form:** keys in alphabetical order, list values sorted, defaults and empty lists omitted, no trailing `?`. Two equal views produce byte-identical URLs.
* **List key:** the canonical query string without `focus`, `sel` and `preset`, prefixed by the view (`tasks?group=agent&state=failed`). It identifies a list in the store and in IndexedDB. Checking rows, focusing and the preset label never create a new list.
* **Focus and `sel` are independent.** The focused row need not be in `sel`; focusing does not change `sel`; checking does not change focus.
* **Presets:** a link carries the preset expanded into explicit keys, plus `preset=<name>` as an inert label. The codec never validates it. The app's preset bar highlights a preset only when the receiver has a preset of that name whose keys equal the URL's keys (the matching that `tasks.tsx` does today); otherwise the label is ignored.
* **History:** a discrete change (counter, grouping, preset, focus, checking a row) pushes a new entry. Search pushes one entry when the operator starts typing and replaces it while they keep typing, so one Back leaves the search. `app/src/url.ts` implements this history behavior.
* **Extra URL parameters.** Parsing places query parameters outside the selected view's structured keys in `extra`. Formatting writes those parameters back alongside the structured keys. Each app view decides which extra parameters to use. The codec's list key excludes `extra`. A version key requires an incompatible change to the grammar.
* **Meaning:** a link is a live query, not a snapshot. Access is the receiver's.
* **Length:** no fixed limit. If a real limit is hit (chat tools, Cloudflare Access, MCP transport), it is recorded and short links are designed then. URLs are never cut.
* **Privacy:** URLs carry search text and preset names into chats and logs; the app renders them as text only.

**Codec.** The [browser codec](../../packages/view-url/view-url.ts) and [coordinator codec](../../go/coordinator/view_link.go) share the vocabulary. The browser exports these helpers.

```ts
parseView(input: string, opts?: { origin?: string | null }): View | null  // a path or full URL; null if not a view or a foreign origin
viewProblem(v: unknown): string | null     // checks a view from outside (view_link): unknown keys or bad values are errors
formatView(v: View): string                // canonical path + query, no origin; defaults omitted
listKey(v: View): string                   // view + canonical query without focus, sel, preset, extra
toPageParams(v: View): PageParams           // filters, grouping and sorting for the list read
```

**Agent operation `view_link`.** In the shared operation table and in the agent operation table (`agent.operations`), so it is available on `/api/ops`, `/api/tools` and the agent MCP endpoints. It is a read operation without database access.

* Input `{ view }` builds a link from the view state. Unsupported selectors, keys and values in the view object return 400. The reply contains `path` and, when a browser origin is configured, an absolute `url`.
* Input `{ url }` parses a codec path or absolute URL and returns `{ view }`. Use the path grammar above. The app can open routes and aliases outside that grammar, such as `/home`, which returns 400 `Not a Fleet view URL` here. An absolute URL from another origin returns the same error when a browser origin is configured. Supplying both inputs or neither returns 400.
* For a specific record, call `entity_card` by code or by `kind` and `id`. Use its `path` with the Fleet origin for the in-app link. Its `url`, when provided, is the external page, such as the pull request on its forge. An execution card can link to its containing conversation or task.

| Accepted `view_link` input | Returned `path` |
| --- | --- |
| `{"view":{"view":"delivery"}}` | `/delivery` |
| `{"view":{"view":"projects"}}` | `/projects` |
| `{"view":{"view":"tasks","q":"view link","project":["fleet"]}}` | `/tasks?project=fleet&q=view%20link` |
| `{"view":{"view":"results","q":"review","project":["fleet"]}}` | `/results?project=fleet&q=review` |
| `{"view":{"view":"conversations","q":"review","project":["fleet"]}}` | `/conversations?project=fleet&q=review` |

| Rejected `view_link` input | HTTP 400 reason |
| --- | --- |
| `{"view":{"view":"executions"}}` | Unsupported selector |
| `{"view":{"view":"projects","project":["fleet"]}}` | `project is not a key of the projects view` |
| `{"view":{"view":"delivery","project":["fleet"]}}` | `project is not a key of the delivery view` |
| `{"view":{"view":"tasks","search":"review"}}` | `search is not a key of the tasks view` |

### 2. List data path (entity store, D4)

* **`app/src/store.ts`** holds an authorized snapshot per canonical list key (rows with sort keys, counts, group summaries, paging cursor, last read time, and error). A list key includes the effective project scope. Mounted lists reconcile the feed. Unmounted lists retain their last snapshot and revalidate quietly when reopened if needed.
* **`useList(kind, view)`** returns the shown rows and their view, counts, groups, paging and retry. Its pending flag is for initial and operator-requested reads. While an explicit query loads, the previous authorized rows stay mounted. Quiet reads keep the progress strip idle and retain normal row and counter tones. A read failure leaves the last confirmed values visible with a retry.
* **Membership.** The store queues affected IDs per list, then sends the same filter, grouping and sort as the snapshot to `list_membership`. Tasks use task changes, including the derived task row. Conversations use the session ID from session, execution, question and event changes. The server decides membership under the current person's access and returns authoritative rows, counts and groups. The store applies them together and skips a state update when the answer is unchanged. A feed event does not establish the old project scope or summary membership, so the same scoped server request decides whether the entity still contributes.
* **Order and paging.** Merge affected rows by the server sort tuple inside the loaded range. Its inclusive upper boundary is the last server-supplied paging cursor, even if that row moves or leaves. An unproven membership or boundary triggers a quiet replacement snapshot. Paging reads the shown list's own query. A refused paging cursor reopens from the first page once and resumes paging.
* **Fencing and recovery.** Feed cursors are opaque. Keep changes delivered during a read for the next batch and fence all replies by the requested list and access generation. A reconnect catches up through the feed cursor. A resync starts a fresh authorized baseline and clears data from the preceding generation.

* **Mounted view.** Tasks and Conversations each use one route for the list and its focused detail. Changing the focused object keeps the list mounted.
* **URL changes and search.** `app/src/url.ts` merges updates into the current URL when they run. The field shows the typed text immediately, and the view and request follow after 300 ms without typing. External navigation ends a pending search so it cannot replace the new view.
* **Selection.** In selection mode the native `RowCheck` sits to the left of the row's state icon. The URL's `sel` carries selected IDs independently of the detail focus.

### 3. `task_page` query: side table `task_derived`

Migration 10 in `go/coordinator/schema.sql` (migration 9 is the artifact store):

* **Table** `task_derived(task_id text PRIMARY KEY REFERENCES task(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED, project_id, agent, host, started_at, open_questions integer NOT NULL DEFAULT 0)`, with the `project_scope` policy on `project_id` (copied from the task).
  * `agent`: harness of the latest (highest `seq`) execution in `preparing` or `running`; null when none runs.
  * `host`: host of the latest execution in any state.
  * `started_at`: earliest `started_at` of the task's executions.
  * `open_questions`: number of questions of the task in state `open`.
* **Functions.**
  * `task_derived_values(p_task)` (SQL) is the one definition of the four values plus the task's `project_id`. It is revoked from PUBLIC.
  * `task_derived_recompute(p_task)` locks the task's `task_derived` row (`SELECT ... FOR UPDATE`, inserting it first when missing), reads `task_derived_values` and updates the row only when a value differs. It does nothing when the task row does not exist (deleted, or not yet inserted: the task's own insert trigger computes it). Revoked from PUBLIC.
  * `fleet_task_derived(p_task)` (`SECURITY DEFINER`) is the entry point the triggers call. It saves `fleet.project_ids`, sets it to `*` with `set_config(..., true)`, runs the recompute and sets the saved value back. A function-level `SET fleet.project_ids` is superuser-only on PostgreSQL 15+ (it failed on PDS18 as the owner role `fleet`). There is no exception block: a failed call's transaction or savepoint rollback restores the setting, and an exception block would open one subtransaction per write.
  * `task_derived_drift()` (`SECURITY DEFINER`, same save and restore) recomputes every task with all projects visible and returns only the tasks the caller may see.
  * The migration drops every earlier variant of these functions before creating them.
* **Concurrency.** Only GLOBAL writers change the trigger columns: execution-scope ingest writes `observation`, `last_seen_at`, `harness_version` and totals ([data foundation §12](fleet-data-foundation.md), where this rule is recorded). GLOBAL writers run one at a time, so recomputes cannot race. The row lock is a second guard in case the rule is broken later; a `task_id` move recomputes the two tasks in ascending id order. *An advisory lock per task was the first choice; it exhausts the shared lock table when one transaction writes 20,000 tasks.*
* **Triggers:** `AFTER INSERT OR DELETE OR UPDATE OF task_id, state, host_id, harness, started_at, seq ON execution` (`seq` because agent and host are "latest by seq"), `AFTER INSERT OR DELETE OR UPDATE OF task_id, state ON question`, and `AFTER INSERT OR UPDATE OF project_id ON task`. The column lists keep heartbeats and output writes from firing the recompute.
* **Change feed:** a `task_derived_change` trigger calls `fleet_change`, replaced (`CREATE OR REPLACE`) with one more branch: table `task_derived` gives kind `task`, id and task id `task_id`, and the row's `project_id`. `task.updated_at` does not move on derived changes.
* **Backfill:** the migration sets `fleet.project_ids` to `*` itself and inserts one row per existing task from `task_derived_values`, before the change trigger exists, so it writes no change row per task.
* **Indexes:** `execution_task_seq ON execution(task_id, seq DESC)`, which replaces `execution_task`, and `task_priority_order ON task((CASE priority ...), seq DESC, id)` for the default page order. No indexes on `task_derived(agent|host)`: the group order uses `coalesce(...)`, which plain indexes cannot serve.
* **Query** (`taskPage`, `go/coordinator/tasks.go`). The CTE with correlated subqueries is removed. Filters: `state`, `projectId` (one id, null, or a list of both), `search`.
  * The page joins `task_derived` (LEFT JOIN, so a task missing its row still lists with empty values) only where it is needed: for agent and host grouping the order needs it; otherwise the page is chosen on `task` alone and only its rows are joined.
  * `taskSummary(q, filter, group, groupCounts)` returns per-state counts (the `WHERE` without the state filter, so every counter keeps its number) and group summaries (joined only for agent and host). `page` and `list_membership` both use it.
  * The group expression comes from the fixed Go `taskGroups` map (`taskGroup` and `groupOf`); an unknown group is rejected, and only the selected map values are interpolated.
* **Cost after the change.** The page read is an index-ordered read of `n` rows. Counts and group summaries remain a scan of the matching rows on plain columns.
* **Drift check:** `task_derived_check` reads `task_derived_drift()` and returns `{ checked, drifted: [{ taskId, stored, expected }] }` for the caller's projects; `checked` counts the same tasks. Used by tests and exposed as the read operation `task_derived_check`.

### 4. List rules

The asserting filter check was deleted on 2026-11-25 ([checks per change](fleet-delivery-pipeline.md#checks-per-change)). A change to the list path is checked live on the deployed site against these rules:

* the `[data-ui=data-list]` element is the same node before and after a filter, grouping, "All", preset, focus and check change;
* no `.skeleton` appears after the first load;
* every state counter that was visible stays visible during a change (checked each animation frame);
* typing "hero" with 60 ms between keys sends exactly one `task_page`;
* each filter and grouping case settles within 300 ms at 20,000 tasks;
* after Back, rows are present in the first animation frame after `popstate`;
* focusing a row does not change `sel`, and checking a row does not change focus;
* a URL copied from one page and opened in a second page reproduces focus, `sel`, filters and grouping;
* `task_page` over HTTP: median under 300 ms at 20,000 tasks per case.

## Alternatives Considered

### Alternative A: Selection only in the path, or only in `sel=`

* **Pros:** one concept.
* **Cons:** the path alone cannot hold checked rows for bulk actions; `sel=` alone breaks every `/tasks/:id` link and the detail route.
* **Reason for Rejection:** Rejected by author: focus and checked rows are both needed and kept independent.

### Alternative B: Rewrite the query only, no stored values

* **Pros:** no schema change; computing values for page rows only is enough for display fields.
* **Cons:** grouping or ordering by agent or host needs the value for every matching task, so the unfiltered grouped list keeps a subquery per task and grows with execution history.
* **Reason for Rejection:** Rejected by author. The review (zoom-out lens) contests this and asks for a measurement first; the owner kept stored values, accepting their upkeep (triggers, row-level security on the side table, a drift check).

### Alternative C: Stored columns on `task`, written by triggers

* **Pros:** no join.
* **Cons:** every derived change would run `task_touch` (moving `task.updated_at`, which the list shows and the rollback export selects on) and add task change rows with no task edit; derived writes would contend with operator edits on the same task row; `task` row-level security and derived values would be coupled in one table.
* **Reason for Rejection:** Rejected by author after review: the side table keeps derived writes off the task row.

### Alternative D: Stored values written by coordinator code

* **Cons:** every write path, including legacy ones, must remember the update; a missed path drifts silently.
* **Reason for Rejection:** Rejected by author: triggers cover every path, as the change log does.

### Alternative E: Deferred recompute by the coordinator after commit

* **Pros:** no lock coupling.
* **Cons:** one more loop that must not stall; lists lag behind executions.
* **Reason for Rejection:** Rejected by author: triggers keep values current at commit with no extra loop.

### Alternative F: Per-component list state, or a page cache keyed by URL

* **Cons:** per-component state still starts from IndexedDB or a skeleton on Back; a URL-keyed page cache updates a changed task in each cached page only after membership runs for that page.
* **Reason for Rejection:** Rejected by author: D4's normalized store updates a record once for every list.

### Alternative G: Another front-end stack

* **Pros:** see the brief (fine-grained updates, no npm for WASM).
* **Cons:** the causes are the data path and the query, which carry over; the rewrite costs `packages/ui`, the design book and `check:design`.
* **Reason for Rejection:** Rejected by author.

--------------------------------------------------------------------------------

## Non-Functional Requirements

* **Performance:** targets in Goals; the check measures them.
* **Write cost:** an execution or question write that changes a watched column adds one function call, one row lock and at most one write of `task_derived`.
* **Security:** `fleet_task_derived` sets `fleet.project_ids` to `*` for its own call, so it reads all of one task's rows whatever the writer's scope. It takes only a task id, writes only `task_derived`, and copies the task's `project_id`, so reads of `task_derived` and its change rows stay scoped. `view_link` builds URLs only on the configured origin and never includes credentials. A shared link grants nothing.
* **Rollout and rollback:** migration 10 is additive. The reading code ships in the same release. If values drift, `task_derived_check` finds them; re-running the recompute for the drifted ids repairs them: `SELECT fleet_task_derived(id) FROM unnest(ARRAY[...]) AS id` as the owner role. The old query stays as the reference in the tasks test.

--------------------------------------------------------------------------------

### Additional Resources

* [fleet-operator-app.md](fleet-operator-app.md) (D3 offline copy, D4 entity store, routing)
* [fleet-data-foundation.md](fleet-data-foundation.md) (§2 task, §12 concurrency model, G2 derived values)
* [design-system decisions](../design-system/decisions.md) (D17 entity codes, OR-22 via owner rules)

### Future Improvements

These targets remain in the backlog; polishing them is not the critical path for project/PM/first-task and Lab control breadth. Existing acceptance targets above are unchanged.

* Not qualified: the deployed SSE list-update path after a real write. Source and fixture checks alone do not establish that live-chain observation; a read-only URL smoke does not either.

* **Toolchain:** follow [fleet-stack.md](fleet-stack.md#toolchain). Its selected Node22/pnpm10 and native TypeScript paths supersede the old vendoring/Bun proposal; those rejected options are not remaining work for this topic.
* Not built: optimizing the per-session subqueries in `go/coordinator/sessions.go` with the proposed side-table pattern. This remains performance work, not a new requirement to launch a first supervised task.
* **Overview** already uses one grouped `task_page` call with `group: "project"`, `groupCounts: true` and `limit: 1` (`app/src/views/overview.tsx`); the old per-project-call follow-up is complete.
* **Per-operation timing:** coordinator request spans are implemented in `go/coordinator/telemetry.go`; their live availability is a separate [telemetry](fleet-telemetry.md) observation. Not built: the separately proposed slow-query log. A span mechanism alone does not establish production query latency.
* **Counts at very large sizes:** cached counters if a measurement shows counts dominate.

--------------------------------------------------------------------------------

## Implementation

Built: the codec `packages/view-url/view-url.ts`; `task_derived` and its triggers in `go/coordinator/schema.sql`; the query in `taskPage` (`go/coordinator/tasks.go`); the entity store `app/src/store.ts` with `app/src/offline.ts` (`tests/ui/store.test.ts`).

Built: `view_link` is registered by `op` in `go/coordinator/view_link.go`, with generated request/reply types.

### Verification

* Build and tests: `pnpm run build`; `pnpm test`.
* List rules: a live check on the deployed site (§4).
* Design: `pnpm run check:design`.

--------------------------------------------------------------------------------
