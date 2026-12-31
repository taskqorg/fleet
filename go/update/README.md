# Updater

## Overview

`fleet-update` installs signed Fleet releases on executor hosts and PDS18. It verifies artifacts before activation, tracks update state, health-checks restarts, and rolls back unhealthy native releases.

## Interface

- `fleet-update executor` updates one executor host.
- `fleet-update pds18` updates the coordinator side, PDS18 executor, and UI independently. It installs the `fleet-postgres-backup` system timer and service and atomically refreshes the existing `fleet-backup.sh` in the protected fleet runtime directory from the verified updater.
- `fleet-update backup-postgres` is the pds18 service entry point. A first run starts after installation, then the timer runs nightly. `fleet-update prove-postgres-backup` restores the newest nightly archive: the finished dump starts it, and a timer repeats it later if it is still unproved. `fleet-update prove-pre-deploy-backup` restores a pre-deploy dump after its release is healthy; `pds18` starts it while a check is owed. See the [backup contract](../../docs/designs/fleet-system-management.md#backups).
- `fleet-update prepare-trigger-drop-backup` lets the existing PDS18 root operator prepare one protected source-bound archive for the pending DROP. It runs the same private restore and records evidence for independent review. It does not authorize a migration or replace an existing qualification slot.
- `fleet-update install-local <verified-stage> <releases>` prepares the managed CLI cache and switches the local release under the same lock as auto-update.
- `fleet-update selftest` verifies the compiled-in Ed25519 release-key setup.
- `fleet-update replay-executor` verifies a signed release by tag and commit and can replay it on an authorized disposable executor environment. See [exact-release replay](../../docs/designs/fleet-executor-delivery.md#exact-release-replay).
- The files it shares with the executor are declared in [`contracts/host-files.schema.json`](../../contracts/host-files.schema.json) and generated into `contract`: `update.json` (`contract.UpdateSignal`, written by the executor), `update-state.json` (`contract.UpdateStateFile`, whose `last` the executor sends in its poll), and on PDS18 `pds18-state.json` (`contract.Pds18StateFile`, read by the coordinator). Hosts run mixed versions during an update, so these shapes change only compatibly.
- The same state file holds the first decisive executor probe for the latest probed release. A matching signal can identify its writer's process start. Missing signals and signals from another release leave that join unknown. The result is read through the existing host diagnosis.
- The PDS18 Linux unit can report [installed updater evidence](../../docs/designs/fleet-self-update.md#32-one-run) through its existing root span batch.

## Invariants

- Exactly one installer holds the releases-directory lock on Linux. The updater and the manual direct-link paths use the same directory inode ([update.go: `lockReleases`](update.go), [manual installer](../../deploy/install-release.sh)). Guarded activation retains the checked rollback target through the switch.
- A release requires a signed `SHA256SUMS`, a matching artifact digest, the requested version in `release.json`, and successful binary selftests before installation ([update.go: `fetch`](update.go)).
- Before switching executors, [`harnesses.go`](harnesses.go) installs the pinned payloads of every managed kind (agent CLIs, host tools; `harnessrelease.Kinds`) after digest verification, unpacking vendor archives with their local links ([`payload.go`](payload.go)), runs each new component's `--version` (one that does not start or names another version refuses the release), and keeps payloads for `current`, `previous`, and any release pinned by `<data>/active-releases/<ver>.lock` (via `flock`), and the three tools that the installed design capture reads (`/opt/fleet-design-verifier/current`); when that record cannot be read, nothing is pruned.
- Archive extraction permits only local regular-file and directory entries. Installed files become read-only, and release links are changed through temporary symlinks ([update.go: `unpack`, `install`, `relink`](update.go)).
- Native activation and recovery restarts request the [local drain](../../docs/designs/fleet-self-update.md#33-restarts) before switching or restarting a service. The executor requires a ready lease. After a busy drain, a later updater run retries the pending activation.

- The pending guarded trigger column drop requires the actual rollback target in signed `checkedWith`, a matching exact-pair receipt and a recent matching restore proof before activation ([trigger_drop.go](trigger_drop.go), [install fence](../../docs/designs/fleet-self-update.md#32-one-run)).
- On PDS18 the gateway is updated by [handoff](../../docs/designs/fleet-self-update.md#33-restarts): after the release is healthy, a second unit serves while the primary finishes its accepted calls ([gateway_handoff.go](gateway_handoff.go)).
- A release must become healthy after restart (or in-place executor `selfExec` before falling back to unit restart); after three unhealthy starts the updater restores `previous`, records the refusal, and rotates pre-deploy dumps on the next updater pass ([update.go: `settle`, `pruneDumps`, `pruneReleases`](update.go)).
- After installing a coordinator or UI release and before its restart, the app's source maps go to Bugsink when `/etc/fleet/bugsink/` holds `ci-token` and `ingest-url` (PDS18); a failed upload is only a warning ([sourcemaps.go: `uploadSourcemaps`](sourcemaps.go), [error tracking](../../docs/designs/fleet-error-tracking.md#6-source-maps)).
- Cached release metadata is returned only after validation. UI state remains independent from native rollout state, and both UI and native coordinator releases pool hashed `assets/*` into the UI root with 7-day mtime pruning ([update.go: `getCached`](update.go), [ui.go: `cycleUI`, `poolUIAssets`](ui.go)).
- HTTP clients come from [`httpClient`](httpclient.go). Goroutines go through `errtrack.Go` (`TestGoroutineRule` in [`go/errtrack`](../errtrack/README.md)).

## Side effects

- Unexpected errors and panics go to Bugsink through [`errtrack`](../errtrack/README.md) with `errtrack.DSN()`, tagged `service` fleet-update.

- Downloads release metadata and archives, writes cached metadata and update state, installs release trees and symlinks, restarts services, and prunes obsolete releases ([update.go: `fetch`, `install`, `pruneReleases`](update.go)).
- On PDS18 it may upload source maps to Bugsink's loopback address, rely on a restore-tested dump or take a fresh `pg_dump` before a release that carries a new migration, copy the verified updater to its root-owned path, write the gateway handoff unit and drop-in into `fleet`'s user units, and update UI release files ([main.go: `runPDS18`, `installUpdater`](main.go), [ui.go: `cycleUI`](ui.go)).

## Verification

Run from `go/`:

```sh
go test ./update
go test ./update -run TestDesignRules
go run ./update selftest
```
