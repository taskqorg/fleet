---
name: site-verify
description: Check a project's site through the managed browser: whoami first, the evidence to record, dev-target freedom, and never asking the owner to sign in. Use for any task whose acceptance needs a live site check (liveCheck, a declared site target, or a browser line in the brief).
---

# site-verify

A site check is a standard procedure on every project. The project's declared site target, its grant and the browser tool are set up by the owner and placement; you do not ask for them.

## Procedure

1. Use the project-browser tools of your session. They are granted only when Fleet placed you on a host and profile that has the browser and a resolvable owner grant for your target (`siteTargetId`). If the tools are missing, the check is unmet: report it through `worker_done` as failed with the evidence in the summary, never as passed. Add the exact `liveCheck` key and `liveCheckGap` only when Fleet issued a key to your run; a run with no issued key sends the failed outcome and summary alone.
2. whoami first: read the target's identity (the project's identity probe, for example its `me` route) before any other step. The identity must equal the target's expected identity (for the cs `dev-next` target: `agent-admin@dev-next.invalid`). A different or missing identity stops the check: record it as failed.
3. Do the check the task names. Open each page the task requests with `navigate` (its own URL, not a click from another page), then use `read`, `evaluate` or `request_outcomes` for exact text, state and status; close the browser at the end.
4. Record evidence in the worker report, and save a screenshot or response with `artifact_save`:
   - the URL and the target id;
   - the whoami result (identity read back);
   - the release sha the page serves, when the site shows one;
   - one screenshot or the response that proves each claimed surface.
5. Report each verified surface by name. Zero verified surfaces is a failed check.

## Rules

- Fleet accepts a site-check task automatically only with browser-session proof on its target: a verified identity readback on your run, the current grant generation, and every page the task requests (a URL on the target, or a `/path` in a sentence that names the target or follows one in the same paragraph) loaded by your run's browser with a successful response. Prose alone does not accept it.
- A target with scope `operator` (a dev target) allows any action with no confirmation (owner decision 2026-12-16). A `verify_read_only` target allows reads only.
- A Fleet check that needs a viewer uses the [restricted verification target](../../../docs/designs/fleet-project-access.md#restricted-fleet-verification-target), never `web`, which signs in with full access. No such target or grant: report the check unavailable and name the next step there.
- Never ask the owner to sign in, to provide or select an account, or to grant the browser. A missing grant is a Problem `host_not_eligible` that Fleet shows; report the gap and stop.

The launch probe, the whoami call alone, an unrelated page and a 404 or 500 page are not proof of a requested page. A task that names no page on the target is accepted by a person, not automatically.
