# Repository tools

## Overview

Build, CI, documentation, Lab import and delivery tools run from the repository root. These are operator programs, not coordinator operations.

## Interface

| Source | Entry or exported boundary |
|---|---|
| [check.sh](check.sh) | Every check of a change, the same in CI (jobs `go` and `app`) and locally: `scripts/check.sh [go|app|smoke]` ([checks per change](../docs/designs/fleet-delivery-pipeline.md#checks-per-change)). |
| [check-acp-decision.sh](check-acp-decision.sh) | Check the ACP harness predicate against the [decision registry](../docs/designs/fleet-go-code.md#decision-registry). Pass a Git tree ref to check that revision. |
| [check-scratch.sh](check-scratch.sh) | Linux disk scratch for heavy commands and optional disposable PostgreSQL. See [Linux Fleet heavy checks](../docs/designs/fleet-host-cleanup.md#linux-fleet-heavy-checks). |
| [go-test-cost.ts](go-test-cost.ts) | `shards`, `classify`, `summarize`; CLI `shards`, `summary` or `--self-check`: the interim `fleet/coordinator` and `fleet/executor` shards of `check.sh`, the `go test -json` summary (`cost.json`, fails on a failed test or a listed test no shard ran). |
| [docs-report.ts](docs-report.ts) | `kind`, `linkFixOnly`, `anchors`, `links`; CLI `--base <ref>` or `--self-check`. |
| [ui-context.ts](ui-context.ts) | `rules`, `principles`, `cited`, `refs`, `links`, `section`, `context`; CLI `<page>` prints the minimal reading for one page (spec, canvas, blocks, controls, patterns, cited rule texts, the data-layer rules). |
| [app-originals-fixture.ts](app-originals-fixture.ts) | Typed synthetic replies for the [normal app designer capture](../deploy/design-verifier/README.md#capture-app-originals-in-a-designer-execution). |
| [page-budget.ts](page-budget.ts) | CLI `[--fixture] [--server-only] [--navigation] [/path ...]`: 20 runs of the inbox timing scenarios at 300 ms RTT, per-read Server-Timing with `PAGE_BUDGET_OPS=1`, and statement timing ([data layer](../docs/designs/fleet-data-layer.md)); a tool, not a gate. |
| [hscroll.ts](hscroll.ts) | CLI `[path...]`: every sideways overflow of the deployed site at 1440, 1100, 768 and 390 px over the section routes and their first details, as site-agents ([OR-66](../docs/design-system/patterns/no-horizontal-scroll.md#rules-kept-here)); a tool, not a gate. |
| [queue-value.ts](queue-value.ts) | `parseExport`, `blind`, `sliceSha`, `obligations`, `compare`; CLI `blind` or `compare` over anonymized exports ([measurement contract](queue-value.md)); a tool, not a gate. Synthetic scenarios by hand: `node scripts/queue-value.check.ts`. |
| [lab-drift.ts](lab-drift.ts) | `Source`, `Status`, `slug`, `section`, `hash`, `repoDir`, `current`, `check`, `registryDir`, `loadRegistry`, `run`; CLI can report, `--write`, or `--pin` registry sources. |
| [lab-example-format.ts](lab-example-format.ts) | `ExampleFile`, `Example`, `useCaseIds`, `parseExample`: validated canonical Lab inputs. |
| [lab-export.ts](lab-export.ts) | `parseExport`, `examplesFromExport`: version-1 project exports to inline examples. |
| [lab-examples.ts](lab-examples.ts) | `readExamples`, `fileBytes`, `runChecks`, `checkExample`, `importExamples`; CLI `check`, `import`, `from-export`. |
| [connections-import.sh](connections-import.sh) | Import a key file into the coordinator host's connection secret directories, printing fingerprints. |
| [host-secret.sh](host-secret.sh) | Create a host-secret file without overwriting it; print only its SHA-256. |
| [key-add.sh](key-add.sh) | Read one provider key from stdin and call `connections_key_add`; print the projected fingerprint/state reply. |
| [delivery-latency.sh](delivery-latency.sh) | Report merged PR stage times from GitHub, current host updates and the PDS18 journal. |
| [watch-landing.sh](watch-landing.sh), [watch-landings.sh](watch-landings.sh) | Operator tools using the operator's GitHub CLI. Observe one PR, or concurrent open/queued/recently merged PRs, through release and host/site installation. Managed runs use Fleet Publishing. After a landing, `watch-landings.sh` prints the J1–J5 walk report ([tests/journeys/walk.ts](../tests/journeys/walk.ts)) without changing its exit. |
| [lab/](lab/README.md) | Shipped pipeline scripts and Blender artifact processing. |

## Inbox baseline

Build with `pnpm run build` and use the installed Playwright Chromium and PostgreSQL tools. Run `node scripts/page-budget.ts --fixture` from the repository root. The fixture uses separate test data, an invented owner, and the PostgreSQL app role `fleet_app`. It changes one invented question and restarts only its own coordinator. Base the PR tables on the command's output. Use `--server-only` when only HTTP or SQL evidence is needed. Use `--navigation` to include the simulated Alt-Tab and browser Back samples.

In a Fleet run with managed browser and PostgreSQL fixture capabilities, serve the Tasks fixture from the native shell:

```sh
scripts/check-scratch.sh --pg -- node scripts/page-budget.ts --serve-fixture /tasks
```

While the command runs, open the printed origin with `project-browser`. Read `POST /api/ops/me` in that browser and confirm `owner@trial.test` before opening `/tasks`. Start [request outcomes](../docs/contracts/managed-browser.md#browser-runtime) before opening the browser to record the Tasks document and list reads. Close the browser and interrupt the fixture command afterward.

Omit `--fixture` for read-only production probes. Source the Access service token as described in [AGENTS.md](../AGENTS.md) or run with an authorized, private Playwright storage state in `PAGE_BUDGET_STORAGE_STATE`. Daily Summary needs an owner. Production restart and change scenarios need separate observations. A new document in a warm browser profile measures web content startup with a stored copy as a proxy for PWA launch. Record native installed-app launch separately. The network profile adds 300 ms of Chromium latency to the connection’s existing latency. Production browser routing blocks app writes and disables the HTTP cache.

## Invariants

- `lab-example-format.ts:parseExample` rejects unknown use cases, duplicate paths/check IDs and invalid relative paths. `lab-examples.ts:fileBytes` checks binary seed hashes.
- `lab-examples.ts:checkExample` checks the reference and untouched input separately; examples with no script checks remain owner-rated.
- The J1–J5 walk report is information only: a missing baseline, artifact or token becomes a line of text, never a failure.
- `docs-report.ts` reports warnings without failing the build. Its scope and classification follow [docs governance](../docs/designs/fleet-docs-governance.md).

## Side Effects

`check.sh` installs dependencies, builds binaries, starts a test database and runs checks. Lab example checks execute shell commands in temporary directories; import sends approved examples to the coordinator. Registry `--write` and `--pin` edit configuration. Key tools write secret files or call the deployed app. Delivery tools read GitHub/site/journal data and fetch Git refs. Do not run mutating commands merely to inspect their interface.

## Verification

Selected design evidence: [handoff checker and Queue/Hosts replay](../docs/design-system/README.md#run-the-handoff-check).

Documentation changes: `node scripts/docs-report.ts --base origin/main` and `git diff --check`.
Every change: `scripts/check.sh` (about a minute; [fleet.md](../fleet.md#verification)).
