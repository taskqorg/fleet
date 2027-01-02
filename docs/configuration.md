# Configuration

Where each setting lives, how settings resolve, what a project file holds and what a host needs. Settings organise existing mechanisms: no new services, mandatory forms or universal inheritance tree. Allocation of hosts and accounts is in [work allocation](work-allocation.md); the harness boundary in [runtime integration](runtime-integration.md); connection records in [connections](designs/fleet-connections.md); people and host secrets in [people and access](designs/fleet-people-access.md).

## Canonical homes

| Home | Contains | References rather than copies |
|---|---|---|
| Shared catalogue | Agent configurations, role instructions, skills, tools, methods and pipelines. | Canonical definition files and their dependencies. |
| Project | Purpose, rules, repositories, environments, roles, workflow overrides, recommended methods, delivery rules. | Shared definitions, project definitions and project materials. |
| Agent configuration (profile) | Harness, model, effort, instructions, MCP servers, sandbox and mode. | Role and skill definitions, tool capabilities. |
| Method or pipeline | Input and output contract, implementation choices, steps and transitions. | Agent configurations, tools and required capabilities. |
| Host or environment | Installed software, project roots, working-area preparation, placement settings. | Connection identities, shared host capacity. |
| Connection | Service access, accounts, quota pools, permitted use. | Protected credentials; never copied into prompts or definition files. |
| Assignment | Outcome, inputs, explicit choices, requirements, budget. | Project context and selected definitions. |

The catalogue indexes definitions; it is not another editable copy. A project references a shared profile and adds its own requirements without cloning it. Checked-in files: `config/catalogue.json`, `config/agents/<id>.json`, `config/pipelines/*.json` ([config/README.md](../config/README.md)). Projects are not checked in: they live in the store (`project_create`, `project_update`).

## Project context

The project repository is the default home for instructions, requirements, pipeline definitions and small materials; large assets stay elsewhere and are referenced from project files or task inputs. A project needs no code repository.

Tasks expose their inputs and results; pipelines expose their definitions and settings. Each step gets its relevant instructions and materials; other context stays discoverable. Context selection neither grants nor restricts access.

Ordinary sessions run one-off work and experiments without a pipeline. Formalise a method when repetition warrants it; repeated work uses accessible definitions, not conversation history. Execution history does not make an experiment a project standard: changing project rules or recommended methods is an explicit action. Validate this baseline on real projects before adding material catalogues or a prescribed project directory layout.

### Pinned instruction sources

A project may declare `contextSources` in its versioned settings. Each entry names one declared `repos[].id`, an exact full commit, required `core` files and optional `linked` files with SHA256 digests. Paths are relative regular Git blobs; commands, credentials, checkout paths and unknown fields are not accepted in the descriptor. This is a project reference to source ownership, not another rules registry.

The host must already have a matching repository-labelled environment and a checkout with the declared origin identity under its permitted project roots. Source Git metadata and object storage must be host-user owned within permitted roots; symlinked object layouts and alternates are unsupported and rejected, while ordinary linked worktrees retain their eligible common directory. When a start does not find the declared commit there, it runs one `git fetch origin` in that checkout (only when Git's effective origin URL, after any rewrite, is still the declared one), with the repository's `connection` when one is declared and a 60-second limit, and checks again. A commit still missing is refused, with the fetch error when the fetch failed. Otherwise Fleet reads the declared Git objects locally: no clone, lazy fetch, replacement objects, working-tree file reads or content filters. Readiness and agent start reject unavailable, invalid or mismatched sources before native consumption with an `instruction-source-*` reason, except the start of a [run without a checkout](contracts/execution-and-dispatch.md), which goes on without the sources and says so in its instructions. Readiness does not download or repair the dependency, so it can report a missing commit that the next start fetches. Existing checkout and connection authority still applies to every source binding; a source environment does not replace the primary repository checkout.

The existing `projectSnapshot` freezes these references for an execution. The executor stages verified files under `FLEET_INPUT_DIR/context-sources/<repo>/<revision>/<path>`, inserts core bodies in declared order into its resolved instructions, and lists linked paths/digests for reading when relevant. The descriptor should name only required core and relevant area files, not an entire repository. Explicit source pins take precedence over ambient/latest discovery; project rules take precedence on shared-rule conflicts, and conflicting declarations remain visible. No automatic pin update occurs.

The preparation receipt retains source identities/digests and the exact assembled instruction hash. Strict profile-definition text limits remain separate from trusted resolved source text. See [runtime instruction delivery](runtime-integration.md#resolved-instruction-delivery) for harness mapping and resume limitations. Projects without this setting and program-only execution do not acquire a new source dependency.

## Project settings

Every setting is per project; absent key means the default below. The repository ships no project files; a test configuration's `projects/<id>/project.json` (`tests/fixtures/projects/`) seeds a database that lacks it. `projectSettings` in `go/coordinator/projects.go` validates it: a wrong type or enum value fails the project (500 `Invalid project setting <key>`); an unknown key is kept out and listed in `unknownKeys`, never dropped silently.

| Key | Default | Values and effect |
|---|---|---|
| `id`, `name`, `contextFiles` | required | `contextFiles` are paths inside the project directory, served by `project_context`. |
| `description`, `domain` | none | The project head shows `description · domain` muted after the name. `description`: one line, at most 160 characters; `domain`: a bare host name (`revilio.com`). A wrong value is refused (400). Agents set them with `project_update` and read them in `project_list`, `project_detail` and `project_view`. |
| `color`, `pattern` | automatic | The project's identity colour and the bar of its tile ([project tile](design-system/controls/project-tile.md)): `color` one of rose, violet, sky, teal, lime, sand, coral, slate (absent: the stored automatic colour, the least-used one when the project was created, `autoColor` in `project_list`); `pattern` `solid` or `hatch` (absent: solid). Another value is refused (400). |
| `capability`, `recommendedMethod` | none | Project recommendation for the catalogue. |
| `repos[]` | `[]` | `{id, remote, forge: github\|gitlab = github, host?, defaultBranch = main, connection, path}`. `remote` required; `host` optional override for self-hosted instances when inferred host needs verification. |
| `contextSources[]` | `[]` | Optional pinned instruction sources: `{repo, revision, core:[{path,sha256}], linked?:[{path,sha256}]}`. Full 40-character commit and SHA256 digests; repository and host environment must already be declared. See [pinned sources](#pinned-instruction-sources). |
| `environments[]` | `[]` | `{hostId, checkoutPath, repo?, nativeBun?}`. A host's environment `checkoutPath` is allowed there by itself. The host's `FLEET_PROJECT_ROOTS` adds other directories. See [native Bun](#native-bun) for the scoped pin. |
| `roles` | `{}` | Role name to profile id (`pm`, `worker`, `reviewer`, ...). `session_start` takes a role, a profile id or a preset. |
| `presets[]` | `[]` | What a new conversation does: `{id, name, description?, role?, profile?, access: read\|write = write, branch = access is write, starter?}`; a role the project maps or a trusted profile is required; write access needs `branch: true`. Empty: Fleet's system presets. A role the project does not map falls back on the preset's profile ([start a conversation](designs/fleet-conversations.md#start-a-conversation)). |
| `worktree.envMode` | `worktree` | `worktree` \| `local`. Not built: `local`; a session in a git checkout always gets a worktree. |
| `worktree.baseRef` | `null` | Explicit base ref; wins over `startFromOrigin`. A full commit SHA is fetched from origin first and must exist there; Fleet sets it for a reviewer started with `reviewHeadSha`. |
| `worktree.startFromOrigin` | `true` | Fetch, then branch from `origin/<defaultBranch>` of the first repo. A new worktree whose fetch fails twice does not start ([no start without origin](designs/fleet-route-health.md#no-start-without-origin)). |
| `worktree.branchPrefix` | `fleet` | Session branch `<prefix>/<sessionId>`. |
| `worktree.linkPaths`, `worktree.sharedDirectories` | `[]` | Relative paths symlinked from the main checkout into the worktree (`.env`, `node_modules`); only existing, non-escaping paths. Secrets in them stay per environment, never in Git. |
| `scripts.setup` | `null` | Runs once in a new worktree with `FLEET_ROOT_PATH`, `FLEET_WORKTREE_PATH`, `FLEET_SESSION_ID`, a cleared environment (`PATH`, `HOME`, `SSH_AUTH_SOCK`, `LANG` only). Failure stops preparation (`setup-failed`). Per start `setup: run\|skip` (default run). |
| `setupStart` | `wait` | `wait` \| `background`. Not built: `background`; the agent always starts after setup. |
| `scripts.check` | `null` | A short command each [full readiness check](contracts/execution-and-dispatch.md#readiness-and-placement) runs in the checkout on every bound host; a non-zero exit is a readiness gap. |
| `scripts.teardown` | `null` | Runs at session finish before worktree removal; same environment as setup. |
| `cleanup.keepWhen` | `["uncommitted","unpushed","teardown-failed"]` | Reasons to keep a worktree at teardown: `uncommitted` (dirty, Fleet links excluded), `unpushed` (commits on no remote branch; not checked on delivery, when the accepted work may sit on a deleted, squash-merged branch), `teardown-failed` (the teardown script failed). Otherwise it is removed and the branch deleted with `git branch -d`; after the task is accepted ([worktree on delivery](designs/fleet-system-management.md#worktree-on-delivery)) with `-D`, since a squash-merged branch is unmerged locally. |
| `integration.mode` | `pr` | `pr`: branch, pull request, merge after checks. `direct`: push to the default branch. |
| `integration.mergeMethod` | `squash` | `squash` \| `merge` \| `rebase`. |
| `integration.autoMerge` | `true` | Fleet can request provider auto-merge through required checks and the merge queue when configured. With `false`, the PR or MR stays open for a reviewer or the owner, and the owner can approve [the merge of one commit](contracts/project-publishing.md#the-owners-merge). |
| `integration.autoAccept` | `null` | Auto-accept and complete a task once its linked PR merges and delivers (`null` follows `integration.mode == "pr" && integration.autoMerge`); `false` keeps an `acceptance` question open for a person. |
| `integration.staleBaseDays` | `7` | Integer `0`–`3650`. Before review or CI (`publish_draft`, detached `reviewHeadSha` checkout, and managed `rerun_failed`), a branch whose merge base is more than this many days older than `origin/<defaultBranch>` is updated from the base branch (or refused for read-only review/rerun). `0` disables the check. |
| `integration.branchUpdateMethod` | `"rebase"` | `rebase` \| `merge`. Repository policy used when updating a stale PR branch from its base branch (`taskqorg/fleet` requires `rebase`). Conflicts abort cleanly with `rerere` disabled and name the conflicting files without automatic resolution. |
| `integration.visualAcceptance` | `"agent"` | `agent` \| `person`. Who accepts a [visible result](contracts/task-lifecycle.md): an independent agent (with missing evidence only against the approved design), or only a person. Only a signed-in person changes this setting, `integration.visualConditions` and `approvals`. A single task asks for a person with its own `acceptance: human`. |
| `integration.visualConditions` | `"Matches the approved design. Deviations go to the owner."` | 1 to 2,000 characters. The accepting agent reads this text before it accepts, and its acceptance keeps it. |
| `identity` | `null` | `{name, email}` for `GIT_AUTHOR_*`/`GIT_COMMITTER_*` of agent and delivery commits. |
| `errors.bugsink` | `[]` | Names of the Bugsink projects holding this project's errors (`^[a-z0-9][a-z0-9_-]{0,63}$`, else 400 `Invalid project setting errors.bugsink`); a Bugsink alert's problem belongs to the project that names its Bugsink project ([error tracking](designs/fleet-error-tracking.md#4-agent-read-access)). |
| `errors.ignore` | `[]` | Substrings of a Bugsink issue's title (non-empty, at most 200 characters, else 400 `Invalid project setting errors.ignore`); a matching issue opens no needs-you problem and stays in Bugsink ([error tracking](designs/fleet-error-tracking.md#5-alerts-become-problems)). |
| `data` | `"internal"` | The project's data class, `public`, `internal` or `personal` (else 400 `Invalid project setting data`); the access approval card states it ([project access](designs/fleet-project-access.md#personal-data)). |
| `risks` | `{}` | Risk per action for approval cards, `{action: free\|reversible\|radical}` (else 400); unnamed actions keep the defaults ([approvals](designs/fleet-telegram.md#approvals-approvalsgo)). |
| `approvals` | `{}` | Approvers per action, `{action: [person e-mail]}` (else 400); unnamed actions keep the default approvers ([approvals](designs/fleet-telegram.md#approvals-approvalsgo)). |
| `outsideConnections` | `[]` | Names of the API connections and files grants the project offers to its people's external agents ([outside-agent connections](designs/fleet-project-access.md#outside-agent-connections)). It grants nothing by itself: the connection's own access still decides. A change needs Fleet administration access. A list of strings, else 400 `Invalid project setting outsideConnections`. |
| `taskRunBudget` | `15` | The number of agent runs at which a task asks for a look; it stops nothing by itself; `0` turns it off. Accepts whole numbers (`0`–`9007199254740991`) in any JSON form (`2`, `2.0`, `2e0`), else 400 `Invalid project setting taskRunBudget` ([run budget](contracts/task-lifecycle.md#run-budget)). |
| `artifact_locations`, `artifact_rules` | `null`, `[]` | Hosts that must hold the project's artifacts and retention rules ([data foundation](designs/fleet-data-foundation.md)). |

Not built: `integration.mode: direct` for agent sessions (publication tools always open a PR or MR; `direct` applies to artifact delivery only); a merge method read from the repository default.

Example `project.json` (shortened):

```json
{"id":"example","name":"Example","contextFiles":["rules.md"],
 "repos":[{"id":"main","remote":"git@github.com:taskqorg/example.git","forge":"github","defaultBranch":"main","connection":"example"}],
 "environments":[{"hostId":"owner-mac","checkoutPath":"/Users/kirs/Projects/example"}],
 "roles":{"pm":"pm","worker":"coding-worker","reviewer":"claude-reviewer"},
 "worktree":{"branchPrefix":"fleet","linkPaths":[".env.local"],"sharedDirectories":["node_modules"]},
 "scripts":{"setup":"mkdir -p dist"},
 "integration":{"mode":"pr","mergeMethod":"squash","autoMerge":true},
 "identity":{"name":"fleet-bot","email":"fleet-bot@users.noreply.github.com"}}
```

### Failures are visible

The system helps and never stalls silently. Setup failure, expired credential or binding, teardown failure, unknown effect, merge conflict, dirty checkout: each is recorded as an event on its execution with a reason code and is readable by people and agents through the same API and MCP. Nothing is retried or deleted silently; a kept worktree waits for a later cleanup procedure.

Not built: a single attention view over these failures that an operator, architect or supervisor agent can take and assign. Its model (new entity or existing execution states and events) is decided with the data model.

### Not decided

Needs seen in the owner's repositories with no setting yet: submodules (pilotq); per-worktree ports for parallel dev servers (cs, abuse-bot); a canonical check command `scripts.check`; deploy environments per branch with an explicit-request flag for production (cs `main` DEV, `live` PROD); a per-start `baseRef` for hotfixes; containerised harness wrappers; auto-merge per pull request source (bot versus agent). Production deploy and releases stay separate actions on an explicit owner request.

## Project setup

Add a project by the [`add-project` skill](../config/skills/add-project/SKILL.md), inside Fleet or through the [external agent hub](designs/fleet-people-access.md#agent-access-hub-outside-agents). Projects › New uses the same `project_create` operation.

- A GitHub connection needs these read tools: for the Delivery page `pulls_open`, `pulls_closed`, `runs_in_progress`, `runs_queued`, `runs_completed_pr`, `runs_completed_mq` and `releases`; for delivery history (fleet repository) also `pulls_closed_page`, `releases_page`, `workflow_runs_day`, `workflow_runs_sha` and `run_jobs`; for CI runners `org_runners` and `runs_recent`. To find a repository, a GitHub connection has `repos_search` and a GitLab connection `projects_search`. A new connection gets every provider tool. An existing connection does not get a tool that a later release adds to the provider: grant it with `connections_set_tools`. For example, without `runs_completed_pr` Delivery never shows a failed pull request, and without `runs_completed_mq` never one removed from the merge queue.
- Harness accounts are bound per role on the chosen hosts (`account_*` operations; a missing binding is a login handoff).
- Bugsink: [error tracking setup](designs/fleet-error-tracking.md#7-onboarding-a-project).

### Prepare a project checkout

`project_prepare_checkout {projectId, requestId, hostId?}` uses the same project edit and host binding authority as `project_update`. Omit `hostId` to target all online executor hosts in scope. Each target returns an execution ID or a reason it could not start. Repeat the same request ID to retrieve the original dispatch. After a failure, use a fresh request ID to check again.

The executor prepares the primary repository under its home directory in `Projects/<projectId>` on macOS and `projects/<projectId>` on Linux, including Windows through WSL. It uses the declared repository remote and existing host credentials. An existing binding is checked in place. An existing checkout must match the repository and is preserved, including local work. An unoccupied standard path receives a staged clone. Git, access, path and disk errors are reported through `execution_status` without raw credential-bearing output.

Fleet records who requested each job and appends the environment after the executor confirms the checkout. Concurrent changes to the repository or target binding require a fresh request. A successful result links the queued readiness execution in `execution_status.readinessExecutionId`. Read that execution for the actual checks, or run `project_readiness` to request fresh observations.

### Remove a project from a host

An operator with full access previews `host_project_remove` for one project and host, then confirms using the same `requestId`. Confirmation fences new placement for that pair. Existing runs and commands drain before Fleet sends `host-project-cleanup-v1` to a capable executor. The binding remains until a clean baseline is confirmed against the previewed binding. Cleanup stops on files or refs whose ownership or recoverability cannot be proved. Shared human checkouts stay intact. An explicit `project_prepare_checkout` for that host verifies the checkout before Fleet can place the project there again.

While cleanup runs, Fleet pauses new or changed bindings on that host. Other projects' existing checkout paths are protected, including aliases. The executor replays unfinished cleanup after a restart. If Fleet receives an unconfirmed cleanup outcome, confirm the same removal again while the placement fence stays in force. If an existing checkout at the standard Fleet clone path has no ownership marker, the host operator must preserve or relocate it before retrying. Fleet keeps the binding until that path is accounted for.

### Automatic preparation and per-host readiness

1. **Trigger.** `project_create` with a valid primary repository remote (`repos[0]`) and `project_update` that adds a repository, changes the primary repository remote, or enables `execution.forge` on a project with a repository automatically start one preparation wave across all eligible executor hosts in the same transaction. When an update changes environments or repositories and environments are declared, Fleet queues a fresh readiness check for each registered environment host. The check must pass before a run that needs an environment uses those settings on that host. When a check of the current settings ends only because the forge could not be read (every check that is not `ok` is an unknown forge check, none failed), Fleet queues the check on that host again by itself, after the pause that login checks without a verdict use (5 minutes after the first such check in a row, then 3 h 20 min, doubling up to 53 h 20 min), also after a coordinator restart, until it passes or the forge is read; waiting runs are then placed without action by a person. A settings change or a `project_readiness` request checks at once. A check queued while waiting runs are held, by a person or by Fleet, keeps them held until it passes. The daily readiness check and a host that reconnects also check again and start the pause over. One merge probe has 20 seconds for all its provider reads, and a read that runs out of it is reported as timed out. There is never more than one open check per project and host, and a settings change or a newer check replaces the repetition. A known failure, even beside an unknown forge result, is not repeated: recheck with `project_readiness`. A profile-only update retains matching observations and queues no preparation. Project creation and updates still succeed when no executor host is online. Replaying the same `requestId` returns the original reply without starting a second wave.
2. **Eligible hosts.** Every live executor host (`host.executes()`) that the directing actor may bind (`checkoutHostGranted`) and whose holder may run the project (`holderMayRun`).
   - Online hosts advertising `prepare-checkout-v1` receive `prepare_checkout` (clone or verify in place, bind `environments[]` on success) followed by `readiness` (checking `checkout`, `remote`, `FLEET_FORGE_REPOSITORIES` / `forge`, `forge-merge`, `accounts`, and `execution.tools`). When `prepare_checkout` fails, Fleet still queues `readiness` without binding `environments[]` so repository-list and access gaps are reported alongside the checkout failure.
   - Online hosts without `prepare-checkout-v1` are recorded as unsupported without blocking other hosts.
   - Offline hosts are recorded in per-host readiness as `offline` (`unknown`), never silently omitted or reported as ready; they are not treated as missing keys.
3. **Owner action for missing access.** Keys, forge tokens, and `FLEET_FORGE_REPOSITORIES` entries stay with the owner; Fleet never edits host secrets or service environment variables. Once all dispatched hosts in a wave settle (or after a 2-minute wave grace if a host goes offline mid-wave), Fleet reconciles owner-actionable gaps (`forge-repository-not-granted`, `forge-credential-store-missing`, `connection-missing`, `known-hosts-missing`, `connections-unconfigured`, clone/`ls-remote` auth or repository denial, and `forge-merge` permission denial) and maintains **at most one** open `owner_action` question per project (`data.ownerActionReason: "project_preparation"`), addressed to the Fleet owner. A project whose readiness is `ready` opens none and an open one is withdrawn; the host gap stays on the project page.
   - The question names the project, repository, and each affected host with its exact missing items (no raw secrets, UUIDs, or commit SHAs).
   - A later wave updates the open question if the missing set changes, and withdraws it automatically once no owner-actionable gap remains.
   - Answering the question triggers a fresh preparation and readiness pass on the unready hosts.
4. **Readiness view.** `ProjectSetup` carries the [project readiness](contracts/execution-and-dispatch.md#project-readiness) answer with its items and one row per host. `Projects › Setup › Readiness` shows it.

### Repository hygiene

After preparing a checkout, run `project_readiness`, then read the finished check and the project's readiness status. Fleet checks the repository's source-branch removal setting and each bound host's effective worktree cleanup policy. A missing setting is a readiness gap. An unreadable setting stays unverified.

A Fleet owner can preview one declared repository with `project_forge_hygiene_apply`. Supply its `projectId`, `repoId`, a non-empty `reason` of up to 4000 characters, the `settings` to enable, and `preview: true`. Use readiness findings to choose the repository and settings. Inspect the live values and planned changes. To apply, send the same selection and reason with `preview: false` and the returned `previewToken`. Changed repository identity or settings require a fresh preview. The update uses the provider's stable repository ID to protect against a path reassignment. [GitHub ID update in Octokit](https://github.com/octokit/octokit.net/blob/main/Octokit/Clients/RepositoriesClient.cs#L2618-L2626)

- GitHub supports `delete_branch_on_merge` (Automatically delete head branches). [GitHub repository settings API](https://docs.github.com/en/rest/repos/repos#update-a-repository)
- GitLab supports `remove_source_branch_after_merge` (the default for new merge requests) and `only_allow_merge_if_pipeline_succeeds` (require a successful pipeline). A skipped-pipeline gap still needs separate remediation. [GitLab project settings API](https://docs.gitlab.com/api/projects/#edit-a-project)
- For host cleanup findings, use the documented `cleanup.keepWhen` values. Custom teardown scripts work inside the Fleet worktree.

Set up the [dedicated coordinator forge connection](designs/fleet-connections.md#forge-hygiene-credentials) in System › Access. Apply reports the provider readback, audit ID and queued readiness checks. Read readiness status after those checks finish to confirm the relevant Problems cleared.

### Repository access

Credentials stay on the environment where the native tool reads them; Fleet records only which connection a repo uses. The executor gives each execution only the project's credential: the SSH key `<FLEET_CONNECTIONS_DIR>/<connection>/id_ed25519` with `<FLEET_CONNECTIONS_DIR>/known_hosts` (`go/executor/git_access.go`); the ambient SSH agent and `~/.ssh` config are not used for project git. Agent and delivery git runs non-interactive, with hooks off and cleared environment. Projects on one OS user can still read each other's files through a shell; full separation needs a separate environment.

An agent that needs an API key asks the owner with `connections_key_request` instead of handling a value; the owner pastes the value into Fleet ([key requests](designs/fleet-connections.md#2-keys)).

GitLab group `gradus` on gitlab.ufobe.com uses one connection, `gradus-gitlab`: the GitLab user `fleet-gradus`, a Developer of the group, so every current and future project of the group is covered without a per-project step. Its SSH keys are each host's `gradus-gitlab/id_ed25519`; its personal access token (scopes `api`, `read_repository`, `write_repository`) is in the hosts' `FLEET_FORGE_CONFIG_DIR/glab/config.yml` for merge requests and in the API key connection `gradus-gitlab` (gitlab provider, base URL `https://gitlab.ufobe.com`) for pipelines, job logs and retries.

GitHub repositories with `connection: "github"` need no key on the host. The executor asks the coordinator for a token of the read-only GitHub App that reads that one repository's contents for at most an hour (`POST /api/hosts/git-read`, `go/coordinator/git_read.go`; `go/executor/git_read.go`). It uses it for its own Git reads: checkout preparation and cleanup, readiness, and the fetches before a run. The coordinator answers only for a live execution on the asking host and a repository of its project, and each issue is an audit row `gitRead` of the project. The executor keeps a token in memory until 10 minutes before its end and gives it to the Git process through a pipe. A refusal fails the read with its reason; the host's SSH login is not tried. The agent does not get the token: its own Git commands keep the host's access. Publishing tools read and push with the forge login. Placement takes a host only when its executor reports `git-read-v1`.

Not built: fine-grained PAT helpers, `gh` keyring bindings, and package registry and cloud credentials per connection.

### Coding execution

Projects may set `execution.tools` to `node`, `pnpm`, `browser` and `podman`, `execution.forge` to `true`, and `execution.environment` to a dev environment ([project environment](#project-environment)). Optional `execution.profiles` lists trusted profile IDs to which these requirements apply; absent or empty applies to every profile. Other profiles retain their granted native capabilities and placement. For example, `execution.profiles: ["coding-worker"]` leaves a `pm` profile outside these requirements. Applicability is frozen with each execution's project snapshot; existing snapshots and history are not rewritten. Project readiness checks coding requirements only for applicable effective role profiles and their harness accounts. Placement applies explicit host choices and tries the conversation’s preferred account first among eligible candidates. The resolved project revision’s subscription order list and any current placement allowlist bound fallback. See [subscription placement](designs/fleet-people-access.md#6-dispatch). Placement requires the host's corresponding tool capabilities and a repository-specific forge grant. Before starting the model, the executor runs tool checks with the selected managed HOME. The browser check validates the project binding, starts the host-side Playwright adapter used by MCP and reads a synthetic local page. A production binding also requires a successful readiness probe. The agent checks preview server reachability after starting its project server. Missing prerequisites remain visible as `coding-tool-unready` or `project-forge-unready`. A failed `node`, `pnpm` or `podman` check also records why: the exit status, timeout or start error, and the last 500 bytes of the command's stderr with credentials redacted.

The release pins Playwright (playwright-core) and Chromium (chrome-headless-shell) in `config/tool-pins.json`; the executor sets `FLEET_PLAYWRIGHT_MODULE` and `FLEET_BROWSER_EXECUTABLE` to them ([host updates](designs/fleet-host-updates.md#3-per-kind)). A release without tool pins keeps the host's own values. These are tool paths, not personal configuration. Browser operations reach native agents as `project-browser` MCP tools (`navigate`, `read`, `evaluate`, `click`, `fill`, `press`, `drag`, `emulate`, `screenshot`, `close`), outside the native shell sandbox and under the existing owned MCP lifecycle. Chromium is a selected owned dependency, so its separate process group is registered and fenced with the execution; it uses a new temporary profile. Shell Chromium is unsupported; agents must close their browser after checks.

Fleet's production browser grant uses the [site-agents identity](designs/fleet-people-access.md#agent-access-to-the-web-app) at `https://fleet.ufobe.com`. Store the Access pair once in the coordinator's secret directory using the [deployment procedure](../deploy/infrastructure/README.md#production-project-browser). The adapter sends `CF-Access-Client-Id` and `CF-Access-Client-Secret` and checks that `POST /api/ops/me` returns a 2xx response with `email: "site-agents"`. The coordinator is Fleet's production authority. Legacy host-local Fleet production entries are ignored.

At startup and every 10 minutes, eligible hosts check real navigation and the `site-agents` identity on the production origin. `hosts_list` and `host_diagnose` report `browser-production-unready` in the host observation when credentials, runtime or identity checks are unavailable. A first or overdue check is unknown on a granted host. Routine refreshes retain the last current observation. This observation is available independently of any agent launch.

`FLEET_BROWSER_BINDINGS` names a private executor-owned JSON file keyed by project ID. A binding can grant `previewOrigins` (an explicit list of loopback HTTP origins with ports) or, for non-Fleet projects, `production`. A valid preview can still start if the production check fails.

Fleet's [run-local PostgreSQL fixture](contracts/managed-browser.md#browser-runtime) receives its origin and socket path from the executor. It needs no entry in `previewOrigins`.

For a generic production binding, set the canonical HTTPS origin without a trailing slash, path, query, fragment or user info. The `headers` object maps case-insensitive, unique header names to env variable names. Headers that control browser routing, cookies or HTTP framing are reserved. The credential file contains literal `KEY=value` entries with optional `export` prefixes or matching quotes. The executor never sources the file. Missing or empty values fail readiness.

This example uses an illustrative DAM readiness path. Use the project's Fleet ID as the top-level key.

```json
{
  "dam": {
    "production": {
      "origin": "https://revilio.com",
      "accessFile": "/absolute/private/dam-browser.env",
      "headers": {"X-DAM-Verification-Token": "DAM_VERIFICATION_TOKEN"},
      "readinessProbe": {
        "path": "/api/ready",
        "method": "GET",
        "status": 200,
        "identityField": "identity",
        "expectedIdentity": "dam-agents"
      }
    }
  }
}
```

For generic file bindings, the adapter sends a direct HTTPS readiness request outside the browser page. The probe path starts with a single slash and stays on the production origin. Methods use uppercase Fetch tokens. POST sends an empty JSON object. Set an exact `status`, a top-level JSON string match using both `identityField` and `expectedIdentity`, or both. With identity alone the response also needs a 2xx status. Identity probes reject 401 and 403. Use status alone for plain-text readiness routes. Generic probes reject redirects.

- **Host-local grant.** Set `accessFile` to an absolute path to a regular, non-symlink file owned by the executor user with mode `0600`. For a non-Fleet project, an explicit host-local production entry takes precedence on that host.
- **Coordinator-managed grant.** Save the same production object in `$FLEET_SECRET_DIR/project-browser/<projectId>.binding.json` with mode `0600`. Set `accessFile` to the credential filename in that same private `0700` directory. The coordinator checks both files before use and requires a private, regular, non-symlink credential file with mode `0600`. As with Fleet, only an owner-held executor listed in the project's environments can receive the credential, and the applicable execution profile must require the browser tool.

For coordinator-managed grants, credentials travel on the authenticated host channel. For either source the executor passes authority through private process IPC. It stays out of command arguments, environment variables, worker specs and tool results. The executor reads current authority on each launch.

The adapter creates a clean temporary browser context, closes service-worker targets and popups, and denies downloads, WebSockets and ungranted network origins. CDP interception attaches secret headers only to the exact production origin and strips reflected authority from response headers and cookies. Every redirect hop is paused and checked independently. SSE responses stream through Chromium without buffering. Browser tools return rendered DOM text, title and URL. The `evaluate` tool supports page JavaScript for manifest retrieval, image dimensions, display-mode and application assertions. The adapter redacts authority and browser cookie values from results and keeps credentials out of diagnostics. Preparation fails when the runtime or every applicable origin grant is unavailable. Browser setup and tool operations use the existing executor probe deadline. Timeout closes the owned browser and returns a fixed unknown-outcome error without replay.

`press` sends a trusted Playwright key or chord (`key`) on the active page. An optional unique `selector` focuses that element first. `drag` performs a trusted pointer drag between unique `source` and `target` locators, with a positive integer `steps` for interpolated movement (default 10). Drag interpolation uses Playwright 1.57 or later.

`emulate` accepts `viewport` (`desktop` for 1440×900 or `mobile` for 390×844) and `colorScheme` (`dark` or `light`). It sets Chromium's layout viewport at device scale 1 and enables reduced motion. Call before navigation to set the initial media preferences or after navigation to reflow the current page.

`screenshot` captures an active granted loopback preview or an HTTPS site whose exact origin has the owner's capture opt-in. Pass a unique Playwright `selector` to capture an element. Capture waits for fonts and disables CSS and Web Animations. Loopback previews still require a fresh browser after a production request, including a request initiated by a preview.

The project setting `agentSiteAccess.screenshots` is that opt-in. See [site access grants](contracts/managed-browser.md#site-access-grants).

The result contains `path`, `width` and `height` in PNG pixels. An opted-in site screenshot also returns `possiblePersonalData: true`. Pass the returned run-private path directly to `artifact_save` before the execution ends. Fleet marks the stored site screenshot as possibly containing personal data and limits artifact transfers to the source project. `close` cleans the browser profile. Execution cleanup removes the staged files.

`project_readiness` checks applicable configured managed account HOMEs. The `coding-worker` profile is intended for ordinary repository work; projects select it through their configurable worker role. The Lab baseline remains unchanged.

A host may connect its installed GitHub (`hosts.yml` for `gh`) and GitLab (`glab/config.yml` or `config.yml` for `glab`, including self-hosted GitLab) credential stores through `FLEET_FORGE_CONFIG_DIR` and grant repositories through comma-separated `FLEET_FORGE_REPOSITORIES` (`owner/repo` for GitHub; `<host>/<group>/<project>` or `<group>/<project>` for GitLab, including nested subgroups; `<host>/<group>/*` for every current and future project of a GitLab group, such as `gitlab.ufobe.com/gradus/*`). Provider detection uses explicit `repos[].forge` (`github` | `gitlab`) and `repos[].host` or parses `repos[].remote`, keeping ordinary Git access (`FLEET_CONNECTIONS_DIR`), read-only provider facts and publication support distinct.

`execution.forge` applies only to runs that publish, by what the run does: a pipeline agent step publishes when its profile sets `publishing: true` (coding-worker) or the step sets `publishes: true`; any other start publishes with write access. A Lab trial never publishes. A run that does not publish receives the project with `execution.forge` off, need no forge login, and placement does not ask for one. A host advertises `publishing:<provider>:<host>:<repo>` only after its forge CLI answered as a user from `FLEET_FORGE_CONFIG_DIR` (checked in the background, again every 10 minutes), not merely because a config file exists. A run that publishes receives the `project-publishing` MCP server (`capabilities`, `publish_draft`, `status`, `record_code_review`, `mark_ready`, `request_merge`, `cancel_merge_request`) alongside the additive `project-forge` compatibility alias (`publish_draft`, `delivery`). `publish_draft` pushes the frozen execution branch to its configured GitHub or GitLab repository and opens or reuses a draft PR or MR without choosing a repository, branch or API path. `record_code_review` verifies stored exact-SHA Fleet review evidence from an independent reviewer session (a branchless session another session started as a reviewer, with a profile that neither publishes nor designs, or a pipeline review step; never the writer's own session) whose report passes for that head (`head_sha:` line and a `## Verdict` of `Pass`) before posting and reading back the `code-review` commit status on GitHub or GitLab. `mark_ready`, `request_merge` and `cancel_merge_request` support `requestId`, `expectedHeadSha` head-change fencing and `sourceExecutionId` provenance, respecting `integration.autoMerge` and `integration.mergeMethod` without admin bypass. `request_merge` omits `--<method>` automatically on GitHub `merge_queue` rulesets. GitLab detects the external queue from the exact project label `merge-queue` without additional Fleet configuration. See [merge behavior](designs/fleet-delivery-pipeline.md#8-workers-merge-and-watch-their-own-pull-requests).

For end-to-end `coding-worker` PR/MR publication without stalling at draft:

- **Profiles and skill**: `coding-worker` (`claude-reviewer` too) ships with the `code-review` skill (`config/skills/code-review/SKILL.md`), which replaces nested `codex review` inside sandboxed executions with whole-branch `origin/<base>...HEAD` review and `artifact_save` persistence before `publish_draft`. `coding-worker` and `pm` also ship with the `fplan` skill (`config/skills/fplan/SKILL.md`), the [agreement round](designs/fleet-pm-agent.md#9-pm-profile) whose accepted items `code-review` treats as binding acceptance. `coding-worker` also ships the `site-verify` skill (`config/skills/site-verify/SKILL.md`): whoami first, recorded evidence, no owner sign-in. Automatic acceptance of a task that needs a site check requires the host's verified browser-session observation for the run on its target (grant generation and whoami identity) listing every page the task requests among the pages the run's browser loaded with a successful response; a task naming no page on the target is accepted by a person. The coordinator keeps a run's verified pages on the run (`execution.data.siteProof`), so acceptance after a later merge and deploy still reads them. A requested page is a URL on the target or a root-relative path in a sentence that names the target or follows one in the same paragraph; a path where several targets are named is requested on each. Executors older than this report no loaded pages, so until they update every site-check task goes to a person: update the executors before the coordinator. `pm` and `coding-worker` also ship `fstart`, `fpropose`, `fmarket` and `flaunch` ([product skills](designs/fleet-pm-agent.md#9-pm-profile)). At the start of a release, a stored agent profile without a Fleet-only edit takes the shipped content as its next revision; an edited one stays `repository-changed` until `definition_take_repository` advances it ([definition editors](designs/fleet-definition-editors.md)). New conversations and the next turn of an open one use the new revision; a running turn keeps its own.
- **Project settings**: enable `execution.forge: true`, include `"coding-worker"` in `execution.profiles` (or leave `profiles` empty), set `integration.mode: "pr"` and `integration.autoMerge: true`, and use `worktree.branchPrefix` matching the branch prefix accepted by `forgeReviewRoute` (default `"fleet"`).
- **Host environment**: configure `FLEET_FORGE_CONFIG_DIR` (absolute path containing `hosts.yml` for GitHub `gh` and/or `glab/config.yml` or `config.yml` for GitLab `glab` with push permission for the target repo) and `FLEET_FORGE_REPOSITORIES` on at least one host matching the project's `environments[]` and `execution.tools` (for example `owner-mac` carrying `tool:node`, `tool:pnpm`, `tool:browser`, and `forge:taskqorg/fleet` / `publishing:gitlab:gitlab.ufobe.com:gradus/cyprusbz`).
- **Delivery completion**: a draft PR/MR is an intermediate result. The worker runs `/code-review` as a self-check, pushes via `publish_draft`, has an independent reviewer (`session_start` with role `reviewer`, `reviewHeadSha` and `reviewBranch`, with the changed files listed) review that pushed head in a checkout that starts there, posts `record_code_review` with the reviewer's stored artifact on the exact reviewed SHA, calls `mark_ready`, enables `request_merge` (when `integration.autoMerge` is granted), and watches `status` and Publishing for merge/release/host landing before claiming delivery requirements are met. Credential lookup runs inside the mediator and token prefixes are scrubbed from error output so no credential reaches the native harness, tool arguments or results. A failed acknowledgement requires inspecting `status` before retry. Git credentials for ordinary native commands continue to use the project's existing Git connection.

Configuration isolation shares the executor UID; it is not protection against hostile code running as that user. The host grants and project selection constrain the supplied tool. They do not turn the shared host into an OS security boundary.

### Agent Site Access configuration

Set `settings.agentSiteAccess.mode` to `web` or `not_a_web_app` in the project definition. A web target declares
`id`, `origin`, `scope`, `roles`, `authKind`, and `probe`. Authenticated targets also set `expectedIdentity`
and `probe.identityField`. The probe has an exact `expectedStatus` and an absolute path on its origin. The
owner approves POST only for a read-only endpoint. A run can select an eligible `siteTargetId` at
`session_start`. Without an explicit selection, Fleet uses an eligible `defaultTargetId`, or the only
eligible target. A read-only run can select only `verify_read_only`.

The owner's approval in Fleet is the grant for the targets named in
[Agent Site Access](designs/fleet-project-access.md#agent-site-access). For any other approved target, the owner saves `<projectId>.<targetId>.grant.json` with mode `0600` in the existing
private `$FLEET_SECRET_DIR/project-browser` directory. Set `target` to the approved target object and
`profiles` to the approved role-to-profile bindings. Set `generation` to a fresh random value of at least
32 characters. Set `siteReadOnly` to true only when an app-side principal or policy enforces the read-only
scope. Optional `expiresAt` is Unix milliseconds. An authenticated grant maps header names to environment
variable names in `headers` and names the private credential file in `accessFile`, as above.
`cloudflare_access` uses the two Cloudflare Access client headers and `verification_header` one provider
header. A `none` grant uses neither field. Only owner-held executors in the declared environments receive
the approved grant, for a run that holds the target, over the authenticated host channel. Scripts on those hosts use
[site passes](designs/fleet-project-access.md#site-passes).

Install the managed grant and verify its declared target on eligible hosts. Before cutover, finish existing
legacy browser runs and remove the legacy production bindings on those hosts. Keep the owner-created
`<projectId>.managed` marker in the private coordinator directory through revocation and later project
edits. This retires legacy production access independently of the editable project settings. Leave loopback
preview bindings in place. During mixed-version rollout, old executors do ordinary work without the
browser tool for managed projects. Managed browser use checks the current grant before each production
request and closes the context when the grant becomes invalid. Rotation changes the grant generation.
Use `project_readiness` to recheck, or `project_readiness {mode: "status"}` to inspect stored evidence.

### Native Bun

After the supporting release lands, set `nativeBun: "1.3.13"` on the `pds18-native` environment in the active `cs` project revision. The Linux amd64 executor applies this pin to ordinary launches with the `coding-worker` profile, outside Lab and pipeline runs. Activation uses the ordinary project revision operation with its current base revision and existing project edit authority. Keep the other settings in that revision.

During preparation, the executor uses its release's updater to verify the [Bun release archive](https://github.com/oven-sh/bun/releases/tag/bun-v1.3.13) against Fleet's pinned SHA-256, then installs it in a private, digest-addressed project cache. Other host commands continue while provisioning runs. Failed provisioning stops the matching launch with a preparation error. The resulting executable directory leads each command's existing PATH in the native harness and Code Mode shell. The ordinary project setup script still runs in its own subprocess.

To roll back, remove `nativeBun` from that environment in a new project revision. Fresh executions resolve the new revision and inherit the usual PATH. Already prepared executions keep their PATH and can still use the cached binary. Enabling or rolling back the project setting requires no executor restart.

### Project environment

A project whose toolchain the hosts do not carry (PHP, Composer, a database) declares it once in `execution.environment`; no host installs a stack per project. The executor gives such a launch the `project-env` MCP server for a rootless Podman pod. Podman runs in the run's MCP owner (the worker), outside the harness's mount and user namespace; the server the harness starts only forwards calls over the owner socket. The agent's shell cannot run Podman: its namespace cannot join the pause process.

```json
"execution": {"tools": ["podman"], "environment": {
  "build": "Dockerfile", "workdir": "/app", "env": {"COMPOSER_HOME": "/tmp/composer"},
  "services": [{"name": "db", "image": "docker.io/library/mysql:8.0", "env": {"MYSQL_DATABASE": "video"}}],
  "setup": "composer install --no-interaction && php yii migrate --interactive=0"}}
```

*   **Main container**: `image`, or `build` (a Containerfile path in the worktree, built on every start; the layer cache keeps an unchanged build fast). The worktree is mounted at `workdir` (default `/workspace`) with the executor user's ids (`--userns keep-id`), so files it writes stay the agent's.
*   **Services**: side containers of the same pod; each name resolves to `127.0.0.1` in every container, so a repository config that names the host `db` works unchanged. Their data lives in the containers: no production data, only what the spec and the worktree hold.
*   **Tools**: `env_exec {command, timeoutSeconds}` runs `sh -lc` in the main container and answers the exit code and the last 64 KiB of output; the first call starts the pod and runs `setup`; a start that fails, setup included, removes the pod, and a pod with a stopped container starts again. Codex gets `tool_timeout_sec` 5400 for these calls. `env_reset` removes the pod; the next call starts it fresh. Teardown removes it too.
*   **Placement and readiness**: `execution.environment` requires `podman` in `execution.tools`, which places the run on hosts reporting `tool:podman` and checks `podman info` as the executor user (its own HOME and `XDG_RUNTIME_DIR`, never a harness HOME) before the model starts. The executor keeps `NoNewPrivileges`, under which rootless Podman only joins an existing pause process. When the check fails on Linux, at launch, readiness or an `env_exec` or `env_reset` call, the executor runs `podman unshare /bin/true` through `systemd-run --user`, which has no such limit, and checks once more; this needs no unit file and no person after a boot or a lost pause process.
*   **Host setup**: rootless Podman for the executor user: `subuid`/`subgid` ranges, lingering on (`loginctl enable-linger`), cgroup v2 with the systemd cgroup manager, overlay storage, and `unqualified-search-registries = ["docker.io"]` in the user's `~/.config/containers/registries.conf` so short image names in build files resolve. pds18-native: `fleet-agent` 493216:65536, Podman 5.7, set up 2026-11-26.

### Readiness

`project_readiness` sends one read-only `readiness` command to each environment host and includes the repository GitHub App mediator when it is on another host (`go/executor/readiness.go`). Checks report `ok`, `failed`, or `unknown` with sanitized evidence or a reason.

- `checkout`: `checkoutPath/.git` exists.
- `remote`: `git ls-remote --exit-code <remote> HEAD` with the connection's credential; reasons `ls-remote-{network-unreachable|repo-missing-or-denied|auth-denied|repo-missing|head-missing|unclassified}-exit-<code>`, `invalid-remote`, `git-unavailable`, and the connection's own `connection-missing` (the host holds no key of that name), `connection-invalid`, `connection-path-invalid`, `connections-unconfigured` (no `FLEET_CONNECTIONS_DIR`) or `known-hosts-missing` (the shared `known_hosts` of the connections directory). `repo-missing-or-denied` is GitLab's single answer for a project that does not exist and for a deploy key not added to it.

Readiness runs on the hosts, so it is the evidence for repository access. A network error in an agent's native shell is not: that shell is sandboxed and may have no network.
- `forge-merge`: [publishing API visibility and merge authority for each repository’s default branch](contracts/execution-and-dispatch.md#readiness-and-placement).
- `forge-pipeline`: [whether GitLab requires a successful, non-skipped pipeline](contracts/project-publishing.md#project-publishing). Readiness shows the policy and its evidence per repository. The [publishing contract](contracts/project-publishing.md#project-publishing) defines when the project Problem opens and clears.
- `setup`: a setup script given as a path exists in the checkout.
- `accounts`: each host account bound for a role harness is `ready`.
- `claude-placement` and `claude-login` for projects with a Claude role ([Host settings: Claude placement](#host-settings-claude-placement)).
- `harness:<harness>`, ok with reason `not-offered`, for a role's harness the host leaves off on purpose: no account of it in the host's registry, or Claude with no placement. Dispatch never sends that harness there, so it is no failure and the harness gets no checks of its own.

Not built: push dry-run, `gh auth status`, registry and cloud whoami, toolchain versions, scratch worktree create and remove, coordinator-side checks that context files and role profiles resolve.

## Consistent preparation

Prepare the selected agent definition and skill content from canonical files on every host; the same selection uses the same content everywhere. Machine copies are not configuration sources. Adapt local paths and harness wiring without changing instructions.

Fleet owns the execution configuration. Personal harness configuration, instructions, memory, skills, MCP servers and hooks never enter implicitly. Record selected sources and effective settings, separating supplied settings from observed application (`preparation` event: requested and effective). Built-in harness behaviour is version-specific and is not shown as Fleet-authored.

An installed harness executable may be reused. Account access is supplied separately from personal behavioural configuration; credentials never appear in profiles or history. Configuration independence is not an OS filesystem boundary. Selected local stdio MCP servers use a fresh execution-owned mode-0700 HOME, inherited by owned dependencies, rather than the harness credential HOME. No existing guidance or cache is copied; unknown cleanup retains the execution state. See [runtime readiness](runtime-integration.md#named-mcp-readiness).

Later launches use current definitions unless a version or draft is selected; edits are not injected into a running session. Supplying an instruction does not prove it was followed: assess adherence from run history, tool calls, results and checks.

### fdesign skill delivery

The one advertised [fdesign entry](../config/skills/fdesign/SKILL.md) and its internal references ship from Fleet's release configuration. Say `Use fdesign for <task and project>`. For a capability-only check, say `fdesign revision`. The agent reports the loaded entry's revision and stops before reading a project or launching work. An unknown or ambiguous project requires clarification before project work.

Agent profiles refer to this entry for design work. The portable [comparison procedure](../config/skills/fdesign/references/workspace.md#before-showing-a-comparison) applies before presenting design results. Project modules supply local requirements, tools and decision procedures. For Fleet, [Design First](design-system/README.md#design-first) owns the design and approval workflow, and [modern-web-guidance](../config/skills/modern-web-guidance/SKILL.md) applies to web work in its scope.

Managed agent launches load the entry and portable references in their resolved instructions, including on the next turn of a resumed conversation. The coordinator adds the internal Fleet workflow only to runs bound to `fleet`. For Fleet intake from an unbound PM conversation, use the [project transition](execution-continuity.md#session-project-selection) and continue on the Fleet-bound turn. The entry also works for profiles without a skill list. An already issued launch keeps its instructions. Start a fresh turn after the coordinator update to read the new revision. A legacy profile that lists `fdesign` uses the same delivery and does not load a second copy. Changing a shipped fdesign reference triggers the native release path.

External clients discover the entry in Fleet Hub's initialization instructions. For work, they call `project_context {projectId, fdesign: true}` for one authorized project. The response includes the exact assembled text, SHA-256, entry revision and coordinator release. A client checks the authenticated Fleet origin, project and digest before using the reply. It reads the operation again on resumption to check the current release and retains the pinned revision and inputs of any design already in progress. See [external client refresh and limitations](contracts/external-agents.md#fdesign-in-external-chats).

Advance the entry's `revision` when its instructions or shipped references change meaningfully. After the coordinator release lands, invoke `fdesign revision` in a fresh Fleet-bound managed turn to read the loaded revision. Read the coordinator's `Fleet skill source` header in that launch's resolved instructions for the origin, release, project and SHA-256 of the bundle. For Hub readback, reconnect to the authenticated Fleet Hub and call `project_context {projectId: "fleet", fdesign: true}` with an existing Fleet grant. The equivalent fields are `origin`, `release`, `projectId`, `sha256` and `revision`. Verify the digest over the UTF-8 bytes of the decoded `text`, including its final newline, and match it to the expected digest of the same project bundle from the release source. Retain the release, revision and digest as evidence.

#### Prototype transfer

Within the approved project scope and existing grants, the agent chooses the tools, controls, file formats and transfer method. A working original can be reused where it meets the approved scope. Agent preferences are discretionary. Explicit project requirements and gates still apply.

Preserve verified originals and follow the [workspace procedure](../config/skills/fdesign/references/workspace.md) for adaptation, replay and evidence. Archived kits may retain their original paths.

After trying reasonable permitted alternatives, ask the owner only about a material unresolved choice or conflicting mandatory requirements. Use the existing authorized decision channel. Show concrete user-visible consequences, a recommendation and a like-for-like example. Keep only the affected proposal pending and record the authorized decision and its scope with the revision. Require explicit approval where the project does and follow its gates.

For example, after Preview → Back in a scheduling prototype, verify that 10:00 UTC remains selected. London shows 10:00 in January 2027 and 11:00 in July 2027. Repair a fixed-offset defect and recheck both cases. Ask only if mandatory constraints still force a trade-off.

## Different kinds of settings

| Kind | Resolution |
|---|---|
| Defaults and preferences | Profile and role, then project settings, then explicit task choices; explicit choices override defaults. |
| Requirements | Task, project and method requirements combine. Incompatible requirements need resolution, not silent replacement. |
| Authority and operational controls | Grants, budgets, eligibility and resource restrictions apply; task prose does not widen them. |
| Observations | Availability, measured load, reported quota and uncertainty are shown apart from configured policy. |

Method parameters describe the selected method, not another precedence layer: a method's required Blender capability is a placement requirement; its default quality is an overridable parameter. Free-form instructions stay text; structure only what Fleet must select, route, invoke, account or recover.

## Effective configuration

For planned work, resolve an inspectable preview from current definitions, project differences, explicit assignment choices and allocation rules; at launch, retain the actual selection. Show what was selected, why, and each setting's source; mark unresolved choices and unobserved prerequisites. The preview does not guarantee future availability. The view is derived, not an editable master: edit the source or the assignment. People and agents get the same explanation.

Not built: the effective-configuration preview; the launch record is the `preparation` event.

## Changes and scope

Ordinary sessions may request configuration changes. Resolve the target and scope: this assignment, project defaults, a shared definition or current resource routing; ask only when ambiguity changes the effect. Show the applied scope and source diff. Definition changes affect later launches; live control is a separate operation. Temporary allocation controls keep the previous setting for explicit restoration.

Architects manage shared definitions and grants. Operators manage project work and granted controls; authorised agents use the same operations. A conversation's role label grants no authority.

## Capabilities, methods and tools

| Concept | Meaning | Example |
|---|---|---|
| Capability | Expected outcome with an input and result contract. | Create a 3D model from a description and optional references. |
| Method | A way to provide the capability. | Direct generation API; an agent using Blender; generation with review. |
| Tool | The callable interface that requests it. | An operation taking a description and returning model files and check results. |

These need no separate services. Every method satisfies the advertised contract, including formats and check results. `config/catalogue.json` lists the methods of a capability and the pipeline each runs; a Fleet-only task-bound method such as `fdesign` has no pipeline ([fleet.md](../fleet.md#tools-and-pipelines)).

### Catalogue scope

Entries are shared or project-specific. Project pipelines compose shared methods with project requirements, tools and checks; extract a shared method when reuse warrants it. People and agents see shared entries and their project's entries, not other projects'. Availability decides usable methods; recommendations guide the choice.

Pass the same optional `capability` to `catalogue` and `pipeline_run`. An explicit `methodId` must belong to the requested capability. For each capability, one resolver checks the saved project selection, then the configured project method, then the capability default. Each candidate must be visible to the project and declare that capability. A legacy project selection retains its method when exactly one visible entry matches. A matching runnable method with an empty capability stays available to unscoped callers. A matching named capability can inherit the legacy selection unless it has its own saved selection. Unavailable, removed or ambiguous legacy methods are ignored. Scoped selections for unavailable, removed or moved methods are ignored. The default is the single recommended project method, or, if there are no project recommendations, the matching shared default or the single recommended shared method. Ambiguity leaves the recommendation empty and requires an explicit choice. `recommendedFor` lists a visible project exactly when that same resolver recommends the method for its capability. Every capability has one default: the validator refuses a catalogue in which a capability has no `recommended` shared method or two of them, or, for a capability no shared method has, no `recommended` method in a project's scope. `marks` (`cheap`, `fast`, `realistic`) are set by hand after a comparison; each points at one method of a capability and scope. Pass `mark` with a capability to ask for that method; nothing is ordered by figures and nothing is tried a second time by itself. `catalogue` with a capability (and a mark) answers in `wouldRun` which method would run and why, before anything is spent. A method is not deleted or renamed: it becomes `deprecated` and names its successor in `replacedBy`; a call that names it still runs it. Saving a catalogue that lost a method is refused.

A catalogue is saved or a Lab method promoted only when each method that is not deprecated can run: its pipeline exists, and so do the connections, tools, agent profiles and pinned hosts of its steps. A call checks the same again and, for its project, that the placement does not exclude a pinned host; else it is refused at once with that cause instead of waiting. A refused choice names the methods the project has now. Nothing calls a method to test it.

`catalogue` gives each method a card. Written by hand in `config/catalogue.json`: `useWhen`, `inputs` with their defaults, `result`. Read from the definitions: `card.paid`, each way a step is paid, per use by a connection's key or by the subscription of an agent. Counted from the project's ordinary runs of the newest pipeline revision that ran, the last 50 at most: runs and good runs, the date of the last, and for each good run, with the failed ones included, the money really paid, the list-price weight on the subscription with the approximate share of the account's week where the vendor reports it, and the median time; also the last failure with its cause. The three scales are never added, `costAtLeast` says that a part has no price, `runs: 0` means no runs yet, and nothing is ordered by these figures. Lab trials stay in `assessment` and `evidence`.

Use `recommendation_set_scoped` to save an unambiguous method for a named capability. Use `recommendation_set` to update the unscoped project selection. Changing capability requires a new request ID. Omitting capability uses the catalogue’s base capability for automatic selection. If the base has no valid saved project selection, unscoped calls honor a valid legacy selection first, then a uniquely configured project pipeline, including a method from another capability.

For Fleet UI, the [internal fdesign workflow](../config/skills/fdesign/references/fleet.md) governs the authorized PM, designer and writer. The PM links the task and the designer submits the retained previews through the [native decision workflow](design-system/README.md#design-first). An independent pipeline run cannot stand in for the task-bound owner decision. The Fleet-only `fdesign` method has no pipeline and names the official designer profile. Select it by design capability and start the project designer role on the task under `pm-tasks`; `pipeline_run` refuses this task-bound method. Project selections persist independently by capability. The unscoped catalogue and legacy `pipeline_run` retain the base `search-basic` default when they have no applicable project recommendation.

### Pipeline development

Develop pipelines in ordinary sessions: discuss, edit definitions, run trials, compare. Assess methods and select project or system recommendations in the [Lab](designs/fleet-lab.md). One-off work follows [Project context](#project-context).

### Pipeline execution

A pipeline is a process the system runs; the caller supplies inputs and gets results without coordinating steps. Steps call APIs through tools, run programs, launch agents or invoke pipelines; results return through the calling chain. An agent step gets an assignment and chooses its actions; expose a stage only when it needs coordination, comparison or repetition. Start coarse; split a step when its result, alternatives, reruns or resource use need separate control. A known procedure runs as a program without an agent. Improving the current result does not change the definition for future runs; that is a separate action.

A single-step pipeline is valid; a simple API call needs no pipeline. Direct tools and pipelines share invocation and observation. MCP exposes tools to agents; a tool may call an API or run a pipeline. Provider configuration, accounts and key pools belong to connections.

Job-mode API steps may select granted `status_tool` and `recent_tool` names. Both must be idempotent GET tools before any submission; absent names preserve the provider's existing defaults. An owner changes a connection's explicit tool allowlist through `connections_set_tools`; it preserves access/key settings and records the previous and new grant. It never automatically adds provider tools to existing connections. Exact-input adoption requirements and character method inputs are specified in [asset pipelines S7](designs/fleet-asset-pipelines.md#7-character-s7).

A definition says what it does in plain words: an optional `description` (one or two sentences), `input` and `output` (short phrases), and an optional `description` per step. `definition_get` returns the pipeline's `outline`: one numbered line per step (its description, then for a model or agent step what runs; a step without a description names what runs) with the earlier steps it reads, and steps that run on a condition indented under one `if <step>.<path> is <value>` line. People (the pipeline page, an experiment, Lab) and agents read this one outline; there is no step diagram.

Version 2 static definitions and version 3 conditional definitions compile to one `planVersion:1` runtime. Version 3 requires a last unconditional script named by `resultStep`. A step may declare `when:{kind:boolean,source:{step,path},equals:boolean}` or `when:{kind:enum,source:{step,path},domain:[string],equals:string}`; `step` is strictly earlier and `path` is a nonempty array of literal object keys. Equality is exact; missing, null, wrong-type and out-of-domain evidence block progression. Numeric thresholds and compound project policies belong in trusted programs, not this grammar.

A pending or not-selected step has no execution row. A selected step names a fresh coordination execution or a verified reused source. The initiating actor and current project/profile/connection/host authority are checked at selection and handoff. Input artifacts are materialized outside plan write locks, then frozen by identity/hash. The first `__fleet_control`, `__fleet_evaluation` and `evaluation` path namespaces are reserved, including case variants. Version 3 receives server control at `__fleet_control/pipeline.json`; it contains activation and artifact facts, never evaluator labels or credentials.

Public `pipeline_get` and history replies expose the ordered plan, its summary and the optional `canonicalResult`; `pipeline_run` answers without the plan ([pipeline runtime](contracts/pipeline-runtime.md)); generic execution lists contain actual work only. A version-3 finalizer writes `{fleetLineage:{schema:fleet.result-lineage.v1,selectedSources:[exact staged producer bindings]},projectResult}`. Core verifies source membership and result/control identity; project evaluators judge semantic correctness. Version 2 binds its last confirmed output. When the result is files, `canonicalResult.files` names them: the sources the finalizer selected, else the files of the last step, without logs, `output.json` and a JSON that only describes a file of the same name. Only originals count, never a thumbnail. Each of these files carries the run's task and a summary with the method, its own name when there are several, and the first words of the brief; a file of a Lab run and a JSON file get no summary. Old-format runtime rows return 409 and require a clean start; no adapter or backfill is provided. Clearing shared runtime state is a separate operator action.

### Results and transfer

A capability declares named required and optional outputs. An output holds data or references material in its source system, with type and description; Fleet need not copy it. Downstream steps bind inputs to these outputs and the system makes the material reachable in the receiving environment within permissions. Availability and verification are separate: keep the artifact and its check report even when it needs rework. Code results reference repository changes with a diff. Result viewers are in the [operator app](designs/fleet-operator-app.md).

### Discovery, selection and fallback

Agents discover capabilities by outcome and get contracts, usage conditions, a recommended method and alternatives, each with purpose, limits, requirements and known quality, time and cost; unknowns are marked.

Selection: explicit task choice, else project recommendation, else system recommendation (`recommendationSource`: `project-selected`, `project`, `shared`); a run keeps it as `selectionSource`, where `explicit` is a named method and `mark:<mark>` an asked mark. Routine calls do not ask the operator for a provider.

A capability may permit fallback methods: when the primary is unavailable use an eligible authorised fallback and report the substitution; without one, offer alternatives. Never replace an explicitly selected method without permission. An unconfirmed original outcome does not authorise another attempt through a different method. Retain selected methods, substitutions, effective settings, internal executions and results.

Not built: fallback methods and substitution reporting.

### Review and rework

A definition may branch on a review result and repeat rework up to a stated iteration limit; the system runs the transitions. A review requesting changes is a workflow outcome, not an execution failure. At the limit, return the artifact and its review outcome; exhausting attempts proves neither quality nor acceptance.

Not built: review branches and rework loops in pipeline definitions.

## Host settings: Blender

Lab script steps find the release's `scripts/lab/` through `FLEET_LAB_SCRIPTS`, which the executor sets. Blender steps (`scripts/lab/blender/run.sh`) run `FLEET_BLENDER` from the executor environment, else `blender` on `PATH`, headless. `encode.sh` and `doc_recognize.py` use `sips`, so `meshy-prop` and the `doc-recognize-*` pipelines pin their script steps to `owner-mac`. A pipeline pins Blender steps to a host with Blender through the step's `host` ([asset pipelines §4](designs/fleet-asset-pipelines.md#4-asset-pipelines-s4)). A step of the other pipelines that needs only Python or `ffmpeg` names no `host`: Fleet places it, the default host first.

## Host settings: Claude placement

Claude runs only where the host allows it ([Lab](designs/fleet-lab.md)). The setting is `FLEET_CLAUDE_PLACEMENT` in the executor environment on that host:

| Value | Allowed on | Host |
|---|---|---|
| `mac` | macOS | owner-mac |
| `windows-wsl` | Linux under WSL, detected from `/proc/sys/kernel/osrelease` naming Microsoft | windows (WSL user `alexk`) |
| `linux-server` | Linux outside WSL, for every run (owner decision, 26 December 2026). The owner's one action: sign in `claude-owner` there as the executor's user (`fleet-agent`); agents never read or copy the login. A host administrator first names the binding in the host's account registry | pds18-native ([drop-in](../deploy/infrastructure/fleet-executor-pds18.conf)) |
| unset | nowhere: Claude is refused | |

A value that does not match the platform is refused (`claude-placement-platform-mismatch`). A WSL host with `windows-wsl` reports platform `win32`, so Claude gates treat it as Windows. Readiness reports `claude-placement` for projects with a Claude role on a host that offers Claude.

On WSL the Claude login lives under Fleet's config directory: the account's `nativeHome` (Claude's `CLAUDE_CONFIG_DIR`) is `~/.config/fleet/claude`, the login file `~/.config/fleet/claude/.credentials.json`. Readiness checks only that `<nativeHome>/.credentials.json` exists for each Claude account in the host's native registry (`claude-login`); it never reads it. The owner logs in once with `CLAUDE_CONFIG_DIR=~/.config/fleet/claude claude` as `alexk`. The coordinator learns the binding from one host observation `POST /api/hosts/accounts` with the host secret: `{accountId, hostId, binding: "fleet-claude", platform: "win32", readiness: "ready", reason: "ready"}`; on the public host this path is behind Access, so it is sent on loopback. An account keeps one binding per host; work goes to the first ready host in the order session host, `owner-mac`, native hosts, unless a pipeline run sets `host`.

## Host settings: connections

A host needs no connection files. A run granted an API key connection gets its token and tools in the start command; the executor needs `FLEET_GATEWAY_URL` (PDS18: `http://127.0.0.1:8742`; other hosts: `https://fleet.ufobe.com` with the Access service token in `FLEET_CF_ACCESS_FILE`, default `~/.config/fleet/cf-access-machine.env`). The coordinator needs the same `FLEET_GATEWAY_URL` for pipeline api steps. A failed api step keeps the provider's own error reply in its error's `detail` (compact, credential-like values redacted, at most 2 KiB), so `pipeline_get` shows why a call failed, such as a quota name or a retry delay. Git keys of repo connections live in `FLEET_CONNECTIONS_DIR` ([Repository access](#repository-access)).

## Coordinator settings: API keys

API key connections ([connections](designs/fleet-connections.md)) keep key values in `FLEET_SECRET_DIR` (PDS18: `/home/fleet/.config/fleet/secrets`): `connections/<connection>/<fingerprint>`, one value per file, mode 0600. Add keys on the API keys screen (owner) or move a one-key-per-line file there with `scripts/connections-import.sh <file> <connection> <secret dir> fleet` as root; the coordinator registers new files at start. The coordinator writes the gateway snapshot (no values) to `FLEET_GATEWAY_DIR/snapshot.json` and ingests the gateway spool from `FLEET_GATEWAY_DIR/state/spool`. The gateway (`deploy/infrastructure/fleet-gateway.service`, user unit of `fleet`) reads `/home/fleet/.config/fleet/gateway.json`. The nightly backup encrypts the secret directory to `FLEET_BACKUP_AGE_RECIPIENT` (`/home/fleet/.config/fleet/backup-age.env`, with `FLEET_SECRET_DIR`).

## People and identity

The guard (`fleet-gateway guard`, `go/gateway/guard.go`) verifies the Cloudflare Access JWT and returns `Authorization: Bearer <browser secret>` and `X-Fleet-Person: <verified e-mail>`; Caddy strips a client-sent `X-Fleet-Person`. The coordinator reads `FLEET_PEOPLE_FILE` (required), the `people.json` of [people and access](designs/fleet-people-access.md): `[{email, name, roles, owner?, grants: [{kind, id}]}]` with exactly one `owner: true`. A browser request without the header is 401; an e-mail not in the file is 403; a host request with the header is 403.

## Hosts

Each host has its own secret. Make it on the host with `scripts/host-secret.sh <file>` (0600, prints only the SHA-256) and register the hash as the owner: `hosts_register {id, name?, holder?, platform?, roles?, harnesses?, secretSha256}`; `hosts_rotate_secret {id, secretSha256}` replaces it and the old secret stops at once. System › Hosts › Add host in the web app sends the same `hosts_register`. Roles: `inspector-for:<hostId>` (account inspection and integration for that host), `publication` (delivery). The executor reads `FLEET_HOST_SECRET_FILE`; `FLEET_HOST_ID` is only a label: the coordinator derives the host from the secret and answers 403 to a different body `hostId`. The program worker config names `hostSecretFile`. The executor allows each project's environment checkout for its host (`environments[].checkoutPath`, sent with every command); `FLEET_PROJECT_ROOTS` (`:`-separated absolute paths) is an optional extra allow-list.

## Example: csgo

A shared developer profile provides development instructions and tools; the csgo project references it and adds game requirements and checks. A character method references shared generation tools and a csgo rig adaptation; its steps declare capabilities, not machine names. An assignment supplies references and any explicit method choice; a Mac-only check needs a Mac environment. Reserving Claude for required work is allocation policy, not a change to every profile; a Codex alternative must still meet the role, skills, tools and requirements. The person sees one explanation of planned or actual work without browsing every source.

## Editable projects

Projects use the same versioned definition owner as agents and pipelines. `project_create` creates the initial revision and revocable initial membership atomically; `project_update` checks `baseRevision` and saves a complete settings/context bundle. `project_context` reads the current revision and owned text; shipped project files seed definitions rather than overwriting saved heads. No repository or environment is required to save a project. A saved configuration is distinct from readiness.

New executions record the resolved project revision, content and source references. Running work keeps its snapshot; workspace cleanup uses the settings that prepared that workspace. An old workspace without reconstructible cleanup context is preserved with `cleanup_context_unknown`, never cleaned with new settings. Git mirror/export remains deferred; a successful Save establishes DB revision durability, not off-site backup delivery.

### Explicit MCP selection

Any role, including PM, may select several named MCP bindings in the existing profile `mcpServers` list: `{"id":"serena-go","data":{"tools":["initial_instructions","get_symbols_overview"]}}`. Each name is unique, and tool names are explicit. Profiles supply no executable, arguments, environment, URL or credential values. The existing `design-rules` grant retains its opaque experiment data. Reserved internal names and collisions with granted connection names are rejected. Existing PM and baseline definitions do not acquire external MCPs.

The existing private native-account registry owns optional `mcpServers.<name>` runtime bindings. A local binding contains `transport: "stdio"`, absolute trusted `command`, string `args` and optional named executable `dependencies`, explicitly evidenced `ownedDependencies`, and `pathPolicy: "project-relative"`. Only `${executionRoot}` is substituted in arguments; it names the resolved working checkout, not the session artifact directory. No shell evaluation or profile environment grants are accepted. Private execution-local dependency aliases preserve the validated executable identities; only dependencies explicitly declared to need separate ownership use the fixed Fleet launcher. Serena requires this for gopls, which starts in a new session; ordinary Go subprocesses are not automatically wrapped. The launcher validates its execution generation and fixed target hash and inherits stdin/stdout directly, so version probes cannot consume the MCP server's input; the shared service PATH and unselected launch environment remain unchanged. Registry contents are never an execution receipt.

Selected local MCPs, internal Fleet/design-rules servers and existing granted gateway adapters use the same stdio initialization/discovery/call filter and process ownership boundary. The filter exposes only the supplied tool allowlist, preserves tool schemas and requires selected tools to be advertised. Codex/Claude/ACP keep their own native mappings; shared server enforcement does not prove native compatibility. Project-relative path checking is an explicit binding policy, not a claim that arbitrary MCP tools are read-only or understand filesystem scope. Existing gateway connection authorization and mutation receipt protocols remain authoritative. Remote HTTP/SSE MCP is unsupported by this local adapter; gateway HTTP support does not establish remote MCP support.

The executor journals each local MCP guardian's execution and incarnation before acknowledging work. The private Unix endpoint verifies peer identity, executable and ancestry against the open execution; it cannot enroll another execution's group. A private non-inherited control pipe fences sidecar death. The guardian remains available after server exit so reparented language servers can be cleaned. Terminal/restart reconciliation signals a verified guardian, never a bare stored PGID; missing ownership proof retains an unknown outcome and the existing launch/session fence. New containment is Unix-only; Windows parity is not claimed. This qualifies explicitly selected installed servers under the current trusted executor UID. Private readonly aliases and generation/hash checks prevent mistakes and stale state; they are not an OS sandbox against compromised same-UID code, which can bypass filesystem/process controls. Unexpected unbound daemonizing behavior is unsupported and prevents a ready claim. Do not infer blanket authorization for downloaded MCP servers.

`capability-startup` defines startup behavior. Serena is the first declared tool fixture: its manual must be callable and language-server navigation must return the agreed symbol, not just RPC success or `isError: false`. An absent onboarding cache is reported independently. Requested profile, effective appended instructions/skills, resolved binding and actual calls have separate receipts. Tool access does not grant project/account/provider authority.
