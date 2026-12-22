# Repository tools

## Overview

Build, CI, documentation, Lab import and delivery tools run from the repository root. These are operator programs, not coordinator operations.

## Interface

| Source | Entry or exported boundary |
|---|---|
| [check.sh](check.sh) | Every check of a change, the same in CI (jobs `go` and `app`) and locally: `scripts/check.sh [go|app]` ([checks per change](../docs/designs/fleet-delivery-pipeline.md#checks-per-change)). |
| [go-test-cost.ts](go-test-cost.ts) | `shards`, `classify`, `summarize`, `comment`; CLI `shards`, `summary`, `comment` or `--self-check`: the interim `fleet/coordinator` and `fleet/executor` shards of `check.sh`, the `go test -json` summary (`cost.json`, fails on a failed test or a listed test no shard ran) and the PR test cost comment against the latest `main` artifact. |
| [design-report-comment.ts](design-report-comment.ts) | `diffReport`, `appNotRun`, `comment`: the PR design report comment against the latest `main` artifact (new, fixed, changed figures; standing report folded); `--self-check`. |
| [docs-report.ts](docs-report.ts) | `kind`, `linkFixOnly`, `anchors`, `links`; CLI `--base <ref>` or `--self-check`. |
| [ui-context.ts](ui-context.ts) | `rules`, `principles`, `cited`, `refs`, `links`, `section`, `context`; CLI `<page>` prints the minimal reading for one page (spec, canvas, blocks, controls, patterns, cited rule texts, the data-layer rules). |
| [app-originals-fixture.ts](app-originals-fixture.ts) | Typed synthetic replies for the [normal app designer capture](../deploy/design-verifier/README.md#capture-app-originals-in-a-designer-execution). |
| [parity-policy.mjs](parity-policy.mjs) | CLI `[--check] <policy.json>`: the protected parity policy with its route cases taken from `app-originals-fixture.ts` ([Parity policy](#parity-policy)). |
| [page-budget.ts](page-budget.ts) | CLI `[--fixture] [--server-only] [--navigation] [/path ...]`: 20 runs of the inbox timing scenarios at 300 ms RTT, per-read Server-Timing with `PAGE_BUDGET_OPS=1`, and statement timing ([data layer](../docs/designs/fleet-data-layer.md)); a tool, not a gate. |
| [hscroll.ts](hscroll.ts) | CLI `[path...]`: every sideways overflow of the deployed site at 1440, 1100, 768 and 390 px over the section routes and their first details, as site-agents ([OR-66](../docs/design-system/patterns/no-horizontal-scroll.md#rules-kept-here)); a tool, not a gate. |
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

## Parity policy

The route cases of `/etc/fleet-design-verifier/parity-v2.json` on PDS18 come from [app-originals-fixture.ts](app-originals-fixture.ts). The CI job `go` renders those fixtures against the current app. When a view changes its reads, update the fixture in the same change, then install the policy again. `--check` lists each case as `current` or `stale` and exits 1 when one is stale. The verifier reads the policy for every check, so an install needs no restart. The step runs on the Node of the verifier unit, because the system Node of PDS18 cannot load TypeScript files.

Run from a checkout of the reviewed commit. The policy is generated on PDS18 from its own installed copy, which keeps the reviewed impact paths:

```sh
git archive HEAD contracts scripts deploy/design-verifier packages/ui/scripts | ssh pds18 '
  set -eu
  p=/etc/fleet-design-verifier/parity-v2.json; d=$(mktemp -d); trap "rm -rf $d" EXIT
  node=$(systemctl show -p ExecStart --value fleet-design-verifier | sed -n "s/.*path=\([^ ;]*\).*/\1/p")
  tar -x -C "$d"; cd "$d"
  "$node" scripts/parity-policy.mjs "$p" > new.json
  "$node" scripts/parity-policy.mjs --check new.json
  b="$p.bak-$(date -u +%Y%m%dT%H%M%SZ)"
  sudo cp -p "$p" "$b"; echo "backup $b"
  sudo install -o root -g root -m 0644 new.json "$p.new"
  sudo mv "$p.new" "$p"
  "$node" scripts/parity-policy.mjs --check "$p"
  sha256sum "$b" "$p"'
```

Check: every case reads `current` and both hashes are printed. Then run two consecutive parity passes through the service as in [the verifier README](../deploy/design-verifier/README.md#render-and-check-the-live-qualification) and confirm that both receipts carry the new policy hash and equal `actualSha256` values for each frame. An original selected with earlier fixture data must be captured again, because the page now shows other content. Rollback: `sudo cp -p <backup> /etc/fleet-design-verifier/parity-v2.json.new && sudo mv /etc/fleet-design-verifier/parity-v2.json.new /etc/fleet-design-verifier/parity-v2.json`.

## Inbox baseline

Build with `pnpm run build` and use the installed Playwright Chromium and PostgreSQL tools. Run `node scripts/page-budget.ts --fixture` from the repository root. The fixture uses separate test data, an invented owner, and the PostgreSQL app role `fleet_app`. It changes one invented question and restarts only its own coordinator. Base the PR tables on the command's output. Use `--server-only` when only HTTP or SQL evidence is needed. Use `--navigation` to include the simulated Alt-Tab and browser Back samples.

Omit `--fixture` for read-only production probes. Source the Access service token as described in [AGENTS.md](../AGENTS.md) or run with an authorized, private Playwright storage state in `PAGE_BUDGET_STORAGE_STATE`. Daily Summary needs an owner. Production restart and change scenarios need separate observations. A new document in a warm browser profile measures web content startup with a stored copy as a proxy for PWA launch. Record native installed-app launch separately. The network profile adds 300 ms of Chromium latency to the connection’s existing latency. Production browser routing blocks app writes and disables the HTTP cache.

## Invariants

- `lab-example-format.ts:parseExample` rejects unknown use cases, duplicate paths/check IDs and invalid relative paths. `lab-examples.ts:fileBytes` checks binary seed hashes.
- `lab-examples.ts:checkExample` checks the reference and untouched input separately; examples with no script checks remain owner/judge-rated.
- `go-test-cost.ts comment` is information only: a missing artifact becomes a line of text.
- `design-report-comment.ts` and the J1–J5 walk report information only: a missing baseline, artifact or token becomes a line of text, never a failure.
- `docs-report.ts` reports warnings without failing the build. Its scope and classification follow [docs governance](../docs/designs/fleet-docs-governance.md).

## Side Effects

`check.sh` installs dependencies, builds binaries, starts a test database and runs checks. Lab example checks execute shell commands in temporary directories; import sends approved examples to the coordinator. Registry `--write` and `--pin` edit configuration. Key tools write secret files or call the deployed app. Delivery tools read GitHub/site/journal data and fetch Git refs. Do not run mutating commands merely to inspect their interface.

## Verification

Documentation changes: `node scripts/docs-report.ts --base origin/main` and `git diff --check`.
Every change: `scripts/check.sh` (about a minute; [fleet.md](../fleet.md#verification)).
