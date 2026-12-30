# Fleet design capture

This directory takes the pictures the owner chooses a design from: the normal Fleet app, built from a designer's draft files, rendered with invented data in an isolated Chromium. Fleet signs a permit for each capture; the host service on PDS18 checks it, runs the signed release code and returns the pictures with a receipt. Install it on a protected Linux systemd host with Git, OpenSSL 3, and the Fleet release tool store at `/opt/fleet-agent/releases/tools` (filled by the Fleet agent release).

The release is installed under `/opt/fleet-design-verifier/releases/v<version>`, and `/opt/fleet-design-verifier/current` points at the installed one. The directory names come from the first use of the renderer and hold only capture now.

## Host renderer backend

The renderer runs on the host, with no VM, no container, no OCI base image, no Podman and no KVM. Every process of it runs as the static service user `fleet-render`. `install-host-renderer.sh` creates that user; the host decision in the tight repository records it.

**Runtime.** Chromium and Playwright are the release pins in `config/tool-pins.json`, read from `/opt/fleet-agent/releases/tools/chromium/<pinned sha256>/` and `/opt/fleet-agent/releases/tools/playwright/<pinned sha512>/package/`. The directory name is the pin. Node is the release pin as well, `/opt/fleet-agent/releases/tools/node/<pinned sha256>/node-v<version>-linux-x64/`; `FLEET_DESIGN_NODE` in `fleet-design-host-capture.service` names the same path, and `deploy/refresh-tool-pins.mjs` moves both together. The system `/usr/bin/node` is never used. Chromium keeps its own sandbox (`chromiumSandbox: true`); `--no-sandbox` is never passed. The frozen npm tree of the release `runtime-lock` (build job only) lives in `/opt/fleet-design-host/node_modules`, installed once per lock by `install-host-renderer.sh` as root (it needs corepack and `runuser`).

**Isolation.** Each job is one `bwrap` over the host filesystem, built by `hostBwrapArgs` in `host-backend.mjs`:

- `--unshare-all --unshare-user` (own user, mount, pid, ipc, uts, cgroup and **net** namespace: no network, only loopback), `--cap-drop ALL`, `--new-session --die-with-parent --clearenv`, uid/gid 1000 inside.
- Read-only binds only: `/usr` (with `/bin`, `/lib`, `/lib64`, `/sbin` links) and the few `/etc` files fontconfig, the loader and the user lookup need, plus `/var/cache/fontconfig`. `/home`, `/root`, `/var/lib`, credentials and `/opt/fleet-agent` are not visible. The release `worker/` is bound at `/trusted` and the pinned Node directory at `/opt/fleet-design-runtime/node` (every job but compare), the pinned Chromium and Playwright at `/opt/fleet-design-runtime/{chromium,playwright}` (render job only), the npm tree at `/opt/fleet-design-runtime/node_modules` (build job only), the comparator at `/trusted-compare` (compare job only).
- The sandbox root is sealed with `--remount-ro /` after all mounts. The only writable places are private tmpfs scratch: `/work` 256 MiB, `/tmp` 128 MiB, `/run` 4 MiB. Nested user namespaces stay available only to the render job, because Chromium's sandbox needs them.

**Own bwrap and its AppArmor profile.** The host backend never runs `/usr/bin/bwrap`. On Ubuntu with `kernel.apparmor_restrict_unprivileged_userns=1` (PDS18), Ubuntu's `bwrap-userns-restrict` profile stacks every process started by `/usr/bin/bwrap` with `unpriv_bwrap`, which denies every capability, so Chromium's namespace sandbox dies with SIGTRAP (`capname="sys_admin"` denied). The backend runs its own copy, `/opt/fleet-design-host/bin/bwrap` (`hostPaths.bwrap`), and refuses unless it is a regular file at its real path, owned by root, executable by owner and group, not writable by group or others and not usable at all by others (installed `root:fleet-render` 0750: the profile attaches to the path, so no other user may run the copy to get a user namespace with capabilities), with every parent directory root-owned and not group- or other-writable (`trustedBwrap`, checked before every job). The release profile `fleet-design-bwrap.apparmor`, installed as `/etc/apparmor.d/fleet-design-bwrap`, attaches to that path only and mirrors Ubuntu's: `fleet-design-bwrap` may create user namespaces and use capabilities to set up the job, and every process it starts is stacked with `fleet-design-sandbox` (bwrap sets no-new-privs, so only a stack is allowed). `fleet-design-sandbox` allows user namespaces and only `sys_admin` and `sys_chroot`, which Chromium's namespace sandbox uses inside the user namespace it creates; `sys_ptrace` is denied without a log line. The userns restriction stays for every other process on the host (tight.md D4, owner option A 2026-12-22). A probe on PDS18 on 2026-12-22 (throwaway copy and profile, as `fleet-render`): the render `--probe` job and the fonts job pass in the copy; the same probe in `/usr/bin/bwrap` fails with SIGTRAP.

**Unit restrictions the sandbox needs.** `RestrictAddressFamilies` includes `AF_NETLINK` (bwrap brings up loopback in the job's private network namespace) and `ProtectKernelTunables` is off (it would make `/proc/sys` read-only, and bwrap writes `max_user_namespaces` for `--disable-userns`). The unit's other hardening stays.

**Repeatable pixels.** Before every job the renderer refuses, with `Host renderer pin mismatch: <what> is <actual>, the release pins <expected>`, when any of these differs:

- Chromium: the pinned release directory (`tools/chromium/<pinned sha256>/`) is absent, or `chrome-headless-shell --version` is not the pinned version.
- Playwright: the pinned directory is absent, or its `package.json` version differs from the pin.
- Node: the pinned release directory (`tools/node/<pinned sha256>/`) is absent or is not the real path, or its `bin/node --version` differs from the node pin of the release.
- Payload bytes: before the versions are even asked (no pinned binary runs first), every file of the pinned Node, Chromium and Playwright trees and of the designer scripts is read and hashed against the release manifest `host-payload.json` (made by `host-payload.mjs` from a tool store filled from the verified pinned archives; a symlink is listed as `->target`). A changed byte, an extra, missing or non-regular file, or a manifest that is absent or for other pins refuses the job and starts no browser. There is no skip, flag or environment for it. Hashes are cached in memory per file by inode, size, mtime and ctime; any change re-hashes, and since ctime cannot be reset, a rewritten file with its mtime put back is still refused. The release producer must ship `host-payload.json`; until it does, the host backend refuses every job.
- Toolchain: `/opt/fleet-design-host/runtime.json` `lockSha256` differs from the signed `pnpm-lock.yaml`.
- Fonts: any package in `host-fonts.json` has another installed version (`dpkg-query`), or the font inventory differs from `inventorySha256`. The inventory is computed **inside the sandbox** (`worker/fonts.mjs` run by the same `bwrap` with the same mounts), over every place fontconfig reads there: `/usr/share/fonts`, `/usr/local/share/fonts`, `/usr/share/fontconfig` and `/etc/fonts`. Symlinks are followed as the sandbox resolves them: a file is a `<sha256>  <path>` line, a link that does not resolve is a `broken  <path>` line, all sorted by path bytes. A font tree moved outside the bound trees (for example `/usr/share/fonts` symlinked to `/var/lib/…`) therefore changes the inventory and is refused, as is an added font, an edited alias or a changed font behind a link.

The font pin list shipped in this release, for the host to install exactly (Ubuntu 26.04, as installed on PDS18):

| Package | Version |
|---|---|
| `fontconfig-config` | `2.17.1-3ubuntu1` |
| `fonts-dejavu-core` | `2.37-8build1` |
| `fonts-dejavu-mono` | `2.37-8build1` |
| `fonts-freefont-ttf` | `20211204+svn4273-4build1` |
| `fonts-ipafont-gothic` | `00303-23ubuntu1` |
| `fonts-liberation` | `1:2.1.5-3build1` |
| `fonts-noto-color-emoji` | `2.051-1build1` |
| `fonts-tlwg-loma-otf` | `1:0.7.3-1build1` |
| `fonts-unifont` | `1:16.0.04-1build1` |
| `fonts-wqy-zenhei` | `0.9.45-8build1` |
| `xfonts-cyrillic` | `1:1.0.5+nmu1build1` |
| `xfonts-encodings` | `1:1.0.5-0ubuntu3` |
| `xfonts-scalable` | `1:1.0.3-1.3build1` |
| `xfonts-utils` | `1:7.7+7build1` |

These are all the packages that own a file under the inventory roots on PDS18 (`dpkg -S`, 2026-12-22). The rest are generated from them: the `fonts-japanese-gothic.ttf` alternative and the `fonts.dir`, `fonts.scale` and `encodings.dir` files of the X11 font directories. The fonts are Playwright's Chromium font set (`install-deps`: `fonts-freefont-ttf`, `fonts-ipafont-gothic`, `fonts-liberation`, `fonts-noto-color-emoji`, `fonts-tlwg-loma-otf`, `fonts-unifont`, `fonts-wqy-zenhei`, `xfonts-cyrillic`, `xfonts-scalable`) plus Ubuntu's base DejaVu and fontconfig configuration. The earlier Ubuntu 24.04 list also had `fonts-ubuntu` and `fonts-liberation-sans-narrow`. Both exist in 26.04 but are not installed on PDS18, and the UI font stack (`packages/ui/tokens.json`: `system-ui`, Roboto, Arial, `sans-serif`, Noto Color Emoji and platform names) names neither, so they are not pinned: adding them would only change fontconfig's fallback choices.

`inventorySha256` is `4072a98eaaca4112d69b82e365e12bb59a0988c7d42fe153ef7d4b1264773f65` for these packages on PDS18, computed inside the sandbox with the release-pinned Node. A host with other font files, even from another package version, is refused.

The runtime evidence keeps the same keys as every backend. On the host backend `imageSha256` is the sha256 of the pinned identity (`{chromium sha256, playwright sha512, node version}`), `fontSha256` is `inventorySha256`.

**Memory.** The render job lives in the capture service cgroup, `MemoryMax=2G`. Measured on Ubuntu 24.04, sampling the process tree of one `bwrap` every 25 ms: the production build of the release app peaked at 719 MiB summed RSS (673 MiB PSS); a four-frame render of a static page peaked at 517 MiB (307 MiB PSS). The scratch tmpfs adds at most 388 MiB and the controller about 150 MiB, so the worst case stays under 1.3 GiB. `qualified.json` holds the measured peak of the last qualified release.

**Scope.** The host backend is the only renderer backend. It serves the probe and, through the host capture service below, signed designer capture. The VM, its golden image and re-pin, and the OCI rootfs renderer are removed (T-FLT-1207); `verify-release.sh` refuses a release that ships one of their files. `host-payload.json` binds every file of the tool payloads and scripts byte for byte (T-FLT-1217).

### Host capture (T-FLT-1210, owner decision Q-FLT-2034)

`fleet-design-host-capture.socket` listens on `/run/fleet-design-capture/broker.sock` (`root:fleet-design-capture-client` 0660, directory 0710). Systemd starts `fleet-design-host-capture.service` as `fleet-render` on a connection. `host-capture.py` serves the signed request (`FDCA`, `FDB1`, `FDC1`, `FDR1`, `FDE1`): `host-capture-protocol.py` holds the framing, `host-capture-permit.py` the permit check, the spent-permit ledger and the receipt check, `host-capture-output.py` the output check and the redacted failure tail. The runner writes the four admitted inputs to a 0700 job directory and runs `designer.mjs capture-job` with `FLEET_DESIGN_RENDERER_BACKEND=host`, so every build, render and compare job of the capture runs in bwrap over the host (read-only binds, no network, own scratch tmpfs, Chromium's sandbox on, pins checked per job). The designer's Node orchestration runs under the unit, not in a second bwrap (inside a single-uid user namespace root-owned release files read as `nobody` and fail its root-ownership trust checks); the Git and tar source import of the uploaded bundle runs in bwrap like the render jobs. A client that disconnects cancels the designer (its process group is killed). The unit bounds it: `MemoryMax=2G`, `MemorySwapMax=0`, `TasksMax=256`, `CPUQuota=200%`, `PrivateNetwork=yes`, empty capability set, `NoNewPrivileges`, `ProtectSystem=strict`, and its own 256 MiB `TemporaryFileSystem=/tmp` that holds the designer's 0700 scratch directory (`designer-allocation.mjs` checks it on the host backend).

State and pins:
- The ledger lives in `/var/lib/fleet-design-capture/capture-permits.sqlite3` (the unit's state directory, `fleet-render` 0700) and keeps a clock high-water mark.
- The same ledger records the capture job, immutable request digest and cleanup time after the service confirms both its empty job scope and scratch cleanup. This includes input transfer failures after the permit has been spent. The record survives loss of the response socket and follows the spent permit's existing retention. The authorized executor can send `FDQ1` with the 36-byte job ID and the 64-byte hex request digest to read the evidence. `FDCY` confirms a matching record and `FDCU` leaves cleanup unknown. The query does not consume a permit, start a job or create a scratch directory.
- `FDQ2` adds the expiry of the immutable dispatched permit as an unsigned eight-byte big-endian Unix time. After that deadline, the serial broker can also confirm settlement without the receipt. It requires an empty job scope and no cleanup fence, then persists its permit clock before reporting confirmation. An absent or expired receipt alone cannot release a reservation.
- The launch manifest is `/etc/fleet-design-capture/launch.json` (`{"version":1,"releaseCommit":"<40 hex>"}`, root-owned). Its sha256 is `launchSha256` of the signed installation; the manifest commit and the installed release's `release.json` commit must equal the signed producer commit.
- The operator file is `/etc/fleet-design-capture/capture.json` (root-owned). `runtime` is the host runtime evidence printed by `host-capture-identity.mjs`; the coordinator's capture installation carries the same `launchSha256` and `runtime`. A receipt with another runtime is refused (`FDE1` code 4).
- After a job nothing but the service may remain in its cgroup; a survivor keeps `run.fence.*` in the state directory, the service exits, and the next start refuses until an operator reviews it.

Access: root owns the socket, so the executor sees a root server peer. The running executor has no `fleet-design-capture-client` group, so its account gets an ACL on the directory and the socket from `/etc/tmpfiles.d/fleet-design-host-capture.conf`. The socket unit applies the ACL after every start, because each start makes a new socket file.

The capture unit has its own PID namespace (`PrivatePIDs=yes`) and cannot reach any stored credential (`InaccessiblePaths`).

**Release.** `build-release.sh` makes `host-payload.json` from the pinned archives and fails without it; `verify-release.sh` checks it against the pins and the shipped scripts. On a host without the file the backend refuses every job with `the release host-payload.json is absent or unreadable`, and `host-capture-admin.py` refuses to start. No release before the one that adds `host-capture-admin.py` holds the file: do not install such a release on a host that uses the host backend.

**Install on PDS18.** All steps run as root. `host-capture-admin.py` is the only operator tool; Node and the renderer in it run as `fleet-render`. The order is fixed: `install` refuses until `qualify` has passed for the same release.

```sh
# 1. Install the signed release (next section, up to and including its install.sh).
admin=/opt/fleet-design-verifier/current/deploy/design-verifier/host-capture-admin.py
"$admin" check      # 2. dry run: preconditions, each file with its diff, each unit state; writes nothing
"$admin" qualify    # 3. acceptance next to the live service; must end with "PASS: host capture qualified"
"$admin" install    # 4. backup, then switch; restores the backup by itself when a step fails
"$admin" verify     # 5. installed files equal this release, live socket, connection as the executor account, forged permit refused
"$admin" rollback   # only to go back: restores the files and unit states saved by the last install
```

A lost terminal or a stop signal ends in the same restore as a failed step. After a power loss or a kill during `install`, run `rollback`; `install` refuses until then. After more than one `install`, plain `rollback` restores the earlier host pin. To go further back, name the backup: `"$admin" rollback /var/backups/fleet-design-capture/<time>`.

When `rollback` reports a different release commit, locate its verified, root-owned host-capture release under `/opt/fleet-design-verifier/releases/` and confirm its `release.json` matches the restored pin. While captures are idle, switch `current` using that release's `install.sh` only if it is the link-only installer. **Never run a legacy `install.sh` that installs or enables the retired `fleet-design-verifier.service`.** For a pre-retirement host-capture release, set `release` to the verified absolute release directory and switch only the link as root:

```sh
base=/opt/fleet-design-verifier
ln -sfn "$release" "$base/.current" &&
  mv -Tf "$base/.current" "$base/current"
```

Run `host-capture-admin.py verify` from the restored release to check the pin, host socket and refusal of a forged permit. A backup from the VM backend cannot be restored after retirement.

What each command does with root:
- `qualify` creates a throwaway key pair, a configuration under `/run/fleet-capture-qualify.*`, two transient units in `/run/systemd/system` made from the release units (only the socket path, state directory and names differ) and the state directory `/var/lib/fleet-design-host-capture-qualify`. It removes all of them at the end and writes `/etc/fleet-design-capture/qualified.json`. It never reads the coordinator's signing key. The checks: the stock probe; two signed captures whose archive members are byte-identical (`handoff.json` is left out, because it names the execution); a replayed permit, a permit of another key, a permit for another request and a valid permit from another account, all refused; no Chromium process with `--no-sandbox` and every renderer under seccomp, in a namespace below the browser's and under the AppArmor profile; `MemoryPeak` at most 2 GiB with no OOM kill.
- `install` saves the files and the unit state to `/var/backups/fleet-design-capture/<time>`. It writes `launch.json`, `capture.json`, the tmpfiles entry and the two units, and restarts the socket. After the executor account can connect, it writes `capture-installation.json`; the coordinator reads that file on every use, so it signs for this release from that moment, without a restart.
- `capture.json` keeps the installed public key. Set `FLEET_CAPTURE_PUBLIC_KEY` for the first install or to use another one, and `FLEET_CAPTURE_CLIENT` when the executor account is not `fleet-agent`.

`qualified.json` holds the last passed release and its peak memory.

**Later Fleet releases.** The pin names one release, and that release keeps serving captures while newer ones are deployed: a newer release alone refuses nothing and needs no action. A capture renders the pinned release's app with the designer's files over it, so a draft that depends on newer app code may not build until a re-pin. Captures are refused between `install.sh` of another release and its `install`, and when a pin check of [Repeatable pixels](#host-renderer-backend) fails. A release that moves a tool pin does not bring that on: the agent updater keeps the Node, Chromium and Playwright that the release under `current` pins.

Each release records in `capture-parts.json` a digest of every capture part, made from its sources by `capture-parts.mjs`: `renderer` (this directory without the designer scripts, `*.md`, test cases and the font list), `designer scripts` (with the fixture and matrix sources they import), `Chromium`, `Playwright`, `Node` and `fonts`. The app and its dependencies are no part; of the contract schemas, only the definitions the designer validates Setup replies against count, as `designer scripts`. Every 10 minutes the coordinator compares the pinned release's record with its own and keeps one Problem, `problem:design-verifier:pin-drift`, open while a part differs (it names each), while the pinned release has no record (the parts are then named from the files both releases ship as source; bundled scripts cannot be compared), or while `current` names another release than the pin. It closes by itself when none holds. Then install the deployed release as in [Install a signed Fleet release](#install-a-signed-fleet-release).

Creating `fleet-render` and the font, bwrap and AppArmor setup stay in `install-host-renderer.sh`. Tests: `tests/ui/host-capture.test.py` covers the permit, ledger, refusal, cleanup and redaction paths.

**Remove the retired VM from PDS18.** Once, as root, after `verify` and one real capture through the coordinator have passed and `install.sh` of a release without the VM path has run. Nothing here can be undone: the VM path cannot come back, and `rollback` refuses a backup that was saved while the VM served captures. If `install` of the older release was interrupted (`/var/backups/fleet-design-capture/pending` exists), first run `rollback` with that release's own `host-capture-admin.py`. Leave QEMU and the `kvm` group in place, because the CI guest uses them.

```sh
cat >/root/remove-design-vm.sh <<'EOF'
# 0. The host path works, and the installed release has no VM path.
v=/opt/fleet-design-verifier/current/deploy/design-verifier
[ -f "$v/host-capture-permit.py" ]
if [ -e "$v/repin.sh" ]; then echo 'the installed release still has the VM path' >&2; exit 1; fi
"$v/host-capture-admin.py" verify
if systemctl is-active --quiet fleet-design-capture.socket; then echo 'the VM still serves captures' >&2; exit 1; fi
# 1. Stop the broker, its sockets and the re-pin timer.
systemctl disable --now fleet-design-repin.timer fleet-design-capture.socket fleet-design-vm.socket
systemctl stop fleet-design-vm.service
# 2. Unmount the scratch volume; this also frees its loop device.
systemctl stop 'var-lib-fleet\x2drender\x2dvm.mount'
if mountpoint -q /var/lib/fleet-render-vm; then echo 'the scratch volume is still mounted' >&2; exit 1; fi
# 3. Units, drop-ins and tmpfiles entries.
cd /etc/systemd/system
rm -rf fleet-design-vm.service fleet-design-vm.service.d fleet-design-vm.socket fleet-design-capture.socket \
  fleet-design-capture.socket.d fleet-design-repin.service fleet-design-repin.timer fleet-render-vm.service \
  fleet-render-prepare.service fleet-render-guest-prepare.service fleet-render-guest-diagnostic.service \
  'var-lib-fleet\x2drender\x2dvm.mount' fleet-design-verifier.service.d/vm-identity.conf
rm -f /etc/tmpfiles.d/fleet-design-vm.conf /etc/tmpfiles.d/fleet-design-capture.conf \
  /etc/tmpfiles.d/fleet-design-capture-executor-acl.conf /etc/fleet-design-verifier/vm-backend.json
systemctl daemon-reload
# 4. Images, scratch volume, configuration and the old VM backup.
rm -rf /opt/fleet-render-vm /opt/fleet-design-renderer /etc/fleet-render-vm /run/fleet-design-vm
rm -f /var/lib/fleet-render-vm-volume.img
rmdir /var/lib/fleet-render-vm
rm -rf /var/lib/fleet-update/renderer /var/lib/fleet-update/renderer-readiness.json /etc/fleet-design-capture/repin-retired
rm -rf /var/backups/fleet-design-verifier/20261216T073607Z
# 5. The VM account and the client group of its socket.
userdel fleet-render-vm
groupdel fleet-design-vm-client
# 6. Captures still work.
"$v/host-capture-admin.py" verify
EOF
sh -eu /root/remove-design-vm.sh
```

**Check on a host.**

```sh
node=$(sed -n 's/^Environment=FLEET_DESIGN_NODE=//p' deploy/design-verifier/fleet-design-host-capture.service)
systemd-run --quiet --wait --pipe -p User=fleet-render -p NoNewPrivileges=yes \
  -p 'RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK' \
  -E FLEET_DESIGN_RENDERER_BACKEND=host "$node" "$(pwd -P)/deploy/design-verifier/renderer-probe.mjs"
```

It prints `"renderer":"ready"` with the runtime, or the pin that differs. `qualify` proves that two captures of one input give the same bytes.

## Install a signed Fleet release

This is how the host gets a new capture release: nothing installs it by itself. It is needed only when `problem:design-verifier:pin-drift` is open ([Later Fleet releases](#host-capture-t-flt-1210-owner-decision-q-flt-2034)).

1. Run the following in a private directory on a Linux amd64 host, with the version tag of the published Fleet release and while no capture runs. The verification key is the public Ed25519 key pinned in the [native updater](../../go/update/main.go). Run the installation commands as root.

   ```sh
   set -eu
   tag=vREPLACE_WITH_PUBLISHED_FLEET_TAG
   asset="fleet-${tag#v}-linux-amd64.tgz"
   url="https://github.com/taskqorg/fleet/releases/download/$tag"
   curl -fsSLO "$url/$asset" -O "$url/SHA256SUMS" -O "$url/SHA256SUMS.sig"
   cat >fleet-release-public.pem <<'PEM'
   -----BEGIN PUBLIC KEY-----
   MCowBQYDK2VwAyEAeT+0MVUmjUvvItJGhR3rUqW5PBzvE8QbD9Uq/wjAHlQ=
   -----END PUBLIC KEY-----
   PEM
   openssl pkeyutl -verify -pubin -inkey fleet-release-public.pem -rawin -in SHA256SUMS -sigfile SHA256SUMS.sig
   awk -v asset="$asset" '$2 == asset { print }' SHA256SUMS | sha256sum --strict -c -
   release="/opt/fleet-design-verifier/releases/$tag"
   install -d -m 0755 /opt/fleet-design-verifier/releases
   mkdir -m 0755 "$release"
   tar -xzf "$asset" -C "$release" --no-same-owner
   sh "$release/deploy/design-verifier/install-host-renderer.sh"
   sh "$release/deploy/design-verifier/install.sh"
   ```

   `install-host-renderer.sh` is idempotent. It creates the static user `fleet-render` when it is missing, checks that the release-pinned Node is in the release tool store and that every package of `host-fonts.json` is installed at its pinned version, copies `/usr/bin/bwrap` to `/opt/fleet-design-host/bin/bwrap` (`root:fleet-render`, 0750) when it differs, installs `/etc/apparmor.d/fleet-design-bwrap` when it differs and reloads it with `apparmor_parser -r` on every run, and installs the toolchain and `/opt/fleet-design-host/runtime.json` when the lock changed. A missing font package fails with its name and pinned version; install it with `apt-get install <package>=<version>` and run the script again. Run the script again after an apt upgrade of `bubblewrap`, so the copy follows the system package. Check the profile with `grep fleet-design /sys/kernel/security/apparmor/profiles`: both `fleet-design-bwrap (enforce)` and `fleet-design-sandbox (enforce)`. `install.sh` checks that the release is complete and switches `current` to it. It changes no unit.

   On a host that ran the VM backend before, follow "Remove the retired VM from PDS18" below once the host capture service is accepted.

2. Run `host-capture-admin.py check`, `qualify`, `install` and `verify` as in [Host capture](#host-capture-t-flt-1210-owner-decision-q-flt-2034). Captures are refused from the switch until `install` has pinned the new release.

## Capture app originals in a designer execution

The `pack` command runs in the Fleet Design preset's existing sandbox. The host capture service runs `capture-job`; the CLI commands `capture`, `replay` and `compare` need the same environment: Linux amd64 with the installed host renderer, no credentials, no designer shell and no designer access to the private storage. The caller must already run inside a unified cgroup with finite memory, PID and CPU limits; the CLI checks its actual cgroup before starting the renderer. `TMPDIR` must be a private directory, mode 0700, on a tmpfs of at most 256 MiB; the CLI verifies it before importing the Git bundle. Use the `designer.mjs` from the signed Fleet release installed there. Run one capture at a time. The command refuses other platforms.

Capture uses an explicit list of edited files and a self-contained base bundle from the project at the exact signed release commit. The signed release carries it as `base.bundle`, and `host-capture-admin.py install` pins its digest for the coordinator. Use the authorized job boundary below to qualify the return path before offering new originals. Do not give the capture execution credentials or use another execution to retain the originals. `base-bundle.sh` makes the depth-one bundle in the release build. The importer declares that commit as the sole shallow boundary, verifies all included objects and signed build pins, and binds the base tree and bundle digest in the replay manifest. The base bundle may be at most 60 MiB; the complete retained source must fit the existing 64 MiB source limit. The pack step reads only the named allowed files and never invokes Git in the designer checkout. The importer creates a private Git repository, checks the signed release commit and build pins, and does not access the designer checkout. Place private fixtures and outputs under `.egm/` and use invented data.

```sh
node "$FLEET_DESIGN_RELEASE/deploy/design-verifier/designer.mjs" pack \
  --checkout . --base "$SIGNED_RELEASE_COMMIT" \
  --paths .egm/design-paths.json --out .egm/design-overlay.json
```

`design-paths.json` is a JSON array of repository-relative files to include, including deleted files. The capture rejects symlinks, unsupported or protected paths, oversized input, and a base different from the signed release. Existing files preserve their Git executable mode. New files have mode `100644`. Only the named files are captured; the author must list every intended change.

Set `FLEET_DESIGN_RELEASE` to the installed signed release directory. With no `--fixture`, the command uses the typed invented Conversation and Task Details cases in [app-originals-fixture.ts](../../scripts/app-originals-fixture.ts). The Conversation case matches the shell's inbox read from [nav-counts.ts](../../app/src/nav-counts.ts) and the detail read from [session.tsx](../../app/src/views/session.tsx). The task case opens the normal project Tasks detail URL and selects the real **Details** tab. For a different synthetic state, write the output of `designer.mjs fixture` to a private JSON file, edit the exact request/reply pairs using the generated `Ops` contract, and pass its path as `--fixture`. An unmet required read, unmatched request, wrong route or missing landmark blocks the whole capture. The isolated origin serves the regular app assets, the fixed release probe at `GET /live` (and `GET /home` for older app sources), and the synthetic replies. It discards the app's page-load wait event locally at `POST /api/errors`. Other telemetry requests still fail the capture. Each frame uses a fresh sandboxed Chromium context, a frozen clock, UTC, en-US, reduced motion and DPR 1.

For Image viewer originals, use a version 2 synthetic fixture with an `images` map and eight cases. Each case keeps the normal version 1 route scenario and adds a `journey` with `flow`, `entry`, `resultCode`, `resultTitle`, `image`, and optional `thumbnail`. Use the `open`, `fit`, `zoom` and `returned` states under `pages/conversations/image-viewer` and `pages/tasks/image-viewer`. Set `entry` to `thumbnail` for the question's Open button or `entity` for its result code and the entity card's image link. With a separate thumbnail, the opener loads the thumbnail first and the original is requested only after the click. The gestures are fixed in [image-journey.mjs](worker/image-journey.mjs). Every frame retains the observed focus, and returned frames also retain the observed displaced source scroll. For Conversation, use the landed `session_view.includeQuestionArtifactIds: true` request and return the selected artifact in the question.

Use `designer.mjs fixture setup` to emit the version 1 synthetic Project Setup fixture. The two cases use the canonical project code URL and the same URL with a single encoded `grant` query. The fixed scopes are `pages/projects/setup:overview` and `pages/projects/setup:files-grant`. The project code must resolve through `project_list` to the project used by the Setup reads, and the selected grant must be that project's synthetic Files grant.

The allowlisted Setup replies must follow the operation contracts. Supply the boot identity's settings in `boot.settings` or in a `person_settings_get` reply. A grant probe and its steps can be omitted. Supplied steps are an array of strings.

Use `designer.mjs fixture live` for `/live` and `/live?wall`, or `designer.mjs fixture access` for `/system/access`. The fixed scopes are `pages/live/app-shell:default`, `pages/live/app-shell:wall` and `pages/system/access:default`. Keep the literal URL, `open` flow and fixed landmark from the emitted fixture. All three cases require `boot`. Live and Wall require `hosts_list` and `analytics_live_indices` with the exact request the view sends (`{"triad":true}`). Access requires `access_status`, `access_grants` and `local_agents`. Use synthetic replies at the operation boundary. A request the fixture does not answer, an unmet required read or a missing landmark fails the capture; update the fixture in the same change as the view.

Use `designer.mjs fixture history` for `pages/history/app-shell:default` and `pages/history/app-shell:failed-runs`. The default case opens `/history` directly. The second opens `/history?section=lab`, widens to `/history`, selects Runs, and enables Failed. The runner checks each URL and finishes at `/history?kind=run&outcome=failed`. Both cases require the shared app shell, the populated History list, `boot`, and the exact synthetic `history_view` requests for each visited state. Each case uses the standard four-frame matrix.

For a quiet-default candidate, add `"excludeSection":"system"` to every unsectioned History read in those fixtures. The required first-page requests are `{"excludeSection":"system"}` for the default case and, in the filter journey, that same request plus `{"section":"lab"}`, `{"kinds":["run"],"excludeSection":"system"}` and `{"kinds":["run"],"outcome":"failed","excludeSection":"system"}`. Use one complete request set per case. Quiet reads require populated Work or Lab replies that satisfy the requested kind and outcome. For this journey the runner selects **Work + Lab** to return to `/history` and checks that the control is pressed. The stock journey continues to use **Widen: remove Lab**. The fixture serves only exact declared reads, with the same validation for designer replay.

Install the release that carries the new fixture with the host capture steps above. The originating Linux executor also needs the release that carries the updated replay validator. Read back the installed identities, then exercise `design_capture` through verified stage and artifact return from an authorized designer execution on one of the new routes. An owner offer still follows the normal sealing workflow.

### Host job contract

The current Fleet Design execution calls `design_capture` with a stable `requestId`:

Start the task-linked **Design** preset with the project's `designer` role mapped to `codex-designer`, under a person already authorized to direct work in Fleet. The dispatch tool list is derived from the director's operation grants. A machine PM grant does not include `design_capture` or `design_offer`. If the original turn ran under a machine director, use the supported person-directed Design launch with the existing project grant. The signed Linux origin must report staging readiness for the new execution.

1. Call `status` to read the configured release commit before packing. Save the packed `overlay.json` and exact `fixture.json` with the execution's existing artifact tool. Wait for those artifacts to be stored.
2. Call `start` with `overlayArtifactId` and `fixtureArtifactId`. Fleet resolves the current project role, session, task and running execution. An authorized designer can run on any signed native Linux executor that reports fresh staging readiness for that execution. The executor probes the same anonymous-file write, sync, close and link used for publication in the input directory recorded by the actual launch. The coordinator checks the origin's own authenticated report before registering the job, handing out the permit or granting archive access. It chooses the approved base bundle and the fixed `pds18-native` renderer. For a designer on PDS18, the renderer client also checks the input directory after broker admission and before sending the permit. For a separate origin, the destination stays on the originating executor and is checked there when publishing the returned archive. Expired pending captures are settled even while the broker is unavailable. A repeated request reads its existing job. A different request or changed input in that execution returns a conflict.
3. Use `status` while the job runs and `stage` after success. On a confirmed failure, both can return `result.failurePhase` from the child’s `process.closed` evidence. The fixed values are `guest_failed` for a failed designer run, `toolchain` if the service could not run Git or tar, `guest_transport` if the run gave no valid result, and `result_rejected` if the service rejected the returned receipt or archive. A missing phase means no classified evidence reached Fleet. Stage verifies the terminal receipt, the exact archive, complete PNGs and the producer's replay grammar. It returns the archive ID, digest and verified file inventory. Retry with the same request ID or use `agent_tool_result` for a pending coordinator request. The same durable transfer retries interrupted reads.
4. In the originating designer execution, call `artifact_get` for the verified archive ID. The coordinator checks current authority and orders the read grant against cancellation, child execution stop and initial project membership revocation. A granted download may finish. A revocation committed first denies the read. The executor publishes the complete verified bytes atomically under a fresh input filename. Check the downloaded archive digest against the stage result, then extract and inspect the originals and save the source, recipes and original PNGs through that execution's ordinary artifact tool. The verified receipt and raw archive have no direct browser or project-wide download. Regular scene capture uses its existing tools.
5. Use `cancel` to stop the capture or revoke its pending return. Cancelling or ending the originating execution also fences return. A later turn has a different execution ID. No capture result by itself creates an owner offer.

Fleet reuses the durable script job envelope with a fixed capture discriminator. The executor selects the compiled host client directly. The job does not use the ordinary shell runner or MCP. The client stages only immutable artifact IDs owned by the designer or selected by the operator, verifies input sizes and SHA-256s, and sends bytes over the local capture socket. The service starts the signed entry:

```sh
node "$FLEET_DESIGN_RELEASE/deploy/design-verifier/designer.mjs" capture-job \
  --job-input "$CAPTURE_PRIVATE_INPUT" --out "$CAPTURE_PRIVATE_OUTPUT"
```

The entry reads `request.json`, `base.bundle`, `overlay.json` and `fixture.json`. The request records the project, task, session, designer execution, separate host job, nonce, signed base and exact artifact hashes. It reconstructs the packaged source against the overlay before returning `capture.tar` and `receipt.json`. The outer archive starts with the handoff and includes the source archive, recipes and PNGs. The receipt records the request, release, runtime, reconstructed source, and archive digests. Fleet releases stage only after an authenticated terminal host receipt and stored outputs. The host closes or withholds partial outputs on failure or cancellation. The host client holds the output in bounded anonymous memory until the complete response and EOF. It follows the normal artifact verification continuation for a remote store without starting another multipart upload. The executor verifies the uploaded bytes as a stream without publishing a local copy. The first designer-readable archive is the download authorized by the coordinator.

## Pixels

The renderer uses the fixed clock, UTC timezone and en-US locale of the recipe, the release-pinned headless Chromium, DPR 1, reduced motion, and a fresh browser context for each frame. It waits for the expected app route, landmark, fonts and two animation frames, then captures the whole viewport at 1440×900 and 390×844 in dark and light, with animations disabled and the caret hidden. Every launch that takes an original passes the flags of [chromium-flags.mjs](worker/chromium-flags.mjs); partial raster is off there because it made equal runs differ in a few edge pixels. `designer.mjs compare` compares two captures pixel by pixel, with no masks or tolerances.
