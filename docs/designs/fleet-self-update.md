# Fleet self-update

*   **Author:** Alex Kirs
*   **Status:** Proposed
*   **Date:** 2026-11-11
*   **Input:** the self-update brief (in the pull request description), accepted by the owner on 2026-11-11 with its six recommendations and decision 8 ("a host works with the documented default paths only; an update never rewrites host env files")

--------------------------------------------------------------------------------

## Overview

Every Fleet host installs a new release by itself. A release workflow, started by the [release train](fleet-delivery-pipeline.md#4-automatic-release) or by manual dispatch for a qualified runtime candidate on `main`, publishes one tarball per target on GitHub Releases with checksums signed by the release key and build provenance. On each host a one-shot `fleet-update` command, started by a systemd timer or a launchd agent (every 10 seconds on PDS18, every 5 minutes on executors), decides whether a newer release should run there, verifies it, installs it into `releases/<version>/`, switches `current`, restarts that host's Fleet services and rolls back by itself when the new version does not come up healthy.

The design copies the CoreQ update model ([coreq.md](https://github.com/taskqorg/coreq/blob/main/coreq.md), sections Release artifacts, Update, Launcher) into Go; Fleet does not link the Rust crate ([stack](fleet-stack.md)). `COREQ-R<n>` names the CoreQ rule a step copies; [deviations](#deviations-from-coreq) are listed. `R2` and `R5` are principles of the [Fleet contract](../../fleet.md#principles).

### Terms

*   **Host, holder, host record**: a machine running Fleet services, the person who holds it, and its record `host:<id>` ([people access §3](fleet-people-access.md#3-hosts-records-secrets-and-trust)).
*   **Host observation**: document kind `host-observation`, rewritten by the coordinator on every executor poll (`go/coordinator/host_poll.go`).
*   **Host problem**: an entry in the observation's `problems`, shown by `hosts_list`.
*   **`hosts_list`, `hosts_update`**: shared operations (R2), callable by agents, the web app and `POST /api/ops/<name>`.
*   **Needs-you question**: a row in the `question` table addressed to a person, keyed by `cause`. Dispatch stalls use [Problems](fleet-system-management.md#problems-anomalies-with-a-bot-owner).
*   **Setting change**: a `setting-change` document recorded for every host-field change (`hostsUpdate`).

## The Problem

Fleet runs on three hosts: PDS18 (Linux: coordinator, gateway, Access origin guard, executor), the owner's Mac (executor) and Windows/WSL (executor). Hosts held by other people follow. Every install is manual ([deploy runbook](../../deploy/README.md)): download two CI artifacts, repack the Mac tarball, copy files, check SHA-256, take a `pg_dump` as `postgres`, run `install-release.sh`, restart units. Agent sessions must coordinate so installs do not cross. The cost grows per host, and a host held by someone else cannot wait for the owner.

Also wrong today:

*   CI publishes only workflow artifacts. They expire, need an authenticated `gh`, and carry no provenance ([executor delivery](fleet-executor-delivery.md)).
*   Executors report no version.
*   Executor env files carry values every host needs (`FLEET_STORE_ENDPOINT_HOSTS`, the Mac `PATH`). A missing line breaks uploads silently.

## Goals

*   A green `main` batch releases by itself ([delivery pipeline](fleet-delivery-pipeline.md#4-automatic-release), superseding the tag of this design); no host needs a human after its first install.
*   An executor never runs a version newer than its coordinator's healthy version.
*   A release that fails verification, selftest or health is never left running.
*   A transient failure (network, GitHub, Sigstore, coordinator restart) never blocks a release; the next run retries.
*   The holder can switch updates off or hold them until a time, on their host only.
*   `hosts_list` shows each host's running version and last update result; a failed update raises one needs-you question per host and version.
*   No install step asks for a hand-edited env line; every default ships in the release.

## Non-Goals

*   Release channels, staged rollouts, signing beyond GitHub build provenance, coordinator push.
*   Automatic database restore.
*   Operator UI buttons "update now", "roll back", release notes (stage 2).
*   Windows native executor.

## Decisions (defaults the owner can overturn)

The brief left four points to the draft.

*   **Executor lag.** The coordinator serves executors of its previous release (N-1) and its own (N). An older executor can continue existing work and shows host problem `version-behind`. New work on intermittent hosts follows the [executor rollout floor](fleet-host-updates.md#delivery-evidence). Any host protocol change stays readable by an N-1 executor; a removal waits one release (expand, then contract).
*   **Version scheme.** CoreQ's as is: `N.yymmdd.M`, major, UTC date of the release run (computed by the pipeline since the [delivery pipeline](fleet-delivery-pipeline.md#4-automatic-release); before, the tag date), sequence on that day from 0. First release `1.261111.0`, tag `v1.261111.0`. Comparison by numeric dot parts.
*   **`autoUpdate`.** Host field: `"on"` (default when absent), `"off"`, or an RFC 3339 time ending in `Z` meaning "hold until then". `hosts_update` refuses other forms with 400; a time in the past is accepted and means on. The host compares against its own UTC clock.
*   **Minimal env.** One line, `FLEET_HOST_ID=<id>`, the host's identity. The coordinator URL `https://fleet.ufobe.com` and every other value ship as release defaults ([section 5](#5-config-defaults-and-env)). Other env lines remain optional overrides.
*   **`version-behind` edge.** Flagged at N-2 or older; N-1 is served without a flag.

### Decision: release signature

Owner rule (2026-11-11): standard library first; sigstore only for a guarantee Ed25519 lacks for Fleet. The guarantees Fleet needs are "built by `release.yml` on a `v*` tag of `taskqorg/fleet`" and "not altered after the build". An Ed25519 key held only by the GitHub environment `release` (deployment rule: tags `v*`) gives both: only a job of a `v*` tag run can read it, and the signature covers `SHA256SUMS`, whose lines name the version. Sigstore adds a public transparency log and no long-lived key; for one repository with one owner neither is needed at update time. So `release.yml` signs `SHA256SUMS` with the private key (secret `FLEET_RELEASE_KEY`, environment `release`) into `SHA256SUMS.sig`, and `fleet-update` checks it with `crypto/ed25519` against the public key compiled in (`go/update/main.go`). Zero new modules; no network service besides GitHub at update time. `actions/attest-build-provenance` still runs, so the release carries public provenance (`provenance.sigstore.jsonl`) anyone can check with `gh attestation verify`. Key rotation: a new key pair, the secret replaced, the new public key in the next release; hosts take that release with the old key's signature.

## Critical User Journeys (CUJs)

### CUJ 1: Owner releases

Target: replaced by a merge that releases by itself ([delivery pipeline](fleet-delivery-pipeline.md#4-automatic-release)); the steps below hold until it is built.

*   **Given**: commit C on `main`; its `ci` run may still be running. Every host has `autoUpdate: "on"`.
*   **When**: the owner runs `git tag v1.261111.0 C && git push origin v1.261111.0`.
*   **Then**: the release workflow waits for C's `app` job, builds, publishes. Within about 2 minutes PDS18's run installs the coordinator, gateway, guard and the PDS18 executor. Each other executor installs on its next run after the coordinator is healthy. `hosts_list` shows `version: 1.261111.0`, `update.state: ok` for every host.

### CUJ 2: Bad release on PDS18

*   **Given**: release N's coordinator exits at start.
*   **When**: PDS18's `fleet-update` installs N.
*   **Then**: three unhealthy starts in one run; `current` goes back to `previous`; N is refused on PDS18; the coordinator never reported N as healthy, so no executor moves. The owner gets one needs-you question "pds18: update to N rolled back (unhealthy)". Runs skip N until a newer tag appears.

### CUJ 3: Holder holds updates

*   **Given**: Alina holds her Mac and has a demo tomorrow.
*   **When**: she calls `hosts_update {id: "alina-mac", autoUpdate: "2026-11-13T09:00:00Z"}`.
*   **Then**: her executor stays on its version until that time, then installs on the next run. If the coordinator moved two releases meanwhile, her row shows `version-behind`; work still runs.

### CUJ 4: Tampered asset

*   **Given**: a release asset does not match its provenance.
*   **When**: `fleet-update` downloads it.
*   **Then**: verification fails before any file of it runs; nothing changes; that version is refused on the host with reason `provenance`; one needs-you question.

## Technical Plan (Architecture)

### Parts

```text
 owner: git tag v<ver> ──► release.yml: wait for green CI, build 2 tarballs, selftest (linux; each Mac on install),
                           migration check, SHA256SUMS + .sig, latest.json, provenance ──► GitHub Release (public)
                                                                     ▲ fetched by every fleet-update
                                                                     │
 PDS18 root timer ─ fleet-update pds18 ─────────────────────────────┤
   reads latest.json; version + autoUpdate from 127.0.0.1 /api/health│
   stage + verify + selftest in /var/lib/fleet-update (root only)     │
   pg_dump, install /home/fleet/releases, restart coordinator/gw/guard│
   health 30 s, 3 starts → rollback; write releases/<ver>/healthy     │
   then install /opt/fleet-agent/releases, restart PDS18 executor     │
                                                                      │
 other host user timer ─ fleet-update executor ───────────────────────┘
   reads <data>/update/update.json (target, autoUpdate) written by its executor
   verify, selftest, install ~/releases, restart executor, health, write update-state.json

 executor poll ──► coordinator /api/hosts/poll
   body: version, update (from update-state.json)    answer: + target, autoUpdate
   coordinator: host-observation.version/update ─► hosts_list, version-behind, needs-you
   target = coordinator's newest version with a healthy marker
   pds18 row: coordinator also reads /var/lib/fleet-update/pds18-state.json
```

### 1. Release workflow

Trigger, gate and version are replaced by the [delivery pipeline](fleet-delivery-pipeline.md#4-automatic-release) (runs that Fleet, a label or a person starts on `main`, computed version, automatic tag); build, selftest and publish stay as below; `migrate-check` is now a step of `build` over the last 5 releases ([section 5](fleet-delivery-pipeline.md#5-compatibility-across-skipped-versions)). Originally: `.github/workflows/release.yml`, `on: push: tags: ['v*']`. Permissions per job, only what each writes (COREQ-R7).

*   **Job `gate`** (`contents: read`, `actions: read`, checkout with `fetch-depth: 0`):
    *   Refuse a tag whose name is not `v<N>.<yymmdd>.<M>` (strict regex `^v[1-9][0-9]*\.[0-9]{6}\.(0|[1-9][0-9]*)$`) with `yymmdd` the UTC date of the annotated tag's tagger date (lightweight tag: the commit date), or whose commit is not an ancestor of `origin/main`, or whose version is not newer than the current latest release.
    *   Find the `ci` run with `gh run list --workflow ci --commit <sha> --event push --branch main --json databaseId,status`. No run yet: poll every 30 s. Then `gh run watch <id>` until it completes. Both waits end at the gate job's `timeout-minutes` (GitHub's default 360). Proceed only when job `app` concluded `success`; the report jobs do not gate. A timeout fails the release; the owner re-runs the workflow, no new tag needed.
    *   Output `previous`: the version of the latest published release (empty for the first release); a tag whose release never published is skipped.
*   **Job `build`** (`needs: gate`, `contents: read`): `deploy/build-release.sh <commit> out <version> <previous> linux/amd64 darwin/arm64`, the one build script for releases and local trials. Each tarball `fleet-<ver>-<os>-<arch>.tgz` holds `fleet-coordinator`, `fleet-gateway`, `fleet-executor`, `fleet-update`, `dist/app/`, `config/`, `deploy/` (unit files, `install-release.sh`, `status.sh`) and `release.json` `{version, previous, commit, target, builtAt}`. Runs every linux binary's `selftest`. Uploads the tarballs with `actions/upload-artifact`.
*   **No macOS job** (removed 2026-11-12, [delivery pipeline, section 4](fleet-delivery-pipeline.md#4-automatic-release)): the darwin tarball is a `CGO_ENABLED=0` cross-build checked static in CI; each Mac's `fleet-update` runs the `selftest` of every binary it runs before switching (step 7 below, COREQ-R25).
*   **Migration check** (originally a job `migrate-check` with `needs: build`; now a step of `build`, see above): on the runner's PostgreSQL, the newest published release's coordinator builds the database, the new coordinator migrates it, and each of the last 5 published releases' coordinators then starts on it and must answer `/api/health` 200 ([delivery pipeline, section 5](fleet-delivery-pipeline.md#5-compatibility-across-skipped-versions)). Skipped when there is no published release. This enforces "expand in N, contract in N+1": a migration that breaks a checked release's coordinator never publishes.
*   **Job `publish`** (`needs: build` and job `supersede`: a run for the head of `main` whose commit `main` has since moved past with workflow changes publishes nothing, [delivery pipeline, section 4](fleet-delivery-pipeline.md#4-automatic-release); a UI release needs only `gate` and `qualify` and signs the `fleet-ui` tree of the qualifying ci run; environment `release`, `contents: write`, `id-token: write`, `attestations: write`): signs `SHA256SUMS` (written by the build) into `SHA256SUMS.sig` with `openssl pkeyutl -sign -rawin` and the secret `FLEET_RELEASE_KEY`, writes `latest.json` `{"version", "files": {"linux-amd64": "<file>", "darwin-arm64": "<file>"}}`; `actions/attest-build-provenance` over both tarballs, its bundle saved as `provenance.sigstore.jsonl`; `gh release create v<ver> --latest` with the six files.

The merge queue builds no tarballs: job `build` builds them after the merge, and the release signs those bytes ([checks per change](fleet-delivery-pipeline.md#checks-per-change)).

### 2. Versions in binaries

*   Every binary has `var version = "dev"`, set by `-ldflags "-X main.version=<ver>"` (the gateway already has it).
*   `/api/health` adds `version` (and `autoUpdate`, section 4).
*   Each binary gets `selftest` (executor: a new entry of its `subcommands` map in `go/executor/main.go`; coordinator: checked in `main()` before the first `need(...)`), printing `<name> <version>: selftest ok`. Coordinator: parse `config/` defaults and the embedded migrations, no database. Executor: open an in-memory SQLite journal, load the harness table. `fleet-update`: decode the compiled-in release public key. CoreQ's offline selftest env (`<ENV>_SELFTEST_OFFLINE=1`) is not needed: no Fleet selftest uses the network.
*   `fleet-update` never installs `dev`.

### 3. `fleet-update`

New Go command `go/update/` (binary `fleet-update`), in every tarball, standard library only. One run, then exit; the timer repeats. The release repository `taskqorg/fleet` and the release public key are compiled in (COREQ-R8).

Subcommands:

*   `fleet-update pds18`: root on PDS18. Updates the coordinator side, then the PDS18 executor.
*   `fleet-update executor`: the executor service user on every other host.
*   `fleet-update selftest`.

#### 3.1 Layout

Releases root `R`: `~/releases` of the service user; on PDS18 `/home/fleet/releases` (coordinator side) and `/opt/fleet-agent/releases` (PDS18 executor, root-owned, so `fleet-agent` cannot replace its own executor).

*   `R/<ver>/`: unpacked tarball, directories 0755 and files read-only. Prune `chmod`s before removing.
*   `R/current`, `R/previous`: relative symlinks (`current -> <ver>`), replaced atomically (`current.tmp-<pid>`, then rename). Units keep `ExecStart=…/releases/current/<binary>`.
*   Agent sandboxes never write `R`, the unit files, `~/.config/fleet` or `<data dir>/update`; the updater does ([trusted install paths](fleet-code-mode.md#root-owned-install-paths)).
*   `R/<ver>/starts`, `R/<ver>/healthy`: unhealthy start count, healthy marker (COREQ-R16).
*   State directory `S`: executor hosts `<data dir>/update/`; PDS18 `/var/lib/fleet-update/` (root, 0755) with `stage/` (0700). `S/update-state.json` (PDS18: `S/pds18-state.json`, 0644, with keys `coordinator` and `executor`, one `last` each) holds `{refused: {"<ver>": "<reason>"}, last: {version, state, error, at}}`, written durably (COREQ-R22). `S/update.lock` is `flock`ed for the whole run.
*   The running version is read from `R/current/release.json`, never from the link name.
*   Prune at start: leftover `stage/` and `.tmp` entries; every `R/<ver>/` that is neither `current` nor `previous`, nor in use by a running worker (`<data>/active-releases/<ver>.lock`); every `R/fleet-<sha12>-<os>-<arch>/` of the layout before self-update that neither link names ([host cleanup, section 9](fleet-host-cleanup.md#9-retention-releases-and-session-directories)). When the `active-releases` folder is missing (a new host has it from its first worker on) or cannot be read, nothing under `R` is deleted, the update itself goes on, and the log gives the reason once (`R/prune-held` keeps it). Also, on PDS18 prune refused and superseded pending release dumps. Keep the two newest completed pre-deploy restore points in `/backup/fleet/pre-deploy/`; while the newest has no passed restore check, the second one is the newest verified archive. A pending release keeps its dump outside those two slots until it becomes healthy. If both release health markers are unavailable, retain any unclassified legacy dump outside the two slots until its own release is confirmed healthy or two newer completed restore points exist. A pre-deploy dump is taken before the install, and its restore check runs after the release is healthy (`fleet-update prove-pre-deploy-backup`, unit `fleet-pre-deploy-restore`), so the release waits for the dump only. Until the check passes, the dump does not count as verified. A failed or interrupted check opens the Problem `problem:backup-run:pre-deploy-restore` and is not repeated. A check without a result 90 minutes after the install opens the same Problem, whatever stopped it: each `pds18` pass looks for one, outside the unit that does the check. Retention keeps an archive until its check has a result or was reported missing. The reason is in `journalctl -u fleet-pre-deploy-restore`. Confirm that a verified archive under 24 hours old exists (or run `systemctl start fleet-postgres-backup`, which starts its proof, too), then close the Problem; the next passed check of a pre-deploy archive also closes it.
*   **Migration release between 02:30 and about 02:50 UTC:** the nightly dump of the day before is then over 24 hours old, and the new one is being written or proved (the dump takes 5 minutes, its restore proof 10 to 15 and starts right after it). Unless a verified pre-deploy archive under 24 hours old exists, no archive meets the rule, and the release takes its own full dump before the install. That dump, and the old rows if the migration saves any, protect the data; the previous verified nightly archive stays until the new one is proved.

#### 3.2 One run

1.  Take `update.lock`; if held, exit 0. Prune.
2.  Read the inputs.
    *   Executor mode: `<data dir>/update/update.json` `{target, autoUpdate, running, pollOk, pollError, restartTarget?, at}`, written by the executor from its last poll answer. Missing file: exit (the executor has not polled yet).
    *   `pds18` mode: `version` and `autoUpdate` from `GET 127.0.0.1:9470/api/health` (the coordinator reports `autoUpdate` of its machine's host record). Coordinator not answering: treat as `"on"`, so an update can repair it. Candidate from `https://github.com/taskqorg/fleet/releases/latest/download/latest.json`.
3.  `autoUpdate` is `"off"` or a future time: record `held`, exit. On PDS18 the hold applies to the executor part only: the coordinator side (coordinator, gateway, access guard, UI) serves every host, so a hold on PDS18's work host never freezes it (2026-11-26: a hold set to let pds18-native's executor take work kept a coordinator fix from the hosts that needed it). `FLEET_RELEASE_PAUSE` stops new releases for everything.
4.  Candidate: executor mode `target`; `pds18` mode `latest.json.version` for the coordinator side and the PDS18 executor's own offered `target` for its executor. The coordinator offers each executor a target only when the release changes its host part, paced by urgency ([host updates section 7](fleet-host-updates.md#7-release-pacing)). Stop when not newer than the running version (COREQ-R14), refused in state, or not matching the strict version regex of section 1 (stricter than COREQ-R12 step 2).
5.  Download the tarball for this `<os>-<arch>`, `SHA256SUMS` and `SHA256SUMS.sig` from `https://github.com/taskqorg/fleet/releases/download/v<ver>/` into the stage (`S/stage/` on PDS18; `R/<ver>.tmp/` elsewhere). Streamed to disk; no size cap beyond the checksum.
6.  Verify: the Ed25519 signature of `SHA256SUMS` against the compiled-in key, then the tarball's SHA-256 against its line (COREQ-R11, with a key instead of a certificate identity). `release.json` of the unpacked tree must name the candidate version.
7.  Unpack in the stage, run `selftest` of each binary this host runs (COREQ-R25).
8.  In `pds18` mode, skip the pre-deploy dump when every staged migration ID already appears in `schema_migration`. Before a pending migration, log and use the newest full nightly or pre-deploy archive whose snapshot is at most 24 hours old and has a matching restore proof. A retry can use its own pending archive. Pending archives from other releases may be pruned on supersession. The updater asks the staged binary for the verdict on each migration ID (`fleet-coordinator migrations`): `reuse-safe` when the migration loses nothing without a fresh dump, under the [rule CI applies in the pull request](../../go/coordinator/migrations/README.md#existing-data). A migration without that word, a release that gives no answer and a failed comparison all require a fresh dump. The historical pinned-execution index qualifies only with the expected column types and no earlier pending migration. Its execution checks those types in a fresh snapshot after taking the index build lock and resolves its expressions within the PostgreSQL catalog. Run `pg_dump` as `postgres` with LZ4 compression, nice 19, idle I/O priority and a one-second wait per initial table lock. The full pre-deploy archive is published as `/backup/fleet/pre-deploy/fleet-pre-<ver>.dump`. It counts as verified only with a matching `.verified` mark, which a passed isolated restore writes: use one without that mark for a manual restore only when no verified archive fits. Legacy archives with `-without-event.dump` are ineligible for reuse.
9.  Install: `pds18` mode copies the staged tree to `/home/fleet/releases/<ver>/`, owned by root and readable by `fleet`, every write through Go's `os.Root` so a symlink the `fleet` user plants cannot lead root out of that directory; executor mode renames `.tmp` to `R/<ver>/`. Write `previous` = old `current`, then `current` = `<ver>`. Running binaries are never written in place (COREQ-R13).
10. Restart (3.3), then health (3.4).
11. Write `last` in state.

For the pending `20261230T1411Z_drop_trigger_task_project` migration, check before staging the install and again after drain, immediately before switching `current`. The existing `current` link must name the same release as its manifest, and that release must be in the candidate archive’s authenticated `checkedWith`. Require a root-owned exact-pair proof at `/var/lib/fleet-update/trigger-drop-proof.json` identifying the candidate and rollback versions, commits and coordinator SHA-256 values. Its evidence reference and SHA-256 identify an independent retained report of normal Schedule, dispatch and both stall reads on the exact rollback coordinator before and after the candidate migration. The operator verifies that report before issuing the receipt.

The pending DROP uses only the protected qualification slot `/backup/fleet/pre-deploy/guarded-trigger-drop/fleet.dump`, outside ordinary rotation. The root exact-pair receipt also records the source PostgreSQL system identifier and data-directory device and inode, the archive device, inode, byte length, inode change time, snapshot time and SHA-256, and the retained source and successful isolated restore evidence. The existing PDS18 root operator uses the installed signed `fleet-update prepare-trigger-drop-backup` before approving the guarded release. This command takes the shared PostgreSQL backup lock, requires the existing private root-owned pre-deploy directory and refuses to overwrite an existing slot. It exports one read-only snapshot from the fixed local primary and runs a full dump that imports that snapshot over the same explicit peer endpoint. The usual private restore must consume those exact bytes. After it passes, the root-owned slot holds the matching marker and typed `qualification.json`, which joins source, capture UTC, archive SHA-256 and restore result. The independent operator matches that qualification and its `guarded-trigger-drop-backup` audit record with the reviewed release pair before writing the separate exact-pair proof. A failed or interrupted capture or restore cannot issue that proof. Inspect a partial slot before any authorized cleanup.

The updater hashes the archive during preparation and checks the same protected file, typed receipt, marker and current local peer source before switching. The capture and source probes fence their PostgreSQL listener with the kernel peer check used by the migration. The 24-hour window begins at the PostgreSQL export statement’s UTC timestamp. Staging mtime has no effect on that deadline. The durable switch receipt seals the exact-pair proof including the qualified backup across interruption and restart. The same identity must still be present and no older than 24 hours at first-start approval. No other archive can replace the chosen one within that attempt. Nightly and ordinary pre-deploy archives retain their existing eligibility and rotation.

Missing exact-pair proof, unknown migration comparison for an archive carrying the guarded drop, missing compatibility evidence or missing recent restore proof leaves the update in error with the current release still active. The guarded switch uses the rollback target returned by the check to set `previous`. If `current` changed since the check, the updater leaves both links alone and does not restart. Linux manual rollback and legacy installs take the same releases-directory lock before reading or changing either link. A busy manual operation can be retried after the installer exits. Direct legacy recovery requires stopping the update timer and confirming that no updater is running. The next updater pass can install after the proof becomes available. A fresh dump without a matching restore proof does not qualify. For a marked archive, a later failure in the staged migration list still permits the ordinary full-dump fallback once the ledger has established that this DROP is already applied. The local coordinator install path identifies the opened release directory, then requires the exact applied ID via the existing local `fleet` peer login. Its ledger read uses the PDS18 Unix socket and an explicit client environment. A pending or indeterminate DROP leaves the local installer stopped before switching `current`.

The coordinator also fences the first execution of that exact pending migration inside its PostgreSQL migration transaction. After the ledger recheck, the actual PostgreSQL Unix peer must match the fixed PDS18 backup and ledger listener. The same migration transaction must identify database `fleet` and role `fleet`. After taking the migration's table lock, the coordinator requests a single, short-lived approval from the running root updater over an abstract Linux Unix socket. The updater opens this endpoint only across a guarded restart and health probe. It checks the kernel peer and the `fleet.service` main PID, pins the running coordinator to the installed binary and its verified SHA-256, and revalidates the actual checked rollback, unchanged qualified backup and current source before replying. The coordinator sends the backend PID from the connection inside the migration transaction. The root updater checks that backend’s kernel working-directory stamp against the qualified source before replying. The coordinator rechecks the live listener against its own connection and checks expiry immediately before the migration SQL. The versioned request rejects mixed updater and coordinator protocols while the migration is pending. The reply contains only its expiry. It carries no credentials, paths or proof contents and leaves no permit for another start. If the updater dies before approval, the proof is withdrawn, verification fails, or no timely approval arrives, a systemd restart cannot apply the pending drop. PostgreSQL records successful application in the same transaction as the SQL. A later restart skips the approval once that ledger entry exists.

The release compatibility fixture uses a private Unix socket and a same-UID PostgreSQL process from the host's trusted package, checked on the connected peer. The installed `fleet` service account cannot select this fixture path. An environment variable, address text or unverified proxy cannot qualify as that fixture. Land and verify this gate in a guard-only release before shipping any archive carrying the drop. Verify both sides belong to the installed guard protocol before relying on the first-start recovery path.

For a manual PDS18 coordinator rollback, read the release named by `previous` under the same lock. The standard system Python reads its release manifest without running either release's updater. A guarded target additionally requires the installed root-owned verifier to confirm the exact applied migration ID through the local `fleet` peer login. A missing or unreadable ledger, a pending DROP or an unavailable verifier leaves both links and services as they are. Run the verifier as `fleet` even when the operator is root. A direct `ln` or older recovery script cannot enforce the check. Use those only for a positively identified unguarded target after the updater is stopped.

**Initial rollout.** Qualify and roll out a native release that contains the guard and does not contain the trigger column drop. Wait for the coordinator release to be healthy and verify that the updater at the existing timer's `ExecStart` path, `/opt/fleet/update/fleet-update`, matches the updater binary from that signed Linux release. Coordinator health alone does not show that the updater copy succeeded. Record the guard release and updater digest before admitting the separately approved migration. If the digest cannot be confirmed, keep the migration pending.

**Installed updater evidence.** A successful run of the existing root PDS18 updater unit can add `update.self_digest` to its `update.pds18` trace. Under the update lock it checks the effective unit, invocation and PID, and verifies that the protected regular executable and the running image are the same unchanged file before and after hashing. Only `current` carries `fleet.update.self_sha256`. A successful replacement reports `replaced`. An inconclusive check reports `unknown` or leaves the observation absent. The check does not gate the update.

Use a direct `telemetry_trace` read with existing full system access. The coordinator may report `fleet.update.self_source=pds18-root-spool` on the verified digest child only. It matches the complete, unique `fleet-update` span set in the retained root batch to its persisted rows, including the original timestamps, nanosecond durations, version, parents and attributes. This includes exactly one matching zero-drop reading in the batch's separate loss trace. Other services' spans, including the coordinator health replies, remain visible under the usual trace rules and cannot supply updater evidence. A span ID collision, a spoofed evidence attribute, a hidden or truncated trace, or missing, changed or unreadable proof leaves the observation unverified. Use a fresh `current` observation after normal update and independently compare its digest with the updater member of the verified signed Linux archive for the reported version. Retain that comparison separately from the trace.

A complete, fully visible direct trace containing a PDS18 updater root or digest child can return `updaterEvidenceReason` when verification fails. The reason identifies an observed stop in the evidence chain.

| Reason | What the coordinator observed |
|---|---|
| `no_intake_source` | The first updater row has no source or recorded intake diagnosis. The prior intake outcome is unknown. |
| `intake_untrusted_file` | Protected intake observed a failed file or directory trust check and used ordinary intake. |
| `intake_protected_read_failed` | Protected intake could not read and verify the file and used ordinary intake. The underlying cause is unknown. |
| `intake_batch_shape`, `intake_batch_time`, `intake_batch_loss` | Protected intake read the file but rejected its encoding or structure, time, or independent loss reading, respectively. |
| `protected_reread_failed`, `protected_identity` | The bound batch could not be reread through the protected path, or the source or its identity could not be confirmed. |
| `batch_shape`, `batch_time`, `batch_loss` | The bound batch failed decoding or structural checks, time checks, or the independent loss reading check, respectively. |
| `producer_row_mismatch`, `producer_row_time` | The persisted producer rows failed reconciliation, or a matched row's time differed or was unreadable. |
| `independent_loss_unverified` | The separate stored loss trace could not establish one matching zero-drop row. |

Intake records an observed failure in the existing private source attribute in place of a binding. The first stored batch for a filename wins, including across coordinator restart while the existing deduplication key is retained. A later attempt cannot retroactively supply a source or diagnosis for those rows. The trace returns only a reason code for a failed check. Hidden, truncated, indirect, scoped, Hub and unauthorized reads receive no code. Ordinary span reads and filters also keep the internal source and intake diagnosis private.

Failure classes:

| Failure | Result |
|---|---|
| Network, HTTP, disk, `pg_dump` | `state: error`, nothing refused, next run retries |
| Restore check of a pre-deploy dump | The release stays, the dump stays unverified, a critical Problem opens |
| Digest mismatch against `SHA256SUMS`, signature does not verify | `refused`, reason `checksum` / `provenance` |
| Selftest exits non-zero | `refused`, reason `selftest` |
| Three unhealthy starts | rollback, `refused`, reason `unhealthy` |

A truncated download fails the digest; to keep it transient, a digest mismatch is retried once with a fresh download in the same run before it refuses.

#### 3.3 Restarts

After verifying and preparing a native release, `fleet-update` requests a drain from the running coordinator or executor over a private local socket. The service acknowledges the fence, then has up to 30 seconds to report quiescence. The updater keeps the fence through activation or the restart request. Losing the updater connection releases the fence.

The coordinator stops placing queued agent work and claiming pipeline work. Already placed work keeps using the HTTP API and delivering its results. It waits for occupied host slots and active HTTP handlers and Telegram callback work. The coordinator updater can proceed after the grace period or when its drain socket is absent. The regular shutdown continues to release held polls and SSE clients and drain HTTP. On PDS18, the Access origin guard restarts after the coordinator has stopped and restarted; the gateway follows a healthy release by handoff.

During executor startup reconcile, an independent goroutine sends the authenticated store-report route every 30 seconds until the ordinary loop starts. The report uses a signed S3 bucket HEAD against loopback and counts only a 2xx response as reachable. The coordinator ships first. An older coordinator answers 404 and the executor stops the startup reporter without error. Each reconcile logs one line with total duration, launch count, open-command count and cleanup duration, including when reconcile fails.

The executor leaves new work commands pending at the coordinator. It keeps processing active turns, stop and steer, artifact verification and copy, and teardown. A unit restart or a rollback stops the service, so its drain is held by open journal commands, launch records, undelivered non-telemetry outbox rows and required artifact transfers. An outbox row that the coordinator answered with a server error (5xx other than 503) or that timed out does not hold it, nor do the later rows of the same run: they are durable and the next executor sends them. A row that waits because the coordinator as a whole is away (unreachable, 429, 503 or an edge answer) still holds it. In-place activation does not stop a run: each run lives in a detached worker, and the next poller reattaches every launch whose worker holds its lock. So a running turn does not hold the activation drain. It is held only by what the replacement would lose: an open command that has no launch yet (still preparing), a launch whose command is missing or whose worker is gone (the process loop reaps or finishes it first), and a required artifact transfer. Outbox rows are durable and the next poller delivers them. A busy host therefore installs an executor release at the updater's next run, without waiting for its runs to end. The poller resolves its own binary once at start, so it still knows its release after `current` moves (on macOS the service path is the `current` symlink). If the poller does not replace itself within the updater's short wait, `current` already names the candidate while the old poller runs: the result is `pending`, the old poller keeps starting workers from its own release, and the next updater run takes the activation lease again. A worker records its process ID so that the replaced poller, still its parent, reaps it. An unhealthy release that was activated on a busy host rolls back only when the host is quiescent, because rollback restarts the unit; until then the previous poller image is gone and the host runs the candidate. Automatic executor activation, unit restart and rollback each require their drain to be quiescent. At grace expiry the updater reports the candidate as pending, releases its local fence and retries on a later run. A missing listener or failed handshake leaves the automatic restart deferred with an error, except right after an in-place replacement (below). Manual recovery remains available for an executor that cannot serve the drain.

During the drain, the executor reaps launches with a missing or terminal command once the worker lock is clear, at least one owned process identity is recorded, and the recorded processes and groups are gone. Live workers, surviving processes and unresolved ownership keep their launch fences. A launch without process identities still needs the existing explicit stop to release its launch-window fence.

On Linux and WSL, the executor reads process state directly from procfs for cleanup and reaping. A process that exited during the scan can disappear from the snapshot. An unreadable process record leaves the scan unconfirmed. The pending update reason includes the first observed blocker, such as a command, launch, required transfer or outbox delivery. If a readiness check cannot complete, the reason says the drain could not be verified.

On macOS, process identity uses `kern.proc.pid` start time, including for PIDs now owned by another user. This preserves the journal's seconds and microseconds format. Signals still require the kernel's PID-version check. If the same abandoned launch holds three consecutive update attempts through the full grace period, the executor reports a host Problem with the launch and the recorded PIDs still unresolved. A successful drain or removal of the launch clears the Problem.

The executor replaces itself in place only while its local drain is sealed. If the in-place replacement does not qualify, the unit restart fallback takes a fresh drain from the current process before requesting a restart. A refused connection at that point means that the poller has replaced itself and is still in its startup reconcile, before it listens: the updater then requests no restart and checks the new release for the normal health window. A release that stays unhealthy counts as one unhealthy start. Rollback takes its own drain before changing `current`. These rules take effect as hosts pick up the new updater and executor.

A worker delivering its own executor release persists its verified artifacts/checkpoint and queues an idempotent ordinary same-session continuation using `message_send` (not `steer`), then finishes the native turn without reporting a completed business result. The canonical session task link follows the retained queue into the next typed execution. Pending linked continuation suppresses idle acceptance before promotion; its unclaimed start waits during drain. After restart the same-native continuation verifies landing/live behavior and reports the actual result. This handoff creates no new task outcome, acceptance or technical owner question.

*   **Gateway handoff** (`pds18`, `go/update/gateway_handoff.go`): accepted gateway calls finish on the old process while a ready one takes new calls. The gateway is not restarted with the coordinator: once `releases/current` is healthy, each updater run takes the next step and waits for no accepted call, so a coordinator retry or rollback is never held by it. The updater installs, from `releases/current/deploy/infrastructure/`, the unit `fleet-gateway-next.service` and the drop-in `fleet-gateway.service.d/50-handoff.conf` into `fleet`'s user units, starts the next unit (`Type=notify`, same socket, so it returns once the candidate serves) and queues `restart --no-block fleet-gateway`. A later run stops the next unit once the primary runs the release with no job. A candidate that does not become ready leaves the running gateway untouched; the updater reports the error and tries again on the next run. The release is not rolled back for it. A gateway that stops while another answers `/healthz` on the address finishes its accepted calls, staging uploads included, for up to 10 minutes (`handoff_drain_timeout_ms`; `TimeoutStopSec=630`); without one it drains 35 s as before. A release without the next unit is restarted in place. Both processes share `state_dir`: a resumable upload is locked by file, so one commit is posted once. During a handoff the in-memory limits (calls in flight, SQL reads) apply to each process.
*   `pds18` mode, coordinator side: `systemctl --user -M fleet@ restart fleet`, then `systemctl --user -M fleet@ restart fleet-access-guard` (the gateway follows by the handoff above, after health) (root drives the `fleet` user manager; needs linger for `fleet`, systemd 248+). After the coordinator side is healthy, the same run installs the same version into `/opt/fleet-agent/releases` and runs `systemctl --user -M fleet-agent@ restart fleet-executor`. That unit is the shared Linux unit plus the drop-in `deploy/infrastructure/fleet-executor-pds18.conf` (`ExecStart=/opt/fleet-agent/releases/current/fleet-executor`). Its `update.json` is at `/home/fleet-agent/data/executor-pds18/update/update.json` (that executor's `FLEET_DATA_DIR`); executor health on PDS18 reads it. The PDS18 executor follows in the same run, not a later one.
*   Executor mode: Linux/WSL `systemctl --user restart fleet-executor`; macOS `launchctl kickstart -k gui/<uid>/com.ufobe.fleet-executor`.
*   Mac executor agent file: an update never applies a changed `fleet-executor.plist`, since a restart or an in-place replacement keeps the job launchd already loaded. After such a release, run `~/releases/current/deploy/install-release.sh --agent` by hand: it writes the file from the current release (`FLEET_HOME` replaced) and reloads the job under the executor's update drain (`fleet-update idle`), so it refuses while a launch exists and none starts during the reload. That refusal is an expected wait: it is printed, the command exits 1, and no error event goes to Bugsink. `idle` is not an update attempt and writes no update state. A blocker that stays and also holds the timed runs' drain, such as a queued required transfer, shows there as `pending` and later as `version-behind`.
*   After a healthy `pds18` install, the run copies the verified `fleet-update` from its root-owned stage (never from `/home/fleet`) to `/opt/fleet/update/fleet-update` (root-owned, temp file then rename): the root unit runs that path, so root never executes a file `fleet` can write.

#### 3.4 Health and rollback

One run does all three starts (COREQ-R16 counts starts; Fleet has no launcher, so `fleet-update` counts them).

*   **Coordinator side**: the 30 s readiness window starts after the restart command returns or when probing a switched release after an interrupted run. Each check requires coordinator `GET 127.0.0.1:9470/api/health` 200 with `database: ok` and `version` = candidate, then gateway `GET 127.0.0.1:8742/healthz` 200, then Access origin guard `GET 127.0.0.1:9471/verify` 403 with no Access assertion. The updater accepts a successful check or stops at the first unsuccessful check it observes at or after the window ends.
*   **Coordinator failure evidence**: the updater writes `coordinator.firstCoordinatorFailure` to its existing PDS18 state when a restart command fails or a readiness window ends unsuccessfully. Readiness records the first failing stage of the final check in that window. Keep the first failure for that candidate across retries and rollback, replacing it only when another candidate has a decisive failure. Record the candidate release, attempt start and failure observation in UTC milliseconds, stage and fixed outcome, with a numeric HTTP status for an unexpected response. Stages are coordinator restart, the combined gateway and origin guard restart, coordinator health, gateway health and origin guard verification. A request with no usable response is unavailable. An unexpected HTTP status gives HTTP failure even when the body is unreadable. Coordinator health 503 with a recognized version and `database: unreachable` identifies a database mismatch. For HTTP 200, matching decoded database and version fields qualify under the existing predicate. A failed HTTP 200 with unreadable or incomplete health fields is unknown. Complete failing fields distinguish a database mismatch from a version mismatch. Missing evidence leaves the stage and cause unknown. Command output, response bodies, headers, URLs and error text are excluded. Evidence writes are best effort and do not affect the restart, readiness or rollback decision.
*   **Executor**: within 30 s, the unit is active and the executor's `update.json` shows `running` = candidate with `pollOk: true` (written after its first poll answered 200). The executor sets `pollError` instead when a poll fails: `network` (connection error, timeout, 3xx from the Access edge) or `http-<status>` for 5xx. Those two do not count as an unhealthy start: the run leaves the new version current, records `state: pending`, and the next run checks again. Unit not active, or a 401/403/4xx answer to the new executor, counts.
*   **Healthy**: write `R/<ver>/healthy` (on PDS18 root writes it into `/home/fleet/releases/<ver>/`, readable by `fleet`).
*   **Unhealthy**: increment `starts`, restart. At the third, `current` back to `previous`, restart, refuse the version. No `previous`: keep `current`, `state: failed`. systemd `Restart=on-failure` restarts inside one start window do not count separately.
*   Migrations run when the coordinator starts. A rollback runs the previous coordinator on the migrated database; the migration check step of the release `build` job proves that works. The dump is for manual recovery only.

#### 3.5 Units

*   PDS18: `deploy/infrastructure/fleet-update.service` (root, `Type=oneshot`, `ExecStart=/opt/fleet/update/fleet-update pds18`) and `fleet-update.timer` (`OnBootSec=2min`, `OnUnitActiveSec=1min`, `AccuracySec=1s`).
*   Linux/WSL executor: `deploy/hosts/linux/fleet-update.service` and `.timer`, user units, `OnUnitActiveSec=5min` (the `fleet-update.path` trigger does the fast pickup), `ExecStart=%h/releases/current/fleet-update executor`.
*   Mac: `deploy/hosts/macos/fleet-update.plist`, `StartInterval` 300, `RunAtLoad`, log `~/Library/Logs/fleet-update.log`.

### 4. Coordinator and executor changes

*   **Host field `autoUpdate`**: validated and recorded by `hosts_update` like `intake`.
All poll changes are additive: an N-1 executor ignores new answer fields and the coordinator accepts bodies without the new fields (expand, then contract).

*   **Poll body** (`contracts/host-protocol.schema.json` `PollRequest`): optional `version` and `update` (`last` of the host's `update-state.json`).
*   **Poll answer** (`PollReply`): `target` (`healthyTarget`) and `autoUpdate` of the polling host.
*   **`healthyTarget`**: the coordinator's own `version` when `healthy` exists in its release directory (next to its executable), else the version of `releases/previous` when that has `healthy`, else null (no update offered). Read per request; two `stat` calls.
*   **`/api/health`** adds `version` and `autoUpdate` of the coordinator machine's host (`hostId` of `pds18-state.json`; `"on"` before the first run); both are not secret.
*   **`poll`** writes `version` and `update` into the observation it already rebuilds, so one writer owns the row. After `hostProblems`, it appends `{kind: "version-behind"}` when the host's version is older than `previous` of the coordinator's `release.json`. `EdgeProblemKind` becomes `ProblemKind` with both values.
*   **Needs-you**: extract `openCauseQuestion(q, cause string, addressedTo, projectID any, text string) error` in `dispatch.go` from its lines that call `askQuestion` and then set `cause` and `addressed_to`; dispatch and `poll` both use it. `poll` opens a question when `update.state` is `refused` or `failed` and no question with cause `update:<hostId>:<version>` is open or answered (one lookup by cause, so repeated polls add nothing). Kind `operator_decision`, options `["ok"]`, addressed to the host's holder, text `"<hostId>: update to <version> <rolled back|refused> (<reason>)."`. A poll with `state: ok` withdraws open `update:<hostId>:*` questions (`state='withdrawn', cause=NULL`). Dispatch's held-cause filter does not match `update:`, so dispatch never withdraws them.
*   **PDS18 row**: the coordinator's `FLEET_HOST_ID` names its default work host, not its machine, so the machine's host is `hostId` of `/var/lib/fleet-update/pds18-state.json`, which `fleet-update` copies from the PDS18 executor's `update.json` (the executor writes its `hostId` there). For that host the coordinator reads `/var/lib/fleet-update/pds18-state.json` and merges it with the polled `update`: the worse state wins (`failed` > `refused` > `error` > `pending` > `held` > `ok`), and `update.parts` lists coordinator and executor results.
*   **Host diagnosis** joins the locally written coordinator failure to the authenticated PDS18 host report when saving it. The existing diagnosis reads and grants expose the joined record. Executor reports cannot supply coordinator failure evidence.
*   **`hosts_list`** adds `version`, `autoUpdate`, `update` `{version, state, error, at}`.
*   **Executor**: writes `<data dir>/update/update.json` `{hostId, target, autoUpdate, running, pollOk, pollError, restartTarget?, at}` only when a value changes (durably, temp file then rename); sends `version` and `update` in polls.

### 5. Config defaults and env

| Value | Release default |
|---|---|
| `FLEET_HOST_ID` | none: the one required line |
| `FLEET_COORDINATOR_URL` | `https://fleet.ufobe.com` |
| `FLEET_DATA_DIR` | Linux `~/.local/state/fleet/executor`, macOS `~/Library/Application Support/Fleet/executor` |
| `FLEET_HOST_SECRET_FILE` | `~/.config/fleet/host-secret` |
| `FLEET_STORE_ENDPOINT_HOSTS` | the three store tunnel hosts, in shipped `config/executor-defaults.json` |
| macOS `PATH` | set in the shipped plist's `EnvironmentVariables` (`/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin`) |
| `FLEET_CODEX_BIN` | `codex` on `PATH` |
| `FLEET_BUGSINK_DSN` | the `fleet-executor` Bugsink DSN, `bugsinkDsn` in `config/executor-defaults.json`; set but empty turns error tracking off ([error tracking](fleet-error-tracking.md#3-server-errors)) |

Env values override defaults; section 5 applies to the executor only (the coordinator keeps its env). The units read `~/.config/fleet/executor.env` only if it exists (`EnvironmentFile=-`; plist `[ -f … ] && .`). PDS18's coordinator env files keep their secret lines; updates never touch env files.

### First install

Once per host: unpack a tarball with its `deploy/install-release.sh` (unpacks into `releases/<ver>/`, selftests every binary, links `current`), write the host secret with `scripts/host-secret.sh` at the default path, write `executor.env` with `FLEET_HOST_ID`, install the executor and `fleet-update` units from `deploy/`. Linux and WSL: `loginctl enable-linger <user>`; WSL also `systemd=true` in `/etc/wsl.conf`. PDS18: also copy `fleet-update` to `/opt/fleet/update/`, enable linger for `fleet` and `fleet-agent`, create `/var/lib/fleet-update`.

The three current hosts do this once: their env files are reduced to `FLEET_HOST_ID`, their data directories move to the default path with the executor stopped, and old `fleet-<sha12>-…` release directories are deleted (since 2026-11-25 the prune does this).

### Deviations from CoreQ

*   `current`/`previous` are symlinks, not version files: existing units use `releases/current/<binary>`.
*   OS names `linux`, `darwin` (Go's), not `macos`.
*   No 64 MiB cap: the tarball holds the web app; checksum and provenance bound it.
*   No launcher: `fleet-update` counts starts and rolls back.
*   An Ed25519 signature of `SHA256SUMS` checked with Go's `crypto/ed25519`, not `gh attestation verify` ([Decision: release signature](#decision-release-signature)).

## Alternatives Considered

### Alternative A: Coordinator pushes updates

*   **Pros**: one decision point.
*   **Cons**: a broken coordinator cannot fix itself; it would drive installs on hosts it does not own.
*   **Reason for Rejection**: Rejected by author (brief, out of scope): pull keeps each host's authority with its holder.

### Alternative B: Link CoreQ's Rust crate

*   **Pros**: no reimplementation.
*   **Cons**: Rust toolchain and FFI in an all-Go repository.
*   **Reason for Rejection**: Rejected by author (brief): copy the contract, not the crate.

### Alternative C: Executors read `latest.json`

*   **Pros**: no coordinator involvement.
*   **Cons**: an executor can run ahead of its coordinator.
*   **Reason for Rejection**: Rejected by author (brief): executors install the coordinator's healthy version.

### Alternative D: `gh attestation verify`, as CoreQ

*   **Pros**: proven in CoreQ; no new Go dependency.
*   **Cons**: every host needs `gh` installed and authenticated.
*   **Reason for Rejection**: Rejected by author (brief).

### Alternative G: sigstore-go in `fleet-update`

*   **Pros**: keyless; checks the GitHub provenance itself, with the transparency log.
*   **Cons**: measured 2026-11-11 (sigstore-go v1.4.0): `go.sum` grows from 38 to 206 modules, a minimal verifier binary from 8.3 MB to 26.9 MB (static, darwin/arm64); every update needs the Sigstore TUF service.
*   **Reason for Rejection**: stack rule "standard library first" ([decision](#decision-release-signature)).

### Alternative E: Separate `/api/hosts/update` route

*   **Pros**: updater independent of the executor.
*   **Cons**: a second host-to-coordinator path and a second writer of the observation row, and the updater needs the host secret.
*   **Reason for Rejection**: the poll already carries host identity; the executor relays.

### Alternative F: Long-running updater (CoreQ launcher)

*   **Pros**: counts real service starts.
*   **Cons**: a process that must replace itself; CoreQ needs re-exec and launcher replacement rules.
*   **Reason for Rejection**: a one-shot run under a timer picks up the new updater from `current`.

--------------------------------------------------------------------------------

## Non-Functional Requirements

*   **Security.** Only a release signed in `release.yml` on a `v*` tag of `taskqorg/fleet` runs; the public key and repository are compiled in and checked before any release file runs. Root on PDS18 stages, verifies and selftests only in `/var/lib/fleet-update` and runs only `/opt/fleet/update/fleet-update`; it never executes a file in `/home/fleet`.
*   **Rollout.** Executors follow within one timer period after the coordinator is healthy.
*   **Rollback.** Automatic after three unhealthy starts; `install-release.sh --rollback` stays as the recovery path when `fleet-update` itself is broken.
*   **Observability (R5).** One log line per step (journal or `fleet-update.log`); results in `hosts_list`; failures as needs-you questions.

## Risks

*   **GitHub down**: transient; runs retry.
*   **Release key leaked**: rotate (see the decision); until then a forged release could install. The key is readable only by `v*` tag jobs of environment `release`.
*   **Disk full**: `pg_dump` or unpack fails as `error`; dumps and releases are pruned to `current` and `previous`.
*   **Coordinator down while an executor updates**: the start does not count; no refusal.
*   **Host clock skew**: only affects when a hold ends.
*   **Migration that breaks the previous coordinator**: stopped by the migration check in `build` before publish.
*   **`fleet-update` itself broken in a release**: its selftest stops it before install; if it passes selftest but fails later, the previous `fleet-update` stays in `/opt/fleet/update` on PDS18; elsewhere the holder runs `install-release.sh --rollback`.

--------------------------------------------------------------------------------

### Additional Resources

*   [CoreQ](https://github.com/taskqorg/coreq/blob/main/coreq.md); [deploy runbook](../../deploy/README.md); [executor delivery](fleet-executor-delivery.md); [people access](fleet-people-access.md).

### Future Improvements

*   Stage 2: operator UI "update now" and "roll back" per host through shared operations (R2); release notes view.

--------------------------------------------------------------------------------

## Detailed Implementation Plan

### Target Files to Create/Modify

Six phases, one pull request each; every phase builds and passes `go test ./...` and CI on its own. Phase order keeps the protocol additive: coordinators learn new fields before executors send them, and `ci.yml` stops packing only when `release.yml` exists.

#### Phase 1: versions and selftest

1.  `deploy/build-release.sh` (Modify): arguments `<commit> <out> <version> <previous> [targets]`; `-X main.version=<version>`; build `update` once it exists (phase 4; until then three binaries); ship `deploy/` (units, `install-release.sh`, `status.sh`); `release.json` `{version, previous, commit, target, builtAt}`; file `fleet-<version>-<os>-<arch>.tgz`.
2.  `go/coordinator/main.go` (Modify): `var version = "dev"`; `selftest` checked before the first `need(...)`.
3.  `go/executor/main.go` (Modify): `var version`; `selftest` in the `subcommands` map.
4.  `go/gateway/main.go` (Modify): selftest output unchanged; version now set by the release build.
5.  `go/coordinator/health.go` (Modify): `version`, `autoUpdate` of the coordinator's host.
6.  `deploy/install-release.sh` (Modify): version from `release.json`, unpack into `releases/<version>/`, selftest every binary present (`fleet-coordinator`, `fleet-gateway`, `fleet-executor`, `fleet-update`), check against `SHA256SUMS`; old names not accepted.
*   Tests: `health` returns `version` and `autoUpdate`; each `selftest` exits 0 without env (run by `release.yml` job `build`).

#### Phase 2: protocol expand and coordinator

7.  `contracts/host-protocol.schema.json` (Modify): optional `PollRequest.version`, `PollRequest.update`; `PollReply.target`, `PollReply.autoUpdate`; `EdgeProblemKind` becomes `ProblemKind` with `version-behind`. Regenerate `go/contract/host_protocol_gen.go` (`go generate`).
8.  `go/coordinator/hosts.go` (Modify): `autoUpdate` validation and `setting-change` in `hostsUpdate`; `version`, `autoUpdate`, `update` in `hostsList`; PDS18 state merge for the coordinator machine's host.
9.  `go/coordinator/host_poll.go` (Modify): store `version`, `update`; `version-behind` after `hostProblems`; answer `target`, `autoUpdate`; needs-you open and withdraw.
10. `go/coordinator/dispatch.go` (Modify): extract `openCauseQuestion`; dispatch calls it.
11. `go/coordinator/health.go` (Modify): `healthyTarget`.
*   Tests (`go/coordinator/*_test.go` or `tests/go`): `autoUpdate` accepts `on`, `off`, a future and a past `Z` time, refuses `+02:00` and other strings with 400, writes one `setting-change`; `version-behind` absent at N and N-1, present at N-2; `healthyTarget` returns current with marker, previous with marker, null without; a `refused` poll opens one question, a repeat adds none, an `ok` withdraws it; dispatch does not withdraw `update:` causes; the merge picks the worse state.

#### Phase 3: executor

12. `go/executor/executor.go` (Modify): release defaults of section 5; `version` and `update` in the poll body; `update/update.json` written on change; read `target`, `autoUpdate`.
13. `go/executor/upload.go` (Modify): `FLEET_STORE_ENDPOINT_HOSTS` default from `config/executor-defaults.json` of the release.
14. `config/executor-defaults.json` (Create): `storeEndpointHosts`.

#### Phase 4: `fleet-update`

15. `go/update/main.go`, `update.go` (Create): subcommands, section 3; the updater takes the public key as a field, `main` passes the compiled-in one.
16. `go/update/logic_test.go` and `update_test.go` (Create): a release with another signature or digest, or an older one, is refused; three unhealthy starts restore the previous release; the dumps and releases still needed stay.
17. GitHub environment `release` (tags `v*`) with secret `FLEET_RELEASE_KEY`; the public key in `go/update/main.go`.

#### Phase 5: workflows and units

18. `.github/workflows/release.yml` (Create): jobs of section 1.
19. `.github/workflows/ci.yml` (Modify): delete the release pack, upload and their comment; add `update` to the cross-build loop.
20. `deploy/infrastructure/fleet-update.service`, `fleet-update.timer`, `fleet-executor-pds18.conf` (Create).
21. `deploy/hosts/linux/fleet-update.service`, `fleet-update.timer`, `deploy/hosts/macos/fleet-update.plist` (Create).
22. `deploy/hosts/linux/fleet-executor.service`, `deploy/hosts/macos/fleet-executor.plist` (Modify): optional env file; plist `PATH`.
*   Check: the fork dry run of the Verification Plan.

#### Phase 6: docs and the three hosts

23. `deploy/README.md` (Modify): release by tag, first install, check with `hosts_list`, manual rollback.
24. `docs/infrastructure-build.md`, `docs/executor-build.md`, `docs/designs/fleet-executor-delivery.md` (Modify): GitHub Releases with provenance; env defaults; link here.
25. `docs/designs/README.md` (Modify): add this design.
*   Then the one-time first install of PDS18, the Mac and WSL ([first install](#first-install)).

### Verification Plan

*   **Build**: `pnpm run build`; `cd go && go build ./...`.
*   **Unit tests**: `cd go && go vet ./... && go test ./...`.
*   **Release dry run**: replaced by the first real release (owner's call): tag on `main`, PDS18 and the other hosts update themselves; a rollback test with a deliberately broken selftest on a test tag.
*   **Live**: first tag on `main`; `hosts_list` shows PDS18 then every executor at the new version with `update.state: ok`.

--------------------------------------------------------------------------------

*Drafted with EGM*

## Managed agent CLIs

`config/harness-pins.json` names the Codex, Claude Code and Antigravity versions shipped with a Fleet release. It pins each supported target's official download URL and digest. Linux/amd64 serves native Linux and WSL, and Darwin/arm64 serves the Mac. Platform and account placement still apply. Custom ACP agents use their host account's executable.

Before draining or switching an executor, `fleet-update` verifies and installs the pinned payloads into a cache under its releases root. The running executor resolves managed binaries from its own release manifest and the verified payload's digest. Changing `current` therefore switches Fleet and the CLI versions together, including on rollback. A payload that fails integrity verification follows the existing update refusal and Needs you path. Host env files and account registries are unchanged.

Hosts report the expected and observed versions of the managed binaries. A missing or unreadable executable is shown as unknown. The version reported by a host is not evidence of account or model compatibility.

Roll out the updater support to every host before enabling the manifest. The executor continues to use the host's existing paths while `enabled` is false. Once enabled, it requires the pinned binaries for managed harnesses.

Pin updates follow the [host update procedure](fleet-host-updates.md): the daily workflow proposes the vendors' newest releases, qualifies them offline in CI and on every host through the Lab before merge, and merges them with no person; a host that cannot run a new CLI refuses the release. An older bundled catalogue can omit a server-advertised model, so catalogue absence does not establish incompatibility.
