# PDS18 warm runner pool

One persistent Ubuntu 24.04 KVM guest, 12 vCPU / 8 GiB / 160 GiB disk, four GitHub runners sharing one warm cache tree. It runs the release build and, after CI admission and enablement, the `go` and `app` jobs for pushes to `main` ([checks per change](../../../docs/designs/fleet-delivery-pipeline.md#checks-per-change)). This is **not** an ephemeral or fork-safe runner. No Fleet production mounts, credentials, sockets or host root access enter the guest.

## Trust

The pool runs code that reached `main`: a reviewed pull request with the `code-review` status that passed the merge queue, or an admin push. Pull request and merge-group runs stay on hosted runners. The slots share the warm caches (Go build and module caches) and the docker daemon, so one admitted job can leave entries a later job reads; every admitted job checks or builds `main`. Per-slot users isolate jobs from each other's processes, ports-by-socket, `/dev/shm` and `HOME`; they are not a security boundary.

## Admission

Organization runner group `fleet-pds18-trusted-main` (id 6) admits only repository `taskqorg/fleet` and jobs defined in the selected workflows at `refs/heads/main`. The release `build` job asks for the pool only on `refs/heads/main` and runs hosted otherwise. Keep `taskqorg/fleet/.github/workflows/release.yml@refs/heads/main`. To enable warm CI, add `taskqorg/fleet/.github/workflows/ci.yml@refs/heads/main` to the same allowlist, read back the selection and confirm the pool is online, then set the repository Actions variable `FLEET_CI_PDS18=true`. Verify both required jobs ran on the pool on the next push to `main`. Clear the variable to route subsequent CI runs back to hosted runners.

Labels and `if` conditions are routing, not the security boundary. Never enable public access on Default or reuse another provider's group.

## Routing and fallback

`release.yml` `build` names the pool's labels on `main`; it waits for a free slot. When the pool is down, dispatch the release with the job on hosted runners through a reviewed change of `runs-on`. With warm CI enabled, its `go` and `app` jobs on pushes to `main` also wait for a free slot. They use the guest's Go caches and each slot's pnpm store.

## Provision

Review `prepare.sh`, the two units and cloud-init first. Run `prepare.sh` as root on PDS18 only after checking current capacity/pressure and apt simulation. It verifies the signed pinned official Ubuntu image and its actual bytes, installs the three pinned distro packages, creates a dedicated VM user and guest-management key, and prepares a 64 GiB maximum guest disk. It refuses to overwrite existing guest state. No production service restart, existing firewall edit, VM start or runner registration is performed by preparation. An interrupted preparation requires inspection before resuming, never deletion/re-run blindly.

The VM runs in its own top-level `fleet-ci.slice` (CPU and IO weight 10; production runs in `system.slice` and `user.slice` at weight 100, so a low weight on the VM unit inside `system.slice` alone would still win half the host from `user.slice`), bounded to 1200% CPU (12 of 24 cores), 10 GiB host memory with no host swap and 100 MB/s read/write. The host disk scheduler is mq-deadline, which ignores IO weights; the bandwidth cap is the IO bound. Guest RAM is 8 GiB (16 GiB until 2026-11-26, when its host memory pushed PDS18 into swap; owner decision). Review these host isolation limits before boot; availability is an observation, not a reservation. The dedicated nft output table affects only the VM UID. It rejects private/link-local/metadata, host subnet, VPN peer and IPv6 destinations while preserving public DNS/TLS. Established connections allow replies for the loopback-only guest-management SSH forward. QEMU user networking exposes no inbound public port. Existing production firewall tables are untouched.

After reviewing `/etc/fleet-ci-network.nft` and `systemctl cat fleet-ci-vm`, start `fleet-ci-vm.service` without enabling boot startup yet. Wait for guest cloud-init using the dedicated root-owned `/var/lib/fleet-ci-admin/guest-key` through `ci@127.0.0.1:22222`; keep the guest host key pinned in a dedicated known_hosts file. Do not disable SSH host-key checking. Inspect resource/pressure/site observations before further load. Complete guest security upgrades and reboot the guest if `/var/run/reboot-required` exists before registering online; this does not restart any production service.

Run `check-network.py` inside the guest before registration. Check the host nft reject counter increased for actual probes to the known listening host SSH port; connection failure alone could mean an unused port. Verify public GitHub/artifact HTTPS and DNS. Also check the VM process UID, cgroup limits and absence of guest production mounts/host sockets. No browser launch is part of provisioning.

Before registering, read back `busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager RemoveIPC`: it must print `b false` ([logins on the guest](#logins-on-the-guest)).

## Runner pool

Download official `actions/runner` Linux x64 v2.338.2 and verify SHA256 `baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40` (the release asset digest the GitHub API returns); `pool.sh` does both. Run `pool.sh <slots>` as root inside the guest after the group readback and network checks above, with one short-lived registration token on stdin (`gh api -X POST orgs/taskqorg/actions/runners/registration-token -q .token`); no token in argv, repo, seed image or shell history. It is idempotent and registers only missing slots:

* slot 1 is user `ci` (`fleet-pds18-kvm-1`), slot n user `ci<n>` (`fleet-pds18-kvm-<n>`); group `fleet-pds18-trusted-main`, label `fleet-pds18`, work directory `_work`, service via the official `svc.sh`;
* every slot's runner `.env` points `GOMODCACHE`, `PLAYWRIGHT_BROWSERS_PATH` and `FLEET_CI_SHARED_GOCACHE` into `/srv/ci-cache`, setgid group `cipool`, group-writable through a default ACL (jobs keep umask 022: the executor's tests refuse group-writable paths of their own, and a `UMask=0002` runner hung them). The workflows opt into the shared build cache after their free-space guard. The default `GOCACHE` is under the slot's `_work/_temp` for older workflow reruns. Toolchains (`actions/setup-*`) stay in each slot's `_work/_tool`, since the tool cache replaces a version's directory without a lock, and so does the pnpm store (pnpm hardlinks store files and then chmods the bins, which only their owner may: EPERM across slots);
* only new slots are started; restart an idle existing slot's service to apply a changed `.env`;
* each job checks out into its slot's clean `_work`, starts its PostgreSQL in `$RUNNER_TEMP/pg` (stopped at job end, `FLEET_TEST_PGDATA`; the Go tests share it) and its ClickHouse as a service container on a per-job host port; the runner removes the containers and kills leftover processes at job end.

Git comes from `ppa:git-core/ppa`, as on the hosted image (Ubuntu's 2.43 lacks `--no-lazy-fetch`, which the executor uses). Chromium's system packages are installed once as root (`npx playwright@<version> install-deps chromium`); jobs only fetch the browser into the shared path when its version changes. Read back four runners online in the group (`gh api orgs/taskqorg/actions/runners`). Do not create a second registration of a slot on uncertain completion.

## Logins on the guest

logind keeps users' IPC: `RemoveIPC=no` in `/etc/systemd/logind.conf.d/50-fleet-keep-ipc.conf`, written by cloud-init. With the default, a runner service, which is no login session, loses its shared memory when the last SSH session of its user ends, and a job's PostgreSQL fails. It is host-wide rather than linger per user because the guest exists only for the pool. On an existing guest, write the same drop-in and run `systemctl restart systemd-logind`. The release `build` job fails first thing when the readback is not `b false`.

## Guest disk space

`fleet-ci-cache-prune.timer` checks `/srv/ci-cache/go-build` hourly. When its files occupy more than 40 GiB, it deletes the least recently used entries until file usage is below 30 GiB, then trims the guest root filesystem. The service logs allocated bytes before and after pruning. It uses file access times and Go's modification-time marks, including the parent directory's mark for a cached executable. A self-bind mount enables `strictatime` on the cache directory in place so reads by any slot update file access times on the same guest disk.

The self-hosted CI `go` and `app` jobs and release `build` job check available space on the cache filesystem before build setup. Below 25 GiB available, they log and clear the Go build cache. Go rebuilds evicted entries on the next lookup. Both cleanup paths lock the cache directory exclusively, and steps using Go build artifacts hold a shared lock for the whole command. Cleanup can run alongside other job steps and waits for cache users to finish, including commands that already resolved a cached path. The cache root remains in place as the lock inode.

The runner upgrade separates old workflow reruns from the shared cache. Before upgrade, the new workflows use job-local `GOCACHE` while at least 25 GiB are free. Below 25 GiB, the guard stops the build and points to this upgrade because old jobs can still hold unprotected shared cache paths. The installer runs the shared cache guard while the slots are stopped. After upgrade, older workflows use the runner's default job-local path and updated workflows explicitly select the shared cache. GitHub Runner cleans its job temp tree between jobs.

Once the registered slots are idle, run these commands from the updated checkout inside the existing guest. The installer checks that the runner services are stopped and that old jobs have exited before enabling shared-cache maintenance.

```sh
sudo systemctl stop 'actions.runner.taskqorg.fleet-pds18-kvm-*.service' &&
sudo bash deploy/infrastructure/pds18-ci/pool.sh --install-cache-timer &&
sudo systemctl start actions.runner.taskqorg.fleet-pds18-kvm-{1,2,3,4}.service
```

Confirm the timer with `systemctl is-active fleet-ci-cache-prune.timer` and inspect hourly readings with `journalctl -u fleet-ci-cache-prune.service --since '24 hours ago'`. After a day of pushes to `main`, confirm the readings are within the cap after any cleanup and check that a native release passed.

The guest disk is a qcow2 overlay that grows as the guest writes. The drive has `discard=unmap,detect-zeroes=unmap`, so blocks the guest frees go back to the host when the guest trims them; the guest's weekly `fstrim.timer` does that. Without it the image only grows: on 2026-12-02 it held 152 GiB on the host for 56 GiB used in the guest, and one `fstrim -av` after enabling discard brought it to 55 GiB. To reclaim at once, run `sudo fstrim -av` in the guest.

## Guest state the release job keeps

`~/fleet-releases/v/<version>` under each slot's user holds the last 5 releases' `fleet-coordinator`, `config/` and `release.json` for the migration check ([delivery pipeline, section 5](../../../docs/designs/fleet-delivery-pipeline.md#5-compatibility-across-skipped-versions)). The release job fills and prunes it; deleting it is safe, the next run downloads again.

## Rollback

To take the pool out of use, stop the runner services (`systemctl stop 'actions.runner.*'` in the guest) after the running release ends, and move `release.yml` `build` to hosted runners through a reviewed change. To remove it, move `release.yml` `build` to hosted runners through the normal reviewed PR, remove only the verified registrations with the supported GitHub API, stop/disable `fleet-ci-vm.service`, and remove only `table inet fleet_ci` after the VM is stopped. Leave existing firewall tables and production services alone. Keep guest disk/evidence for review; deletion is a separate explicit action.

## Interface

- [prepare.sh](prepare.sh): root-only host preparation; pinned signed Ubuntu image, package simulation, guest disk/seed and dedicated service/network definitions. The script creates a 64 GiB overlay; the operational guest profile described above is not a readback performed by this script.
- [pool.sh](pool.sh): root-only guest runner registration with a requested slot count and token on stdin. Existing registrations are retained; only newly installed runner services are started. `--install-cache-timer` configures stopped runners and installs guest cache maintenance.
- [cache-space.py](cache-space.py), [fleet-ci-cache-prune.service](fleet-ci-cache-prune.service), [fleet-ci-cache-prune.timer](fleet-ci-cache-prune.timer): shared Go build cache cleanup and its hourly schedule.
- [check-network.py](check-network.py): guest-side protected-endpoint rejection probes and a public GitHub DNS/TLS request.
- [cloud-init.yaml](cloud-init.yaml), [network-config.yaml](network-config.yaml): guest initialization and fixed QEMU-user-network address.
- [fleet-ci-vm.service](fleet-ci-vm.service), [fleet-ci.slice](fleet-ci.slice), [fleet-ci-network.service](fleet-ci-network.service): VM resource envelope and host-owned network boundary.

## Invariants

`prepare.sh` refuses existing guest state and does not start the VM. Its memory admission check is over 10 GiB available; the unit's configured memory limit is 10 GiB, so that check alone does not prove the entire configured envelope fits. `pool.sh` requires `RemoveIPC=false`, verifies the runner tarball hash before extraction, and keeps per-slot users and toolchains with explicitly shared caches. See Trust above for the accepted sharing boundary.

## Side Effects

Preparation installs packages, creates a service user, image/overlay/seed, management key and network/unit files, then reloads systemd. Registration creates guest users and registrations, changes cache ACLs and runner environments, may install Git/ACL packages, and starts new services. Network probes make actual outbound connections; they are not a static firewall proof.

## Verification

Run `python3 -B deploy/infrastructure/pds18-ci/test-cache-space.py` on Linux to exercise cache usage, eviction order, the free-space guard and locking with temporary directories. For README edits, run `git diff --check` and validate relative links. Provisioning and guest probes require the dedicated host and guest plus the runbook's capacity, admission and network readbacks.
