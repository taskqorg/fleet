# deploy

Service files and scripts for running Fleet. Nothing here is applied automatically.

* `build-release.sh <commit> <out-dir> <version> <previous> [os/arch ...]`: one release tarball per target (`fleet-<version>-<os>-<arch>.tgz`) and `SHA256SUMS` from a clean `git archive`; run by `.github/workflows/release.yml` and for local trials (`linux/amd64` on Linux x86_64 only: it runs the pinned tools to make `host-payload.json`). Every tarball has the same layout: `fleet-coordinator`, `fleet-gateway`, `fleet-executor`, `fleet-update` (static Go binaries), `dist/app/`, `dist/public-limits/`, `config/`, `deploy/`, `scripts/lab/` (Lab script steps), `release.json` (`version`, `previous`, `commit`, `target`, `builtAt`, and from `RELEASE_PACING` the pacing fields `parts` and `executor`).
* `release-parts.sh <commit>`: the content digest of each release part (`executor`, `cliPins`, `toolPins`, `coordinator`, `web`) as JSON, in a checkout of the commit ([host updates section 7](../docs/designs/fleet-host-updates.md#7-release-pacing)).
* `release-pacing.sh <commit> <version> <previous> <immediate|normal>`: `parts` and `executor` (`changedIn`, `urgentIn`) for `release.json` and `latest.json`, from the parts and the previous release's `latest.json`.
* `release-urgency.sh <before commit> <after commit> [--protocol-only]`: prints `immediate <reason>` (label `release:now` or `security` on a merged pull request, or a host protocol schema change) or `normal`. Release dispatch uses `--protocol-only` to check the push's schema diff without reading labels again.
* `install-release.sh <tarball> | --rollback`: first install and manual recovery. Checks the tarball against `SHA256SUMS` next to it, selftests every binary, unpacks into `~/releases/<version>/`, points `~/releases/current` at it (the old one becomes `previous`; relative links) and restarts the Fleet services installed on this host.
* `status.sh`: sourced by both scripts. When stdout is a terminal they print [OSC 7501 program status](https://www.superlogical.com/rex/docs/build/program-status): `state=working` with `progress`, then `done` or `error`, app `fleet-deploy`, base64 `msg`.
* `infrastructure/`: PDS18 units following tight: the coordinator (`fleet.service`, `fleet.socket`), the gateway and its socket (`fleet-gateway-next.service` and `fleet-gateway-handoff.conf` are installed by `fleet-update` for the [gateway handoff](../docs/designs/fleet-self-update.md#33-restarts)), the Access origin guard (`fleet-access-guard.service` and `.socket`, which runs `fleet-gateway guard`), ClickHouse and Garage Quadlets, Postgres role setup (`fleet-postgres.sql`), backups, the root-owned `fleet-launch@.service` helper, and the Caddy and Cloudflare tunnel candidates. Files ending in `.candidate` are proposed, not installed.
  `fleet-update.service` and `.timer` run `fleet-update pds18` as root every 10 seconds (`AccuracySec=1s`); `fleet-executor-pds18.conf` points the PDS18 executor at its root-owned releases.
  The repository publisher's [PDS18 socket and service](infrastructure/README.md#fleet-publishing-identity) have a separate operator cutover.
* [`infrastructure/pds18-ci/`](infrastructure/pds18-ci/README.md): isolated trusted-main CI guest, out of use since 2026-12-29; provisioning, admission and rollback; separate from production Fleet services.
* `hosts/linux/`: the executor service, its sibling `fleetwork.slice` for per-run scopes, and `fleet-update` (service and timer) as systemd user units (PDS18 executor, WSL).
* `hosts/macos/`: launchd agents for the Mac (executor with `AbandonProcessGroup=true`, `fleet-update`, Garage, cloudflared). Existing Linux/WSL and Mac hosts need a one-time unit reload (`systemctl --user daemon-reload && systemctl --user restart fleet-executor`, or `launchctl bootout`/`bootstrap`) to pick up unit changes (`fleet-update` never rewrites static units).

Design: [data foundation](../docs/designs/fleet-data-foundation.md) Phase 0 and §10; [self-update](../docs/designs/fleet-self-update.md).

## Public subscription limits

The release contains the static dashboard under `dist/public-limits/`. On the public host, attach [the Caddy site candidate](infrastructure/public-limits.caddy.candidate) to the dedicated `limits.ufobe.com` origin after DNS and TLS are configured. The release installer does not install Caddy sites.

Set `FLEET_PUBLIC_LIMITS_DIR` for the coordinator to an existing directory it can write and Caddy can read. Use the same snapshot directory in the Caddy configuration. Set `FLEET_PUBLIC_LIMITS_WEB_ROOT` for Caddy if the active release is installed outside the candidate's default path. Grant Caddy read and traverse access only as needed for those paths.

Validate the Caddy configuration before reload. Check `/`, `/limits.webmanifest`, and `/limits.json` through HTTPS. Read back `version` and confirm `generatedMs` advances after a successful collection. An unrelated path such as `/api/health` must return 404. To roll back exposure, remove the dedicated Caddy site and reload the previously validated configuration.

## Releases

The [release train](../docs/designs/fleet-delivery-pipeline.md#4-automatic-release) selects and qualifies runtime changes on `main`. It dispatches an hour after the first merge that somebody waits for. A host protocol schema change or the label `release:now` or `security` dispatches at once. The web alone releases when no server change waits. Dispatch `release` by hand for an urgent run, optionally with a `sha` on `main`. Native releases check migrations against the last five releases and publish tarballs, Ed25519-signed checksums, `latest.json` and build provenance. The workflow creates the tag. Each eligible host installs the published release through [self-update](../docs/designs/fleet-self-update.md).

For managed page zoom, the [hosted PR fixture](../.github/workflows/managed-browser.yml) qualifies the adapter with pinned full Chrome. Production activation is a separate rollout. It needs a Linux executor release that selects the qualified full-Chrome digest from its verified tool manifest and enables the zoom path for that runtime. On PDS18, an administrator must load the [AppArmor attachment](infrastructure/fleet-browser-chrome.apparmor) for the installed full-Chrome executable before switching the executor to it. Use the normal signed native release and executor drain. Verify the installed executor version and update state below, then start a fresh execution to measure zoom and reset through `project-browser`. Existing turns can remain on their previous executor image. See the [managed browser matrix](../docs/contracts/managed-browser.md#browser-runtime).

The [private zoom replay](../docs/contracts/managed-browser.md#private-zoom-replay) needs no switch of the production browser. After the release with `fleet-executor zoom-replay-worker` is installed and full Chrome with its profile is staged, an administrator installs the units:

```sh
install -m 0644 -o root -g root deploy/infrastructure/fleet-browser-zoom-replay.socket deploy/infrastructure/fleet-browser-zoom-replay@.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now fleet-browser-zoom-replay.socket
# Expect "711 root" and "600 fleet-agent", then exit 0 from the service user.
stat -c '%a %U %n' /run/fleet-browser-zoom-replay /run/fleet-browser-zoom-replay/replay.sock
runuser -u fleet-agent -- test -w /run/fleet-browser-zoom-replay/replay.sock
```

Rollback: `systemctl disable --now fleet-browser-zoom-replay.socket`, remove both unit files and run `systemctl daemon-reload`.

The same units serve [live page zoom](../docs/contracts/managed-browser.md#live-page-zoom) with no further install: the worker comes with the release.

## Check

`POST /api/ops/hosts_list` (or the hosts page) shows per host `version`, `autoUpdate` and `update` (`{version, state, error, at}`; PDS18 adds `parts` for the coordinator side and its executor). `state` is `ok`, `pending` (the executor could not reach the coordinator yet), `held`, `error` (transient; the next run retries), `refused` (with reason `checksum`, `provenance`, `selftest` or `unhealthy`, the last one after a rollback) or `failed` (unhealthy with no previous release). A refused or failed update opens one needs-you question for the holder. `curl -s http://127.0.0.1:9470/api/health` on PDS18 shows the coordinator's `version` and `autoUpdate`. Logs: `journalctl -u fleet-update` (PDS18), `journalctl --user -u fleet-update` (WSL), `~/Library/Logs/fleet-update.log` (Mac).

A holder holds updates with `hosts_update {id, autoUpdate: "off"}` or `autoUpdate: "<RFC 3339 time>Z"` (hold until then), and resumes with `"on"`.

On Linux and WSL, install the executor service and the work slice together from the release. For existing hosts, apply the unit reload at a drained restart. Check `systemd-cgls` while a run is active. The poller belongs to `fleet-executor.service` and each worker belongs to a separate scope under `fleetwork.slice`. `fleetwork.slice` slows all runs together above 35% of the machine's memory (`MemoryHigh`, no kill). `fleet-update` never rewrites it: an existing host copies the new file from the release's `deploy/hosts/linux/` over the installed one (`systemctl --user show -p FragmentPath fleetwork.slice` names it), then runs `systemctl --user daemon-reload` as the executor user; running work stays up. WSL runs no Fleet services beside its agents and 35% is under what they have used there, so after that it lifts the ceiling with `systemctl --user set-property fleetwork.slice MemoryHigh=infinity`. PDS18 also ranks its agents below the `fleet` user for CPU, once, as root: `systemctl set-property user-$(id -u fleet-agent).slice CPUWeight=50`. Any work cap on a common ancestor, including the executor user's system slice, still reaches the poller. `OOMPolicy=continue` on `fleet-executor.service` only keeps a memory kill inside the unit's own cgroup from failing the unit; it does not protect the poller itself from the kernel, so keep the poller outside every work cap.

## First install: PDS18, the owner's Mac, WSL

Once per host, from a published release, each host downloading it itself from GitHub (never copied through another host). Environment files under `~/.config/fleet/` stay on the host, mode 0600, and are never printed. Paths are the defaults; no other env line is needed.

1. **Download** in an empty directory on the host (`t=linux-amd64` on PDS18 and WSL, `darwin-arm64` on the Mac):
   ```sh
   v=<version>; t=linux-amd64; u=https://github.com/taskqorg/fleet/releases/download/v$v
   curl -fL -O "$u/fleet-$v-$t.tgz" -O "$u/SHA256SUMS"
   tar -xzf "fleet-$v-$t.tgz" ./deploy/install-release.sh ./deploy/status.sh
   ```
2. **Executor hosts (Mac, WSL)**, as the executor service user:
   * Stop and remove the old executor unit or agent first (the executor holds `executor.lock` in its data directory). Move the old data directory to the default path (Linux and WSL `~/.local/state/fleet/executor`, macOS `~/Library/Application Support/Fleet/executor`) with the executor stopped; the host secret goes to `~/.config/fleet/host-secret` (`scripts/host-secret.sh`).
   * `~/.config/fleet/executor.env` holds one line, `FLEET_HOST_ID=<id>`.
   * `deploy/install-release.sh fleet-$v-$t.tgz` (unpacks into `~/releases/$v/`).
   * WSL (reach it as `ssh desktop`, then `wsl -u alexk -- bash -lc '<command>'`): `systemd=true` in `/etc/wsl.conf`, `loginctl enable-linger alexk`; copy `fleet-executor.service`, `fleetwork.slice`, `fleet-update.service` and `fleet-update.timer` from `~/releases/current/deploy/hosts/linux/` to `~/.config/systemd/user/`, then `systemctl --user daemon-reload && systemctl --user enable --now fleet-executor fleet-update.timer`. Each `fleet-update` run writes and enables `fleet-update.path` for the real data dir (`FLEET_DATA_DIR` or the default), so an update starts as soon as the executor's poll brings a new target.
   * Mac: from `~/releases/current/deploy/hosts/macos/`, `fleet-executor.plist` and `fleet-update.plist` with `FLEET_HOME` replaced by the home directory into `~/Library/LaunchAgents/` as `com.ufobe.fleet-executor.plist` and `com.ufobe.fleet-update.plist`, then `launchctl bootstrap gui/$(id -u)` for each. Each `fleet-update` run writes and loads `com.ufobe.fleet-update-watch.plist`, which starts `com.ufobe.fleet-update` when the executor's `update.json` changes. An update never applies a changed `fleet-executor.plist`: after a release that changes it, run `~/releases/current/deploy/install-release.sh --agent` by hand; it reloads only while the executor is idle (the plist of 2026-12-16, `ProcessType` `Standard`, is one). Macs installed before 2026-11-12 re-copy `fleet-update.plist` (it no longer has `WatchPaths`) with `launchctl bootout` and `bootstrap` once.
3. **PDS18**:
   * Before, as root (postgres cannot write the directory): `runuser -u postgres -- pg_dump -Fc -d fleet > /backup/fleet/pre-deploy/fleet-pre-$v.dump`; check its size before going on.
   * User `fleet`: `deploy/install-release.sh fleet-$v-$t.tgz` (into `/home/fleet/releases/$v/`; restarts `fleet`, `fleet-gateway`, `fleet-access-guard` and waits for health). The coordinator side keeps its env files (`coordinator.env`, `access-guard.env`, `gateway.json`); updates never touch them. `loginctl enable-linger fleet`. A tarball carrying the guarded trigger column drop requires its migration ID already recorded in the local database. The installer reads that ledger using the existing `fleet` peer login. For a pending DROP, use the [PDS18 updater](../docs/designs/fleet-self-update.md#32-one-run) with its signed rollback evidence and restore proof.
   * PDS18 executor, user `fleet-agent`: as root, `FLEET_RELEASES=/opt/fleet-agent/releases deploy/install-release.sh fleet-$v-$t.tgz`; `executor.env` with `FLEET_HOST_ID=<its host id>`, `FLEET_DATA_DIR=/home/fleet-agent/data/executor-pds18`, secret at `/home/fleet-agent/.config/fleet/host-secret`; install `fleet-executor.service` and `fleetwork.slice` from `deploy/hosts/linux/` plus `deploy/infrastructure/fleet-executor-pds18.conf` as its drop-in `fleet-executor.service.d/pds18.conf`; install `deploy/infrastructure/fleet-browser-chrome.apparmor` as `/etc/apparmor.d/fleet-browser-chrome` and load it (`apparmor_parser -r`), so the pinned Chromium may use its sandbox; `loginctl enable-linger fleet-agent`; restart `fleet-executor` as `fleet-agent` (`systemctl --user -M fleet-agent@ restart fleet-executor`). Root reads that executor's `update.json` and its active releases in that directory (`pdsExecutorData`, `go/update/main.go`). Make no link to it at the default data path: the [install-path guard](../docs/designs/fleet-code-mode.md#trusted-install-paths) refuses a trusted path behind a link, and Antigravity and Claude's shell do not start.
   * Root: `install -d -m 0755 /opt/fleet/update /var/lib/fleet-update`, `install -m 0755 /opt/fleet-agent/releases/current/fleet-update /opt/fleet/update/fleet-update`, copy `deploy/infrastructure/fleet-update.service` and `.timer` to `/etc/systemd/system/`, `systemctl daemon-reload && systemctl enable --now fleet-update.timer` (PDS18 installed before 2026-11-12: copy the new `.timer`, then `systemctl daemon-reload && systemctl restart fleet-update.timer`, so the new interval and `AccuracySec=1s` apply at once; 2026-11-12: 10 seconds, installed the same way).
4. **Delete** old `fleet-<sha12>-…` release directories, and old `<unit>.pre-*` copies once the new units run.
5. **Hosts installed before the defaults** (2026-11-10: PDS18 executor `pds18-native`, the Mac `owner-mac`, WSL `windows`) keep their env files and units, which carry host values that have no release default (project roots, store config, native accounts, gateway URL). Their `fleet-update` reads the same env: the Mac agent sources `executor.env`; on WSL `executor.env` is a link to `executor-windows.env`; on PDS18 the data directory is `/home/fleet-agent/data/executor-pds18`, and nothing uses the old link at the default data path. A linked data path or a linked `~/.config` is an alias the Linux shell guard refuses ([trusted install paths](../docs/designs/fleet-code-mode.md#trusted-install-paths)): such a host sets `FLEET_DATA_DIR` to the real folder in its env file (`executor.env`; on PDS18 `/home/fleet-agent/.config/fleet/executor-pds18.env`) and then loses the link, in this order:
   1. The installed updater reads the real folder. On PDS18, `grep -ac /home/fleet-agent/data/executor-pds18 /opt/fleet/update/fleet-update` answers 1 or more; 0 is an older updater, so stop here. With an older updater and no link, the host gets no updates, and releases that running work uses can be deleted.
   2. No run is active and none can start: set the host's intake to `paused` (`hosts_update {id, intake: "paused"}`; the Hosts page shows `paused` as out, `all` as in and `spare` as spare), then wait until `pgrep -u fleet-agent -af run-worker` names no process.
   3. Remove the link only (`rm` without `-r` and without a slash at the end), then restart the executor, which makes a real folder there. Check that the host polls and that the next `fleet-update` run logs no error, then set the intake back to `all` (`hosts_update`).
   4. The way back, also with the intake `paused` and no run: stop the executor, rename the new folder at the default data path, make the link again as the executor's user (`ln -s /home/fleet-agent/data/executor-pds18 /home/fleet-agent/.local/state/fleet/executor`), start the executor. The data itself never moves.
6. **Check** with `hosts_list` as above: every host at `$v`. The first `fleet-update` run marks the installed release healthy (`update.state: ok`).

## Lost replies: name the hop

A reply travels coordinator → Caddy → Caddy's connection with a Cloudflare edge → edge → client. `fleet.ufobe.com` is a proxied DNS record that points at PDS18, with no tunnel. The Caddy site [fleet.caddy.candidate](infrastructure/fleet.caddy.candidate) writes one access line per request to Caddy's journal. Releases do not install it. The lines appear only after an operator on PDS18 checks that `caddy version` is 2.8 or later, compares the installed Fleet site under `/etc/caddy/sites` with this file, copies the `log` block and the `log_append` lines, runs `caddy validate --config /etc/caddy/Caddyfile` and then `systemctl reload caddy`.

Find the request by the trace ID that the browser report, the executor client span and the coordinator server span carry: `journalctl -u caddy --since <time> | grep <traceId>`. Read only lines that carry that trace ID. A missing line rules out no hop, and a line without the trace ID is not matched by time. `cf_ray` is Cloudflare's ID for the request.

| Line with the trace ID | What it shows | Still open |
|---|---|---|
| access line, `status` 2xx | Caddy copied the coordinator's reply body without an error: it adds these fields only when it did not abort the reply | Caddy's socket buffer, its connection with the edge, and for a client timeout (not a 524, which is the edge's own reply) the edge's link to the client. Check the edge connections (below) |
| `aborting with incomplete response` | Caddy cut the body while copying it. An `error` starting `reading:` is the coordinator side, `writing:` the edge side | why that side failed |
| access line, other `status` or 0 | the status Caddy recorded, or none | the hop: unknown |
| none | nothing | the hop: unknown |

The coordinator server span shows the status its handler returned, not that the reply left the coordinator.

### Edge connections

Many requests share one connection from an edge, so one stuck connection loses replies for everyone behind that edge while other edges and requests made on PDS18 pass. While replies are being lost, run on PDS18:

```sh
sudo ss -tnio state established '( sport = :443 )'
```

A stuck connection has a `bytes_retrans` that is a large share of `bytes_sent`, a low `delivery_rate` and a `Send-Q` that stays high, while connections from other edges show almost no resends. To confirm it, an operator may close that one connection with `sudo ss -K dst <edge address> dport = :<edge port>` and repeat the failing request. Closing aborts the requests on that connection. It is a check and a short relief, not a repair: the connection can get stuck again within minutes. The repair is the network route between the edge and PDS18, outside this repository.

Caddy's own error lines, including `aborting with incomplete response`, hold the request headers, with credentials such as the Access JWT and the YouTrack webhook bearer. The access-line filter does not cover them. Do not copy them out of the host.

## Manual rollback

When `fleet-update` itself is broken: `deploy/install-release.sh --rollback` on the host (PDS18 executor: as root with `FLEET_RELEASES=/opt/fleet-agent/releases`) points `current` at `previous` and restarts the same services. On Linux this command takes the same releases-directory lock as the updater. If the lock is busy, retry after the installer exits. Run the PDS18 coordinator rollback as `fleet`. The script reads the manifest of the exact `previous` version with the system `/usr/bin/python3`. An ordinary rollback uses no updater executable or database connection. For a release marked with the guarded trigger DROP, the root-owned `/opt/fleet/update/fleet-update` must confirm the exact migration ID through the local `fleet` peer login before the script changes either link or restarts a service. If the ledger or verifier is unavailable, an operator may roll back to a known unguarded release. An older script or a direct link change does not enforce the guard. Use those only for a verified unguarded target after stopping the update timer and confirming the updater service has exited. Restore a database only by hand, from `/backup/fleet/pre-deploy/fleet-pre-<version>.dump`.

A rollback from a release with complete prices (1.261224.58 or later) to one before it, followed by the update back, can leave runs without a price: the old release changes their usage but does not mark them for a new calculation. Once the new release runs again, run this as the database owner; the minute pass then calculates these rows again. Set the time a day or more before the rollback, and before the start of the oldest run that was active during it.

```sql
UPDATE execution_spend SET priced_at = NULL
WHERE started_at > '<time>' AND (model IS NOT NULL OR has_conn_cost);
```

## Rollback drill

Proves the three-start rollback on the live hosts. It needs a breakage on `main`, so it runs only when no other work lands on `main` (agreed with whoever else merges there), and the breakage is reverted at once.

1. `gh variable set FLEET_RELEASE_PAUSE --body on`, so the drill's merges release only when dispatched. Note the running version `N` in `hosts_list` (every host `update.state: ok`).
2. Merge a pull request whose coordinator passes `selftest` but exits at start: in `go/coordinator/main.go`, `log.Fatal("rollback drill")` right after the `selftest` branch. Release it as `D`: `gh workflow run release -f sha=<its merge commit>`.
3. Revert that pull request on `main` right after `D` is published; release the revert as `E` only after the drill.
4. Expect on PDS18 within 5 minutes (one timer tick, then three 30 s health windows before the rollback; `journalctl -u fleet-update`): three `unhealthy start` lines, `rolled back to N`, coordinator back on `N`; `hosts_list` for `pds18` shows `update.state: refused`, `error: unhealthy`, `version: D`; one needs-you question "pds18: update to D rolled back (unhealthy)."; no executor moves (the coordinator never marked `D` healthy). Later runs log nothing for `D`.
5. `gh workflow run release -f sha=<revert commit>` publishes `E`, then `gh variable delete FLEET_RELEASE_PAUSE`: every host installs `E`; the `pds18` `ok` withdraws the question.

## Interface

- [build-release.sh](build-release.sh), [install-release.sh](install-release.sh), [status.sh](status.sh): archive construction, first installation/manual rollback and terminal progress, described above.
- [release-version.sh](release-version.sh): deterministic version from a commit's first-parent history.
- [release-recent.sh](release-recent.sh): the five newest published native release versions and Linux asset digests.
- [verify-release.sh](verify-release.sh): extracts archives, checks static build metadata and runs Linux binary selftests.
- [migrate-check.sh](migrate-check.sh): starts a temporary PostgreSQL database, upgrades from the latest release and checks recent coordinators against the new schema.
- [workflows-moved.sh](workflows-moved.sh): reports workflow changes between a candidate and main for tag publication.
- [publish-release.sh](publish-release.sh) `<tag> <latest> <title> <notes> <file>...`: the `publish` job's GitHub release; idempotent per commit and retried on GitHub API errors ([delivery pipeline](../docs/designs/fleet-delivery-pipeline.md#4-automatic-release)). `publish-release-test.sh` checks it by hand against a fake `gh` (reused and foreign drafts, 5xx, 422, 429, network errors, the superseded 403); not in CI.
- [Infrastructure](infrastructure/README.md): service definitions, access checks and backup scripts. Linux and macOS host service files remain under `hosts/`.

## Invariants

`build-release.sh` builds an exact `git archive` with `CGO_ENABLED=0` and rejects AppleDouble entries. `install-release.sh` requires adjacent checksums and uses relative current/previous links; it is not the automatic updater's signature/provenance boundary. `window-covered.sh` preserves digest identity and requires equivalent Go/config/deploy trees for newly entered versions. Candidate infrastructure files are not evidence of installation.

## Side Effects

Release construction writes archives and downloads build dependencies. Installation changes release directories and symlinks and restarts installed local services. Migration checks download old releases, prune their private cache, start/stop test databases and coordinators, and remove stale test processes owned by the CI user. These commands are not read-only checks of a production host.

## Verification

README-only changes use `git diff --check`. The release CI runs `verify-release.sh` and `migrate-check.sh` on its candidate archives. Running those scripts locally requires their archive, Linux toolchain and disposable CI environment; this bootstrap does not install or deploy services.
