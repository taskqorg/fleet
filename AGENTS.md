# Agent notes

Every agent attempt: read [fleet.md](fleet.md) first, then every shared-core file named in [specq rule delivery](https://github.com/taskqorg/specq/blob/c452ba0005b3924aebe2d708cb07da9c7b04e5d0/engineering/rule-delivery.md#attempt-context). Shared rules are binding at specq commit `c452ba0005b3924aebe2d708cb07da9c7b04e5d0`; use that revision for the core and load linked area rules when needed. The project contract takes precedence on conflicts.

For feature and bugfix work, find the affected topic in the [specification guide](docs/README.md) and read and edit its owning specification. Change `fleet.md` for core invariants, architecture boundaries or the subsystem map. The domain contracts under `docs/contracts/` are binding subsystem specifications.

When pausing, resuming or handing off work, follow the [recovery checkpoint and responsibilities](docs/execution-continuity.md#continuation-and-handoff).

For temporary PostgreSQL fixtures, follow [task placement](docs/contracts/execution-and-dispatch.md#readiness-and-placement) before bootstrap and use the [Linux Fleet heavy-check path](docs/designs/fleet-host-cleanup.md#linux-fleet-heavy-checks). Keep heavy checks in sequence and use the runner's `TMPDIR` for temporary files.

Architecture standard: docs/designs/fleet-standard.md; rules checked by go/coordinator/design_rules_test.go. Its [engineering principles](docs/designs/fleet-standard.md#engineering-principles) bind every attempt.

Design or UI work: run `node scripts/ui-context.ts <page>` and read the principles card and the linked specifications. For work across pages, start with [owner rules](docs/design-system/owner-rules.md) and [Design first](docs/design-system/README.md#design-first). Follow the applicable procedure there before production coding, including for restorations. The [Design-First UI skill](config/skills/design-first-ui/SKILL.md) covers the preview stage. Build screens from `packages/ui`. In a fresh worktree, install the dependencies first ([README, System Verification](README.md#system-verification)). Run `pnpm run check:design` and read its report.

Web UI, CSS or client-side JS work: before writing it, follow the `modern-web-guidance` skill (`config/skills/modern-web-guidance/SKILL.md`; Fleet profiles that build or review UI carry it): search and retrieve the guides for each feature, apply them within the owner rules and `packages/ui`, which win on conflict, and name the guides you applied in the pull request.

**Browser support:** the current stable Chromium only. Features Chromium ships need no fallback or polyfill for other engines.

For Fleet visual QA, follow the [browser rule in the shipped Design-first UI skill](config/skills/design-first-ui/SKILL.md#browser-for-fleet-visual-qa). When the skill is not injected, read that section at the task’s pinned Fleet revision before running browser checks.

EGM artifact directory: .egm

## EGM project context

- After the required attempt bootstrap above, when exploring, explaining, reviewing, debugging, or modifying this repository, start with the root [README.md](README.md).
- Read the `README.md` contracts along the directory path to the relevant component before examining its source code.
- Follow links into relevant child contracts as you narrow the task. Read only the contracts needed for the current task.
- Use the documented interfaces, invariants, and side effects as project context. Verify details against source code when needed; source code takes precedence if documentation disagrees.
- Require delegated subagents to follow the same process.

## Pull request lifecycle

Rules: [delivery pipeline, section 8](docs/designs/fleet-delivery-pipeline.md#8-workers-merge-and-watch-their-own-pull-requests). One task, one branch from `origin/main`, one pull request; no stacks.

Every task brief names its stop condition and its time box, the allotted time of the header. A brief without them gets both from the orchestrator before work starts. A worker that reaches the time box without the stop condition stops and reports what is done and what is not. The code review below is part of delivery, not a local check.

Work converges: a finding is not a task, a pull request's scope does not widen in review, and a review is one full search, then only a closing check of the repair ([delivery pipeline, section 9](docs/designs/fleet-delivery-pipeline.md#9-work-converges)).

1. Commit, fetch `origin/main` and run [`/code-review`](config/skills/code-review/SKILL.md) on the whole branch before publication and fix defects within scope. That self-check does not set the required `code-review` check: after `publish_draft` pushes the head, start a reviewer (`session_start` with role `reviewer`, `reviewHeadSha` and `reviewBranch`) for that pushed head, and use its stored artifact. After a rebase, check `git diff origin/main...HEAD --stat` and investigate unexpected files before publishing.
2. In a managed run, publish through the granted `project-publishing` tools. Check `capabilities`, then call `publish_draft`, request the independent review of the pushed head, call `record_code_review` with the reviewer's artifact, `mark_ready` and, for your own PR when granted, `request_merge`. Supply the reviewed `expectedHeadSha` and a stable `requestId` for each mutation. Read back `status` for that head, including checks and queue state, before retrying an uncertain result.
3. Use the granted GitHub connection for other PR, workflow and release facts. Use `ci_logs` for failed jobs on the publishing branch's exact live head. Keep fetch, diff, commit and rebase in Git. Report a missing tool, grant or provider operation with the project, operation and refusal. Authenticated shell forge commands and the operator landing scripts are outside the managed delivery path.
4. Follow [delivery recovery and landing](docs/designs/fleet-delivery-pipeline.md#8-workers-merge-and-watch-their-own-pull-requests). Follow the managed draft rebase rung or the reviewed recovery route for a ready PR, as specified in the delivery pipeline. For a conflict in `go/contract/*_gen.go`, take either side, run `cd go && go generate ./contract`, stage the result and continue the rebase. Keep any orchestrator veto in effect. Report the observed stage when the task's time box ends. Do not expect the installation minutes after the merge: Fleet releases changes together, an hour after the first merge that an open task waits for, and a merge without a task goes along with the next release. Schedule shows both in the row "Fleet release". For a repair that cannot wait, call `mark_ready` with `releaseNow` ([when a release starts](docs/designs/fleet-delivery-pipeline.md#4-automatic-release)).
5. A change that removes a host-protocol field merges only when `hosts_list` shows no host older than the release that added its replacement (section 5).
6. A new migration is a new file `go/coordinator/migrations/<yyyymmdd>T<hhmm>Z_<slug>.sql` (UTC time, `date -u +%Y%m%dT%H%MZ`), never a numbered section of `schema.sql`; there is no number to take, so parallel branches never clash ([migrations/README.md](go/coordinator/migrations/README.md)).

## Reading the production database

Agents read Fleet's production PostgreSQL only through the `fleet-postgres` connection's MCP tools `mcp__fleet-postgres__sql_query` and `mcp__fleet-postgres__sql_schema`, never `ssh … psql`: each query is read-only, refused when it writes, and on record in the gateway spool ([Fleet's own database](docs/designs/fleet-project-access.md#fleets-own-database)). Fleet's own runs of project `fleet` get the tools with their run token; a person's own Claude Code, Codex and Antigravity get them once that local agent is connected (System › Access › Local agents, [local agents](docs/designs/fleet-connections.md#13-local-agents)). A session that lacks the tools reports it instead of reaching for `psql`. Tables with credential, token or host secret material are not in the grant; masked columns are not built. Read Problems, delivery checks and releases through Fleet operations (`problems_list`, `problem_get`, `delivery_status`, `delivery_history`, `publishing_status`, `task_get`, and `project-publishing` `status` for the current branch), never via `fleet-postgres` SQL: tables such as `problem`, `task_delivery_verification`, `task_site_release` and `task_delivery_result` are outside the DB read grant. Check `sql_schema` before querying unfamiliar tables, and if a session lacks the needed Fleet operation, report it unavailable rather than querying those tables.

## Opening the deployed web app

Use the granted `project-browser` MCP tools to open `https://fleet.ufobe.com` as `site-agents`. Close the browser after the check. Use `hosts_list` or `host_diagnose` to inspect a missing production grant or runtime. The coordinator owns the binding and credentials ([configuration](docs/configuration.md#coding-execution)).

Standalone Orca and access smoke scripts have their own operator procedure ([people access](docs/designs/fleet-people-access.md#agent-access-to-the-web-app)). A standalone script on an owner-held host opens a declared site with a [site pass](docs/designs/fleet-project-access.md#site-passes): run `~/releases/current/fleet-executor site-pass <project> <target> --out <file>` before every run (Fleet itself is `fleet web`; `--curl` writes a cookie file for `curl -b`). It lasts 24 hours and renews itself; no script reads or sends the site's key. Standalone walk and check scripts never print a response, cookie or header dump. A Playwright error can quote request headers and the `CF_Authorization` cookie. They use `scripts/prod-browser.ts` (`prodContext`, `openSignedIn`, `guardOutput`) and print errors only through its `redact`, which keeps the first line and hides Cookie, Authorization and `CF-Access-*` values.

## External agents

The unified standard for external AI agents (Codex, Claude Code, Antigravity and future clients) across all Fleet projects lives in [External agents](docs/contracts/external-agents.md): client and role matrix, Tight H14 update continuity, routes (Hub vs. local connectors), authority, diagnostics, full client lifecycle, and onboarding a new client. A ban in Fleet's code or documents is not by itself the owner's ban: name its source, his words and their date, before you state it as his.

## External services and forges (Fleet connections)

Always use Fleet's granted project connections (`gradus-gitlab`, `github`, `youtrack`, etc.) and `project-publishing` for forge, merge request, and CI pipeline operations instead of falling back to personal host CLI logins (`glab`, `gh`) or asking the owner to run `glab auth login` / `gh auth login`. Host CLI state is not shared across environments and expires independently (`invalid_grant`). When a needed connection tool or project grant is missing, report that Fleet connection gap directly or use `connections_*` within policy instead of requesting host CLI re-authentication.
