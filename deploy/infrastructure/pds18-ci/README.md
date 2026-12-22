# PDS18 warm runner pool

One persistent Ubuntu 24.04 KVM guest, 12 vCPU / 8 GiB / 160 GiB disk, four GitHub runners sharing one warm cache tree. It runs the release build and, after CI admission and enablement, the `app` job for pushes to `main` ([checks per change](../../../docs/designs/fleet-delivery-pipeline.md#checks-per-change)). This is **not** an ephemeral or fork-safe runner. No Fleet production mounts, credentials, sockets or host root access enter the guest.

## Trust

The pool runs code that reached `main`: a reviewed pull request with the `code-review` status that passed the merge queue, or an admin push. Pull request and merge-group runs stay on hosted runners. The slots share the warm caches (Go build and module caches) and the docker daemon, so one admitted job can leave entries a later job reads; every admitted job checks or builds `main`. Per-slot users isolate jobs from each other's processes, ports-by-socket, `/dev/shm` and `HOME`; they are not a security boundary.

## Admission

Organization runner group `fleet-pds18-trusted-main` (id 6) admits only repository `taskqorg/fleet` and jobs defined in the selected workflows at `refs/heads/main`. The release `build` job asks for the pool only on `refs/heads/main` and runs hosted otherwise. Keep `taskqorg/fleet/.github/workflows/release.yml@refs/heads/main`. To enable warm CI, add `taskqorg/fleet/.github/workflows/ci.yml@refs/heads/main` to the same allowlist, read back the selection and confirm the pool is online, then set the repository Actions variable `FLEET_CI_PDS18=true`. Verify that `app` ran on the pool on the next push to `main`. Clear the variable to route subsequent `app` jobs back to hosted runners.

Labels and `if` conditions are routing, not the security boundary. Never enable public access on Default or reuse another provider's group.

## Routing and fallback

`release.yml` `build` names the pool's labels on `main`; it waits for a free slot. When the pool is down, dispatch the release with the job on hosted runners through a reviewed change of `runs-on`. With warm CI enabled, the `app` job for a push to `main` also waits for a free slot and uses the guest's Go caches and the slot's pnpm store.

The required `go` job runs hosted. To route it back to the pool, use a reviewed workflow change after the guest completes the full Go, smoke and UI gate within the current limits under representative load.

## Provision

Review `prepare.sh`, the two units and cloud-init first. Run `prepare.sh` as root on PDS18 only after checking current capacity/pressure and apt simulation. It verifies the signed pinned official Ubuntu image and its actual bytes, installs the three pinned distro packages, creates a dedicated VM user and guest-management key, and prepares a 64 GiB maximum guest disk. It refuses to overwrite existing guest state. No production service restart, existing firewall edit, VM start or runner registration is performed by preparation. An interrupted preparation requires inspection before resuming, never deletion/re-run blindly.

The VM runs in its own top-level `fleet-ci.slice` (CPU and IO weight 10; production runs in `system.slice` and `user.slice` at weight 100, so a low weight on the VM unit inside `system.slice` alone would still win half the host from `user.slice`), bounded to 1200% CPU (12 of 24 cores), 10 GiB host memory with no host swap and 100 MB/s read/write. The host disk scheduler is mq-deadline, which ignores IO weights; the bandwidth cap is the IO bound. Guest RAM is 8 GiB (16 GiB until 2026-11-26, when its host memory pushed PDS18 into swap; owner decision). Review these host isolation limits before boot; availability is an observation, not a reservation. The dedicated nft output table affects only the VM UID. It rejects private/link-local/metadata, host subnet, VPN peer and IPv6 destinations while preserving public DNS/TLS. Established connections allow replies for the loopback-only guest-management SSH forward. QEMU user networking exposes no inbound public port. Existing production firewall tables are untouched.

After reviewing `/etc/fleet-ci-network.nft` and `systemctl cat fleet-ci-vm`, start `fleet-ci-vm.service` without enabling boot startup yet. Wait for guest cloud-init using the dedicated root-owned `/var/lib/fleet-ci-admin/guest-key` through `ci@127.0.0.1:22222`; keep the guest host key pinned in a dedicated known_hosts file. Do not disable SSH host-key checking. Inspect resource/pressure/site observations before further load. Complete guest security upgrades and reboot the guest if `/var/run/reboot-required` exists before registering online; this does not restart any production service.

Run `check-network.py` inside the guest before registration. Check the host nft reject counter increased for actual probes to the known listening host SSH port; connection failure alone could mean an unused port. Verify public GitHub/artifact HTTPS and DNS. Also check the VM process UID, cgroup limits and absence of guest production mounts/host sockets. No browser launch is part of provisioning.

Before registering, read back `busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager RemoveIPC`: it must print `b false` ([logins on the guest](#logins-on-the-guest)).

## Runner pool

Download official `actions/runner` Linux x64 v2.338.2 and verify SHA256 `baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40` (the release asset digest the GitHub API returns); `pool.sh` does both. Run `pool.sh <slots>` as root inside the guest after the group readback and network checks above, with one short-lived registration token on stdin (`gh api -X POST orgs/taskqorg/actions/runners/registration-token -q .token`); no token in argv, repo, seed image or shell history. It is idempotent and registers only missing slots:

* slot 1 is user `ci` (`fleet-pds18-kvm-1`), slot n user `ci<n>` (`fleet-pds18-kvm-<n>`); group `fleet-pds18-trusted-main`, label `fleet-pds18`, work directory `_work`, service via the official `svc.sh`;
* each slot defaults to a job-local Go build cache and opts into the shared build cache through the workflow helper. `GOMODCACHE` and `PLAYWRIGHT_BROWSERS_PATH` still point into `/srv/ci-cache`, setgid group `cipool`, group-writable through a default ACL (jobs keep umask 022: the executor's tests refuse group-writable paths of their own, and a `UMask=0002` runner hung them); toolchains (`actions/setup-*`) stay in each slot's `_work/_tool`, since the tool cache replaces a version's directory without a lock, and so does the pnpm store (pnpm hardlinks store files and then chmods the bins, which only their owner may: EPERM across slots);
* pool setup starts all configured slots after the cache setup checks pass;
* each job checks out into its slot's clean `_work`, starts its PostgreSQL in `$RUNNER_TEMP/pg` (stopped at job end, `FLEET_TEST_PGDATA`; the Go tests share it) and its ClickHouse as a service container on a per-job host port; the runner removes the containers and kills leftover processes at job end.

Git comes from `ppa:git-core/ppa`, as on the hosted image (Ubuntu's 2.43 lacks `--no-lazy-fetch`, which the executor uses). Chromium's system packages are installed once as root (`npx playwright@<version> install-deps chromium`); jobs only fetch the browser into the shared path when its version changes. Read back four runners online in the group (`gh api orgs/taskqorg/actions/runners`). Do not create a second registration of a slot on uncertain completion.

## Logins on the guest

logind keeps users' IPC: `RemoveIPC=no` in `/etc/systemd/logind.conf.d/50-fleet-keep-ipc.conf`, written by cloud-init. With the default, a runner service, which is no login session, loses its shared memory when the last SSH session of its user ends, and a job's PostgreSQL fails. It is host-wide rather than linger per user because the guest exists only for the pool. On an existing guest, write the same drop-in and run `systemctl restart systemd-logind`. The release `build` job fails first thing when the readback is not `b false`.

## Guest disk space

The guest disk is a qcow2 overlay that grows as the guest writes. The drive has `discard=unmap,detect-zeroes=unmap`, so blocks the guest frees go back to the host when the guest trims them; the guest's `fstrim.timer` does that, daily (`fstrim-daily.conf` drop-in, installed by `pool.sh`; weekly let the image drift 97 GiB above real use and pds18 reached 89% disk). Without it the image only grows: on 2026-12-02 it held 152 GiB on the host for 56 GiB used in the guest, and one `fstrim -av` after enabling discard brought it to 55 GiB. To reclaim at once, run `sudo fstrim -av` in the guest.

The Go build cache stays at `/srv/ci-cache/go-build` on the guest root filesystem. Every hour, `fleet-ci-cache-prune.timer` checks allocated space. Above 40 GiB, the service evicts files in access-time order until usage falls below 30 GiB, then runs `fstrim` on the guest root. An interrupted prune resumes toward 30 GiB and retries trimming on the next hourly run. The cache path is a strict-atime self-bind mount so reads and executable use by any slot UID update recency. The self-hosted CI `app` job and release `build` job clear the same populated cache when the filesystem has less than 25 GiB available. The guard logs the clear before the build.

The helper protects active builds with a shared lock. Hourly pruning tries both the entry gate and the exclusive cache lock without blocking every five seconds for up to 15 minutes. It releases the entry gate between attempts so more builds can start. If that window expires, available space falls below 25 GiB, or a prune is unfinished, cleanup keeps the entry gate while it waits for existing builds to finish. The build-time low-space guard uses priority from the start. After the Go cache, the same service (`fleet-ci-go-cache prune-extra`) caps the other warm caches with the same watermark: above the high mark it evicts the least recently accessed units until usage is below the low mark, then runs `fstrim`. It takes the same exclusive lock and wait rules. Setup actions and unwrapped steps use these caches without the lock, so it also runs only while no `Runner.Worker` process exists and stops if one appears, and each runner's job-started hook (`ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/bin/fleet-ci-job-started.sh` in the slot `.env`, written by `pool.sh`) waits for a running prune before the job's first step. A cache root that is a symlink, or under one, is skipped. The cap counts everything the root occupies, directories and the Playwright `.links` registry included. Occupied space counts each inode once across the cache; an inode with a link outside the cache (pnpm store file hard-linked into `node_modules`) is not counted as freed. Units are evicted whole, so none is left half deleted:

| Cache | Path | Unit | High / low |
|---|---|---|---|
| Toolchains, per slot | `/home/ci*/actions-runner/_work/_tool` | `<tool>/<version>` directory | 10 / 7 GiB |
| pnpm store, per slot | `/home/ci*/setup-pnpm/node_modules/.bin/store` (`pnpm/action-setup` store) and `/home/ci*/.local/share/pnpm/store` | file | 15 / 10 GiB |
| `GOMODCACHE` | `/srv/ci-cache/gomod` | extracted module directory (`name@version`), a cached VCS repository under `cache/vcs` with its `.info` and `.lock` files, or another file under `cache/` | 10 / 7 GiB |
| Playwright browsers | `/srv/ci-cache/ms-playwright` | browser directory; the `.links` registry is never evicted | 6 / 4 GiB |

`fleet-ci-go-cache prune-extra --dry-run` lists what each cap would remove and removes nothing. The design-verifier re-pin keeps the pinned and the previous golden VM image and removes older ones (`deploy/design-verifier/repin.sh`); a copy of the pinned golden under another name is kept and reported on stderr (`keeping golden <name>: same digest as the pinned image`), so two image files plus a reported copy is expected; the copy is reported, not deleted. After a deploy, check on the host that the qcow2 stays within guest used plus 10 GiB and that only two VM image files remain, plus any copy of the pinned golden that the re-pin reported (accepted, not deleted).

The pruner measures allocated cache size and evicts entries only after acquiring the exclusive lock. A lease left by an interrupted command fences deletion until the slot is drained and its processes are gone. The helper keeps Go's older age-based trim from running during a protected build. Go rebuilds evicted entries on subsequent misses.

### Cutover on the existing guest

Merge the independently reviewed change first. Until the guest is installed, each revised self-hosted job logs that the guard is unavailable and builds with its existing Go cache default. Cleanup starts only after the installer has stopped and verified every slot.

1. From the merged `main` checkout on the Ubuntu 24.04 guest, run from the repository root:

   ```sh
   sudo bash deploy/infrastructure/pds18-ci/pool.sh 4
   ```

   The installer gates runner startup locally, then stops all four runner services before changing the shared cache configuration. Jobs still running at that point can be interrupted. Stopping the services fences new admissions without a runner-group change. The installer checks that the old service cgroups are empty before enabling any cleanup. All slots receive the job-local Go cache default before the installer enables the timer and restarts the runners. Older workflow reruns inherit the job-local path under the runner's cleaned temporary directory.
2. Read back `systemctl is-active fleet-ci-cache-prune.timer`, `systemctl list-timers fleet-ci-cache-prune.timer`, the strict-atime cache mount, and all four runner services. After a day of main pushes, check cache size and the prune journal, and confirm a release completed on the pool.

If installation is interrupted, rerun the same command from merged `main`. The installer keeps cleanup fenced until all the old service cgroups are empty and every slot has passed configuration checks. A leftover command lease can be cleared by rerunning setup after the slot processes have drained.

For rollback to legacy shared-cache defaults, disable and stop the timer and stop its service. Remove `/etc/fleet-ci-cache/ready` and stop all slot services. Confirm the runner cgroups are empty and cleanup is stopped. Restore the old slot environments and remove both `go-cache.conf` and any remaining `go-cache-drain.conf` drop-ins from every slot. Unmount the self-bind, remove its unit, reload systemd, and restart the legacy slots. Revised workflows log and use the runner defaults while readiness is absent. The rollback returns to the previous unbounded cache.

## Guest state the release job keeps

`~/fleet-releases/v/<version>` under each slot's user holds the last 5 releases' `fleet-coordinator`, `config/` and `release.json` for the migration check ([delivery pipeline, section 5](../../../docs/designs/fleet-delivery-pipeline.md#5-compatibility-across-skipped-versions)). The release job fills and prunes it; deleting it is safe, the next run downloads again.

## Rollback

To take the pool out of use, stop the runner services (`systemctl stop 'actions.runner.*'` in the guest) after the running release ends, and move `release.yml` `build` to hosted runners through a reviewed change. To remove it, move `release.yml` `build` to hosted runners through the normal reviewed PR, remove only the verified registrations with the supported GitHub API, stop/disable `fleet-ci-vm.service`, and remove only `table inet fleet_ci` after the VM is stopped. Leave existing firewall tables and production services alone. Keep guest disk/evidence for review; deletion is a separate explicit action.

## Interface

- [prepare.sh](prepare.sh): root-only host preparation; pinned signed Ubuntu image, package simulation, guest disk/seed and dedicated service/network definitions. The script creates a 64 GiB overlay; the operational guest profile described above is not a readback performed by this script.
- [pool.sh](pool.sh): root-only guest runner registration with a requested slot count and token on stdin. Existing registrations are retained. Follow the [guest disk cutover](#guest-disk-space) before updating an existing pool.
- [check-network.py](check-network.py): guest-side protected-endpoint rejection probes and a public GitHub DNS/TLS request.
- [cloud-init.yaml](cloud-init.yaml), [network-config.yaml](network-config.yaml): guest initialization and fixed QEMU-user-network address.
- [fleet-ci-vm.service](fleet-ci-vm.service), [fleet-ci.slice](fleet-ci.slice), [fleet-ci-network.service](fleet-ci-network.service): VM resource envelope and host-owned network boundary.

## Invariants

`prepare.sh` refuses existing guest state and does not start the VM. Its memory admission check is over 10 GiB available; the unit's configured memory limit is 10 GiB, so that check alone does not prove the entire configured envelope fits. `pool.sh` requires `RemoveIPC=false`, verifies the runner tarball hash before extraction, and keeps per-slot users and toolchains with explicitly shared caches. See Trust above for the accepted sharing boundary.

## Side Effects

Preparation installs packages, creates a service user, image/overlay/seed, management key and network/unit files, then reloads systemd. Registration creates guest users and registrations, changes cache ACLs and runner environments, may install Git/ACL packages, and starts new services. Network probes make actual outbound connections; they are not a static firewall proof.

## Verification

README edits: `git diff --check` and relative-link validation. Run `python3 deploy/infrastructure/pds18-ci/test_go_cache.py` for the cache eviction, guard and lock checks. Provisioning and guest probes require the dedicated host/guest and the runbook's capacity, admission and network readbacks; do not run them on a developer machine as bootstrap checks.
