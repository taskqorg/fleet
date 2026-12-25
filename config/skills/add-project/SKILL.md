---
name: add-project
description: Add a project to Fleet from one sentence ("add the project X"): find the repository, create the project like a similar one, read what it needs, ask the owner once, check it and finish with a trial task. Use for any request to add, connect or onboard a project.
---

# Add a project

The same operations work inside Fleet and through the outside hub. Do all of it yourself; the owner gets one message.

## 1. Find

- `project_list`: if a project already has the repository, continue with it instead of creating one.
- Find the repository by name: `repos_search` (GitHub) or `projects_search` (GitLab) of a granted connection. Outside Fleet use `connection_call`, or your own forge access. Ambiguous: ask which one.
- Pick a similar project (same forge and group) and read it with `project_detail`. It is the template.

## 2. Read what it needs

Read the README, the CI file, package manifests and deploy files of every repository. List only what they show:

| Need | Where it goes |
|---|---|
| Repositories (several, GitHub and GitLab alike) | `repos[]`, each with its connection, the primary first; `execution.forge: true` to publish |
| Tools: node, pnpm, browser, podman | `execution.tools` |
| Database: server, database, tables, read or write, why | access line |
| Server commands: server, services, level, why | access line |
| Site: address and how it signs in | `agentSiteAccess`; no site: `mode: "not_a_web_app"`. Browser sign-in is the owner's: a line in his message, not a grant |
| Outside services (error tracker, YouTrack, API keys) | owner's list |

No database, site or services: no item and no line.

## 3. Create

Through the outside hub, `project_create` and `project_update` need full access. Without it, hand the settings to the owner.

`project_create {requestId, id, content: {settings, contextFiles}}` from the template's `project_detail`: goal, repos, identity, roles, execution. `settings.id` is the new id, `settings.name` is set, and `settings.contextFiles` lists the path of each `contextFiles` entry (`[]` when none). Leave out:

- `integration` and `approvals`: only a person sets them.
- `errors.bugsink`, `outsideConnections`, `integration.ciRerun`: full access only.
- `environments`: Fleet prepares the checkout on each eligible host and records it.

`data: "personal"` keeps the project off outside agents unless `outsideAgents` is true. Correct a mistake with `project_update` and the current `baseRevision`.

## 4. Check, then ask once

1. `project_readiness {requestId, projectId}` runs the real checks; `mode: "status"` reads the answer. Read it before asking, so the message names what is missing.
2. For each database and server line call `access_grant_ask {projectId, requestId, kind, level, server, scope, reason}`. Put them on one card: every line but the last with `later: true`, the last with `with: [their requestIds]`. The reason says why. The server id is the host name (`pds9`); `access_grants` of the similar project shows the ids in use. Never read the data another way while the card waits. A site grant is only for a `project-http` connection with a catalog: `kind: "site"`, `scope {target, operations}`, `people`, no `server`.
3. Send the owner one message with every item that needs him:
   - each access line: server, database, tables, read or write, why. All are on one card: he presses Approve, or strikes lines by typing `Approve except 2, 3`;
   - each repository's connection, by name, to grant to the project;
   - auto-merge for the project (Projects › Setup), which the trial task needs;
   - missing repository keys, site sign-in, money, new keys, new servers, connections to grant to the project, Bugsink projects;
   - each gap below that applies.

## 5. Report

After his answer, run `project_readiness` again. Report `ready`, or every missing item with its next step and who acts. A `not_tested` item is not proven. Take no needed item away to reach `ready`: only the owner or a person with full access does that.

## 6. Trial task

`task_create` a small text change (for example one README sentence), `task_release`, follow `task_get` until Fleet has done the work, the review and the merge. Then repeat step 5 and report the project `ready` or what is missing.

## Gaps: name them, do not work around them

- Fleet's preparation can file its own Recheck card for a missing repository key, apart from your message.
- Fleet prepares the checkout of the first repository only. For every other one a person clones it on each host and binds it in `environments` (`hostId`, `checkoutPath`, `repo`). Until then report the project not ready, even if readiness says `ready`.
- Publishing with the Fleet GitHub App serves only `taskqorg/fleet`; another GitHub repository needs host forge access.
- The files for site access on pds18 are placed by hand.
