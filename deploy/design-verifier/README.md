# Fleet design verifier

Install this service independently of candidate CI, on a protected Linux systemd host with Git, OpenSSL 3, and the Fleet release tool store at `/opt/fleet-agent/releases/tools` (filled by the Fleet agent release). The service runs the release-pinned Node from that store, not the system `/usr/bin/node`, which stays for Fleet code mode. The installer requires the operator's administrative account. The verifier uses a private systemd state directory and runs as the static service user `fleet-render`. It polls GitHub for open PRs targeting `main` and temporary merge queue branches, reads the exact Git objects in a bare repository, and runs only released code.

The service reports provider readiness independently of isolated renderer readiness. Leave the repository's existing rules in effect while qualifying the visual path. See the [design approval contract](../../docs/designs/fleet-delivery-pipeline.md#design-approval) for cutover requirements.

## Host renderer backend (default)

The renderer runs on the host, with no VM, no container, no OCI base image, no Podman and no KVM. `fleet-design-verifier.service` sets `FLEET_DESIGN_RENDERER_BACKEND=host` and runs as the static service user `fleet-render` (not `DynamicUser`). `install-host-renderer.sh` creates that user; the host decision in the tight repository records it.

**Runtime.** Chromium and Playwright are the release pins in `config/tool-pins.json`, read from `/opt/fleet-agent/releases/tools/chromium/<pinned sha256>/` and `/opt/fleet-agent/releases/tools/playwright/<pinned sha512>/package/`. The directory name is the pin. Node is the release pin as well, `/opt/fleet-agent/releases/tools/node/<pinned sha256>/node-v<version>-linux-x64/`; the unit's `ExecStart` names the same path, and a test keeps the two equal. The system `/usr/bin/node` is never used by the verifier. Chromium keeps its own sandbox (`chromiumSandbox: true`); `--no-sandbox` is never passed. The frozen npm tree of the release `runtime-lock` (build job only) lives in `/opt/fleet-design-host/node_modules`, installed once per lock by `install-host-renderer.sh` as root (it needs corepack and `runuser`).

**Isolation.** Each job is one `bwrap` over the host filesystem, built by `hostBwrapArgs` in `host-backend.mjs`:

- `--unshare-all --unshare-user` (own user, mount, pid, ipc, uts, cgroup and **net** namespace: no network, only loopback), `--cap-drop ALL`, `--new-session --die-with-parent --clearenv`, uid/gid 1000 inside.
- Read-only binds only: `/usr` (with `/bin`, `/lib`, `/lib64`, `/sbin` links) and the few `/etc` files fontconfig, the loader and the user lookup need, plus `/var/cache/fontconfig`. `/home`, `/root`, `/var/lib` (verifier state), `/etc/fleet-design-verifier`, credentials and `/opt/fleet-agent` are not visible. The release `worker/` is bound at `/trusted` and the pinned Node directory at `/opt/fleet-design-runtime/node` (every job but compare), the pinned Chromium and Playwright at `/opt/fleet-design-runtime/{chromium,playwright}` (render job only), the npm tree at `/opt/fleet-design-runtime/node_modules` (build job only), the comparator at `/trusted-compare` (compare job only).
- The sandbox root is sealed with `--remount-ro /` after all mounts. The only writable places are private tmpfs scratch: `/work` 256 MiB, `/tmp` 128 MiB, `/run` 4 MiB. Nested user namespaces stay available only to the render job, because Chromium's sandbox needs them.

**Own bwrap and its AppArmor profile.** The host backend never runs `/usr/bin/bwrap`. On Ubuntu with `kernel.apparmor_restrict_unprivileged_userns=1` (PDS18), Ubuntu's `bwrap-userns-restrict` profile stacks every process started by `/usr/bin/bwrap` with `unpriv_bwrap`, which denies every capability, so Chromium's namespace sandbox dies with SIGTRAP (`capname="sys_admin"` denied). The backend runs its own copy, `/opt/fleet-design-host/bin/bwrap` (`hostPaths.bwrap`), and refuses unless it is a regular file at its real path, owned by root, executable by owner and group, not writable by group or others and not usable at all by others (installed `root:fleet-render` 0750: the profile attaches to the path, so no other user may run the copy to get a user namespace with capabilities), with every parent directory root-owned and not group- or other-writable (`trustedBwrap`, checked before every job). The release profile `fleet-design-bwrap.apparmor`, installed as `/etc/apparmor.d/fleet-design-bwrap`, attaches to that path only and mirrors Ubuntu's: `fleet-design-bwrap` may create user namespaces and use capabilities to set up the job, and every process it starts is stacked with `fleet-design-sandbox` (bwrap sets no-new-privs, so only a stack is allowed). `fleet-design-sandbox` allows user namespaces and only `sys_admin` and `sys_chroot`, which Chromium's namespace sandbox uses inside the user namespace it creates; `sys_ptrace` is denied without a log line. The userns restriction stays for every other process on the host (tight.md D4, owner option A 2026-12-22). A probe on PDS18 on 2026-12-22 (throwaway copy and profile, as `fleet-render`): the render `--probe` job and the fonts job pass in the copy; the same probe in `/usr/bin/bwrap` fails with SIGTRAP.

**Unit restrictions the sandbox needs.** `RestrictAddressFamilies` includes `AF_NETLINK` (bwrap brings up loopback in the job's private network namespace) and `ProtectKernelTunables` is off (it would make `/proc/sys` read-only, and bwrap writes `max_user_namespaces` for `--disable-userns`). The unit's other hardening stays.

**Repeatable pixels.** Before every job the verifier refuses, with `Host renderer pin mismatch: <what> is <actual>, the release pins <expected>` (a `RendererUnavailable`: the probe fails, `status.json` carries the reason and the check asks for action), when any of these differs:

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

**Memory.** The render job lives in the service cgroup, `MemoryMax=2G`. Measured on Ubuntu 24.04, sampling the process tree of one `bwrap` every 25 ms: the production build of the release app peaked at 719 MiB summed RSS (673 MiB PSS); a four-frame render of a static page peaked at 517 MiB (307 MiB PSS). The scratch tmpfs adds at most 388 MiB and the controller about 150 MiB, so the worst case stays under 1.3 GiB. The render of the real app with the protected fixtures on PDS18 is not measured here: take it from `memory.peak` of the unit after the first signed capture.

**Scope.** The host backend is the only renderer backend. It serves the probe, the parity flow and, through the host capture service below, signed designer capture. The VM, its golden image and re-pin, and the OCI rootfs renderer are removed (T-FLT-1207); `verify-release.sh` refuses a release that ships one of their files. `host-payload.json` binds every file of the tool payloads and scripts byte for byte (T-FLT-1217).

### Host capture (T-FLT-1210, owner decision Q-FLT-2034)

`fleet-design-host-capture.socket` listens on `/run/fleet-design-capture/broker.sock` (`root:fleet-design-capture-client` 0660, directory 0710). Systemd starts `fleet-design-host-capture.service` as `fleet-render` on a connection. `host-capture.py` serves the signed request (`FDCA`, `FDB1`, `FDC1`, `FDR1`, `FDE1`): `host-capture-protocol.py` holds the framing, `host-capture-permit.py` the permit check, the spent-permit ledger and the receipt check, `host-capture-output.py` the output check and the redacted failure tail. The runner writes the four admitted inputs to a 0700 job directory and runs `designer.mjs capture-job` with `FLEET_DESIGN_RENDERER_BACKEND=host`, so every build, render and compare job of the capture runs in bwrap over the host (read-only binds, no network, own scratch tmpfs, Chromium's sandbox on, pins checked per job). The designer's Node orchestration runs under the unit, not in a second bwrap (inside a single-uid user namespace root-owned release files read as `nobody` and fail its root-ownership trust checks); the Git and tar source import of the uploaded bundle runs in bwrap like the render jobs. A client that disconnects cancels the designer (its process group is killed). The unit bounds it: `MemoryMax=2G`, `MemorySwapMax=0`, `TasksMax=256`, `CPUQuota=200%`, `PrivateNetwork=yes`, empty capability set, `NoNewPrivileges`, `ProtectSystem=strict`, and its own 256 MiB `TemporaryFileSystem=/tmp` that holds the designer's 0700 scratch directory (`designer-allocation.mjs` checks it on the host backend).

State and pins:
- The ledger lives in `/var/lib/fleet-design-capture/capture-permits.sqlite3` (the unit's state directory, `fleet-render` 0700) and keeps a clock high-water mark.
- The launch manifest is `/etc/fleet-design-capture/launch.json` (`{"version":1,"releaseCommit":"<40 hex>"}`, root-owned). Its sha256 is `launchSha256` of the signed installation; the manifest commit and the installed release's `release.json` commit must equal the signed producer commit.
- The operator file is `/etc/fleet-design-capture/capture.json` (root-owned). `runtime` is the host runtime evidence printed by `host-capture-identity.mjs`; the coordinator's capture installation carries the same `launchSha256` and `runtime`. A receipt with another runtime is refused (`FDE1` code 4).
- After a job nothing but the service may remain in its cgroup; a survivor keeps `run.fence.*` in the state directory, the service exits, and the next start refuses until an operator reviews it.

Access: root owns the socket, so the executor sees a root server peer. The running executor has no `fleet-design-capture-client` group, so its account gets an ACL on the directory and the socket from `/etc/tmpfiles.d/fleet-design-host-capture.conf`. The socket unit applies the ACL after every start, because each start makes a new socket file.

The verifier runs as the same user, so the capture unit has its own PID namespace (`PrivatePIDs=yes`) and cannot reach the verifier's credentials, state or configuration (`InaccessiblePaths`).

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

A lost terminal or a stop signal ends in the same restore as a failed step. After a power loss or a kill during `install`, run `rollback`; `install` refuses until then. After more than one `install`, plain `rollback` restores the earlier host pin. To go further back, name the backup: `"$admin" rollback /var/backups/fleet-design-capture/<time>`. When the restored pin names another release, `rollback` says so; run `install.sh` of that release next.

What each command does with root:
- `qualify` creates a throwaway key pair, a configuration under `/run/fleet-capture-qualify.*`, two transient units in `/run/systemd/system` made from the release units (only the socket path, state directory and names differ) and the state directory `/var/lib/fleet-design-host-capture-qualify`. It removes all of them at the end and writes `/etc/fleet-design-capture/qualified.json`. It never reads the coordinator's signing key. The checks: the stock probe; two signed captures whose archive members are byte-identical (`handoff.json` is left out, because it names the execution); a replayed permit, a permit of another key, a permit for another request and a valid permit from another account, all refused; no Chromium process with `--no-sandbox` and every renderer under seccomp, in a namespace below the browser's and under the AppArmor profile; `MemoryPeak` at most 2 GiB with no OOM kill.
- `install` saves the files and the unit state to `/var/backups/fleet-design-capture/<time>`. It writes `launch.json`, `capture.json`, the tmpfiles entry and the two units, and restarts the socket. After the executor account can connect, it writes `capture-installation.json`; the coordinator reads that file on every use, so it signs for this release from that moment, without a restart.
- `capture.json` keeps the installed public key. Set `FLEET_CAPTURE_PUBLIC_KEY` for the first install or to use another one, and `FLEET_CAPTURE_CLIENT` when the executor account is not `fleet-agent`.

After every later release run its `install.sh`, then `qualify`, `install` and `verify` again: the pin names one release, and captures are refused until then. `qualified.json` holds the last passed release and its peak memory. The coordinator opens `problem:design-verifier:pin-drift` when the pin is more than one release behind.

Creating `fleet-render` and the font, bwrap and AppArmor setup stay in `install-host-renderer.sh`. Tests: `tests/ui/host-capture.test.py` covers the permit, ledger, refusal and rollback paths.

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
node=$(sed -n 's/^ExecStart=\([^ ]*\) .*/\1/p' deploy/design-verifier/fleet-design-verifier.service)
systemd-run --quiet --wait --pipe -p User=fleet-render -p NoNewPrivileges=yes \
  -p 'RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK' \
  -E FLEET_DESIGN_RENDERER_BACKEND=host "$node" "$(pwd -P)/deploy/design-verifier/renderer-probe.mjs"
```

Then read `/var/lib/fleet-design-verifier/status.json` as described below. Two consecutive parity runs of one scenario must give byte-identical PNGs: the per-frame `actualSha256` values of the two receipts are equal (`originalSha256` comes from the selected reference and proves nothing about the render).

**Parity references.** `/etc/fleet-design-verifier/parity-v2.json` keeps its format. References taken on the retired VM backend used another font stack: re-take them with the parity flow below and list every difference in the task.

## Install a signed Fleet release

1. On PDS18 the unit loads `LoadCredentialEncrypted=github-app.pem:/etc/credstore.encrypted/fleet-design-verifier.github-app.pem`. Use the operator-provisioned encrypted credential. Systemd sets `FLEET_DESIGN_GITHUB_APP_KEY_FILE` from `%d/github-app.pem` at service start, resolving to `/run/credentials/fleet-design-verifier.service/github-app.pem`.
2. Run the following in a private directory on a Linux amd64 host, using the version tag published by Fleet after this change lands. The verification key is the public Ed25519 key pinned in the [native updater](../../go/update/main.go). Run the installation commands as root.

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
   systemctl stop fleet-design-verifier.service
   sh "$release/deploy/design-verifier/install-host-renderer.sh"
   sh "$release/deploy/design-verifier/install.sh"
   ```

   `install-host-renderer.sh` is idempotent. It creates the static user `fleet-render` when it is missing, checks that the release-pinned Node is in the release tool store and that every package of `host-fonts.json` is installed at its pinned version, copies `/usr/bin/bwrap` to `/opt/fleet-design-host/bin/bwrap` (`root:fleet-render`, 0750) when it differs, installs `/etc/apparmor.d/fleet-design-bwrap` when it differs and reloads it with `apparmor_parser -r` on every run, and installs the toolchain and `/opt/fleet-design-host/runtime.json` when the lock changed. A missing font package fails with its name and pinned version; install it with `apt-get install <package>=<version>` and run the script again. Run the script again after an apt upgrade of `bubblewrap`, so the copy follows the system package. Check the profile with `grep fleet-design /sys/kernel/security/apparmor/profiles`: both `fleet-design-bwrap (enforce)` and `fleet-design-sandbox (enforce)`. `install.sh` installs the unit (`User=fleet-render`, `FLEET_DESIGN_RENDERER_BACKEND=host`, the pinned Node), switches `current` and restarts the service.

   On a host that ran the VM backend before, follow "Remove the retired VM from PDS18" below once the host capture service is accepted.

3. Read the service and its latest provider observation. These commands display no credential values.

   ```sh
   systemctl is-active fleet-design-verifier.service
   journalctl -u fleet-design-verifier.service -n 5 -o cat --no-pager
   cat /var/lib/fleet-design-verifier/status.json
   ```

   A fresh status with `provider: "ready"` confirms a short-lived installation token scoped to App `5962560`, installation `186718702` and repository `1450484391`. `authentication` shows the public key fingerprint and the token acquisition and expiry times. It includes the verifier release's exact `revision`. Read `results` for separate PR and merge-group observations. Each confirmed result includes its `head`, `appId`, `checkRunId`, `externalId` and `conclusion`. `null` means in progress. The service writes `provider: "unknown"` when the provider probe fails. Treat an absent or stale status as unknown as well.

## Check receipts

The service retains check inputs before posting and readbacks after posting, under `/var/lib/fleet-design-verifier/receipts/`. Each file is indexed by the GitHub check's `external_id`. Merge-group receipts include the verified merge method, every merge commit through current `main`, its original PR head, confirmed against the matching GitHub merge queue entry, and the corresponding protected PR receipt.

The issuer uses its existing Metadata read access to confirm exactly one effective `merge_queue` rule with `merge_method: MERGE` at `GET /repos/taskqorg/fleet/rules/branches/main`. The same App reads all live membership pages through GraphQL. It checks the effective rule again before publishing. A missing, inaccessible, ambiguous or unsupported rule leaves the check pending. GitHub may discard and regenerate queue refs. The service waits for fresh provider facts when a ref, base or original head moves.

## Fleet identity and retained status

Provision a dedicated Cloudflare Access service token for the issuer. The GitHub App key and Fleet Access credential have separate authority. Fleet scopes this machine to its `fleet` project and the four operations `me`, `design_verifier_status`, `design_verifier_evidence` and `design_verifier_observe`. The Fleet identity can read the original evidence revalidated by the coordinator and submit observations, including the issuer's exact check-run readbacks. It cannot publish branches, decide designs or change repository rules.

The operator can provision it without an interactive daemon login:

1. Use the operator's Cloudflare API credential to call `POST /accounts/{account_id}/access/service_tokens` for `fleet-design-verifier` with a bounded duration. Save the response to a private file on the protected host. Add a Service Auth policy on the existing Fleet Access application using only this token's ID. The Cloudflare policy uses `decision: "non_identity"` and a `service_token` include. Keep the existing Fleet people and agent policies in place. [Service token API](https://developers.cloudflare.com/api/resources/zero_trust/subresources/access/subresources/service_tokens/methods/create/) · [Service Auth policy](https://developers.cloudflare.com/cloudflare-one/access-controls/service-credentials/service-tokens/)
2. Add the row below to the private roster at the coordinator's configured `FLEET_PEOPLE_FILE`. Use the new token's `result.client_id` as `accessCommonName` and preserve the roster's owner and other entries. Save it atomically with the existing owner and file mode.

   ```json
   {"email":"fleet-design-verifier","name":"Fleet design verifier","roles":["viewer"],"accessCommonName":"<Cloudflare client ID>","grants":[{"kind":"project","id":"fleet"}]}
   ```

3. On PDS18, pipe the one-time Cloudflare API response from the operator's private file into the encrypted store. Create the drop-in and restart the service.

   ```sh
   set -eu
   umask 077
   fleet_credential=$(mktemp)
   trap 'rm -f "$fleet_credential"' EXIT
   jq -e '{clientId:.result.client_id,clientSecret:.result.client_secret}
     | select([.clientId, .clientSecret] | all(type == "string" and length > 0))' "$CF_TOKEN_RESPONSE_FILE" >"$fleet_credential"
   systemd-creds encrypt --with-key=host --name=fleet-access.json "$fleet_credential" \
     /etc/credstore.encrypted/fleet-design-verifier.fleet-access.json.next
   mv -T /etc/credstore.encrypted/fleet-design-verifier.fleet-access.json.next \
     /etc/credstore.encrypted/fleet-design-verifier.fleet-access.json
   install -d /etc/systemd/system/fleet-design-verifier.service.d
   cat >/etc/systemd/system/fleet-design-verifier.service.d/fleet-access.conf <<'UNIT'
   [Service]
   LoadCredentialEncrypted=fleet-access.json:/etc/credstore.encrypted/fleet-design-verifier.fleet-access.json
   UNIT
   systemctl daemon-reload
   systemctl restart fleet-design-verifier.service
   ```

4. A fresh host report with `fleetEvidence: "ready"` confirms the scoped actor and a successful Fleet observation write. From the operator's Fleet session, call `design_verifier_status {}` or use this in the authenticated Fleet page's browser console.

   ```js
   const status = await fetch('/api/ops/design_verifier_status', {
     method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
   });
   console.log(await status.json());
   ```

   `fleetIdentityConfigured` reports roster registration. `lastReady` retains the last successful provider authentication even after a later failure. `latestPR` and `latestMergeGroup` each carry the exact commit, App check run and retained receipt when observed. An absent entry is unknown. Fleet marks provider readiness unknown when the last daemon observation is older than two minutes.

## Capture app originals in a designer execution

The `pack` command runs in the Fleet Design preset's existing sandbox. The host capture service runs `capture-job`; the CLI commands `capture`, `replay` and `compare` need the same environment: Linux amd64 with the installed host renderer, no credentials, no designer shell and no designer access to the private storage. The caller must already run inside a unified cgroup with finite memory, PID and CPU limits; the CLI checks its actual cgroup before starting the renderer. `TMPDIR` must be a private directory, mode 0700, on a tmpfs of at most 256 MiB; the CLI verifies it before importing the Git bundle. Use the `designer.mjs` from the signed Fleet release installed there. Run one capture at a time. The command refuses other platforms.

Capture uses an explicit list of edited files and a self-contained base bundle from the project at the exact signed release commit. The signed release carries it as `base.bundle`, and `host-capture-admin.py install` pins its digest for the coordinator. Use the authorized job boundary below to qualify the return path before offering new originals. Do not give the capture execution credentials or use another execution to retain the originals. `base-bundle.sh` makes the depth-one bundle in the release build. The importer declares that commit as the sole shallow boundary, verifies all included objects and signed build pins, and binds the base tree and bundle digest in the replay manifest. The base bundle may be at most 60 MiB; the complete retained source must fit the existing 64 MiB source limit. The pack step reads only the named allowed files and never invokes Git in the designer checkout. The importer creates a private Git repository, checks the signed release commit and build pins, and does not access the designer checkout. Place private fixtures and outputs under `.egm/` and use invented data.

```sh
node "$FLEET_DESIGN_RELEASE/deploy/design-verifier/designer.mjs" pack \
  --checkout . --base "$SIGNED_RELEASE_COMMIT" \
  --paths .egm/design-paths.json --out .egm/design-overlay.json
```

`design-paths.json` is a JSON array of repository-relative files to include, including deleted files. The capture rejects symlinks, unsupported or protected paths, oversized input, and a base different from the signed release. Existing files preserve their Git executable mode. New files have mode `100644`. Only the named files are captured; the author must list every intended change.

Set `FLEET_DESIGN_RELEASE` to the installed signed release directory. With no `--fixture`, the command uses the typed invented Conversation and Task Details cases in [app-originals-fixture.ts](../../scripts/app-originals-fixture.ts). The task case opens the normal project Tasks detail URL and selects the real **Details** tab. For a different synthetic state, write the output of `designer.mjs fixture` to a private JSON file, edit the exact request/reply pairs using the generated `Ops` contract, and pass its path as `--fixture`. A required read, unmatched request, wrong route or missing landmark blocks the whole capture. The isolated origin serves the regular app assets and the synthetic replies. Each frame uses a fresh sandboxed Chromium context, a frozen clock, UTC, en-US, reduced motion and DPR 1.

For Image viewer originals, use a version 2 synthetic fixture with an `images` map and eight cases. Each case keeps the normal version 1 route scenario and adds a `journey` with `flow`, `entry`, `resultCode`, `resultTitle`, `image`, and optional `thumbnail`. Use the `open`, `fit`, `zoom` and `returned` states under `pages/conversations/image-viewer` and `pages/tasks/image-viewer`. The cases use the same fixed gestures as the protected image driver. Every frame retains the observed focus, and returned frames also retain the observed displaced source scroll. For Conversation, use the landed `session_view.includeQuestionArtifactIds: true` request and return the selected artifact in the question. Use the same exact result, preview and operation replies when mapping selected cases in the version 2 protected policy.

Use `designer.mjs fixture setup` to emit the version 1 synthetic Project Setup fixture. The two cases use the canonical project code URL and the same URL with a single encoded `grant` query. The fixed scopes are `pages/projects/setup:overview` and `pages/projects/setup:files-grant`. The project code must resolve through `project_list` to the project used by the Setup reads, and the selected grant must be that project's synthetic Files grant.

The allowlisted Setup replies must follow the operation contracts. Supply the boot identity's settings in `boot.settings` or in a `person_settings_get` reply. A grant probe and its steps can be omitted. Supplied steps are an array of strings.

Use `designer.mjs fixture live` for `/live` and `/live?wall`, or `designer.mjs fixture access` for `/system/access`. The fixed scopes are `pages/live/app-shell:default`, `pages/live/app-shell:wall` and `pages/system/access:default`. Keep the literal URL, `open` flow and fixed landmark from the emitted fixture. All three cases require `boot`. Live and Wall require `hosts_list` and `analytics_live_indices` with the exact request the view sends (`{"triad":true}`). Access requires `access_status`, `access_grants` and `local_agents`. Use synthetic replies at the operation boundary. `tests/ui/design-fixtures.check.mjs` (CI job go) renders every case of these fixtures against the current app in all four cells and fails on any request a fixture does not answer, any unmet required read or a missing landmark; update the fixture in the same change as the view.

Use `designer.mjs fixture history` for `pages/history/app-shell:default` and `pages/history/app-shell:failed-runs`. The default case opens `/history` directly. The second opens `/history?section=lab`, widens to `/history`, selects Runs, and enables Failed. The runner checks each URL and finishes at `/history?kind=run&outcome=failed`. Both cases require the shared app shell, the populated History list, `boot`, and the exact synthetic `history_view` requests for each visited state. Keep these routes, flows and landmark when registering the selected History cases in the protected policy. Each case uses the standard four-frame matrix.

For a quiet-default candidate, add `"excludeSection":"system"` to every unsectioned History read in those fixtures. The required first-page requests are `{"excludeSection":"system"}` for the default case and, in the filter journey, that same request plus `{"section":"lab"}`, `{"kinds":["run"],"excludeSection":"system"}` and `{"kinds":["run"],"outcome":"failed","excludeSection":"system"}`. Use one complete request set per case. Quiet reads require populated Work or Lab replies that satisfy the requested kind and outcome. For this journey the runner selects **Work + Lab** to return to `/history` and checks that the control is pressed. The stock journey continues to use **Widen: remove Lab**. The fixture serves only exact declared reads, with the same validation for designer replay and protected parity policy.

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

## Register a selected route and impact mapping

The operator owns `/etc/fleet-design-verifier/parity.json`. Install it atomically as a root-owned regular file with mode `0644` in a root-owned directory with mode `0755`. Keep the source, fixture and impact review trace with the operator's task or release evidence. Start from the actual selected cases and original scene data. Translate that synthetic data into responses at the normal coordinator operation boundary. Do not take the policy, route scripts or fixture replies from the candidate checkout. The verifier never runs the book to establish production parity.

- Set `version` to `1` and `cases` to an object keyed by the exact selected `scopeKey`. Each value binds `recipe` to the selected recipe digest and `sourceSha256` to the selected source artifact's reported hash. Use `start` and `target` for the literal app paths and `landmark` for a unique visible selector that confirms the target is loaded. The policy has no script field.
- Choose `flow` as `open` for an ordinary app URL, `direct` for a conversation deep link, `standalone` for direct entry to a conversation independent of the bot page, `bot` for the **Talk to it** click on a real bot detail URL, or `back` for that click followed by browser Back. For `back`, add `backLandmark` for the restored bot page. The bot journey needs selected `bot`, `back` and `standalone` cases. The standalone case opens a direct link in a fresh browser context and can assert a redirect to the canonical URL.
- Supply `responses` as a list of `{op, request, reply, required}` entries with synthetic data only. A request must match the method, operation and JSON values exactly. Property order is immaterial. Mark the reads that prove the scenario with `required: true`; use `forbiddenOps` when the accepted behavior forbids a read such as `sessions_list`. Unmatched operations, missing required reads, forbidden reads, popups, page exceptions, or a wrong URL or landmark block the capture.
- Set `paths` to reviewed `{path, before, after, cases, reason}` entries. A fingerprint is the Git mode, a colon and the SHA-256 of the actual blob. Use JSON `null` for an absent side. Review every unclassified path against the PR merge base and against the queue base and final tree. App, shared UI and design paths can map to selected cases. The fixture responds at the operation boundary. Visual changes in the coordinator or other code outside the executed app require a verifier that runs that behavior and stay blocked here. An empty cases list asserts a reviewed nonvisual impact and needs its reason. Paths without an exact mapping stay blocked. The combined tree must cover every selected case of every visual member without overlapping selections.

Use the installer-shipped diagnostic to print fingerprints once the daemon has fetched the actual provider objects. Run against the protected daemon's local bare repository as the operator. The output is a mapping input and does not issue a check.

Provider fetches write to a private slot on the same filesystem as the retained bare repository. Git can read the existing object cache as an alternate. After the process group exits and Git confirms the exact commits, the verifier links complete packs and their indexes into the cache. Interrupted transfers stay in their slots. On restart the single verifier unit reaps its old slots before admitting new fetches.

```sh
/usr/bin/node /opt/fleet-design-verifier/current/deploy/design-verifier/renderer-probe.mjs \
  --impact /var/lib/fleet-design-verifier pull_request BASE_SHA HEAD_SHA
```

Replace the final three arguments for the genuine merge group. Use the reported object fingerprints to populate the corresponding reviewed entries. The release pins the executed build files and package lock. A changed pin needs a newly signed and provisioned verifier environment before the candidate can qualify. Changes to selected scene inputs or installed dependency bytes require current matching owner evidence.

### Question image journeys

Keep the last compatible version-1 policy at `/etc/fleet-design-verifier/parity.json`. Install a complete version-2 policy at `/etc/fleet-design-verifier/parity-v2.json` with the same file ownership, mode and atomic rename procedure. Carry forward the reviewed legacy cases and impact mappings into version 2 before adding image cases. The new verifier selects version 2 when present and uses version 1 when the version-2 file is absent. An invalid version-2 file blocks verification.

Use a separate selected case for each state of each surface. Set `flow` to `image-open`, `image-fit`, `image-zoom` or `image-returned`. Keep the existing recipe and source pins. Use the same literal route for `start` and `target`. For `surface: "task"`, use the normal task detail route such as `/projects/TST/tasks/T-TST-1`. The runner selects Details. For `surface: "conversation"`, use the normal conversation route such as `/conversations/C-TST-1`.

Set `resultCode` and `resultTitle` to the synthetic result resolved by the fixture. Set `entry` to `thumbnail` for the question's Open button or `entity` for its result code and the entity card's image link. Supply the exact operation requests from the normal shell. Require `task_get` or `session_view` as appropriate and `entity_refs` in both. Require `entity_card` for entity entry. Image journeys have fixed controls and landmarks.

Add a top-level `images` map. Each key identifies one synthetic PNG with `path` set to its literal `/api/results/<id>` route, `png` to canonical base64 and `sha256` to the hash of the PNG bytes. Set the case's `image` to the original's key and its optional `thumbnail` to a separate key when the shell uses a distinct thumbnail. With two assets, the opener must load the thumbnail before activation and the original must first be requested after the trusted browser click reaches the document. With one asset, the same bytes can load before or after activation. The viewer must decode the declared original and the stage must reach all four viewport edges. The opening image bounds must cover the stage's pixel centers at DPR 1.

For returned cases, use a long enough synthetic question to exercise a nonzero source scroll offset at each viewport. The worker opens and closes the viewer through the app controls and observes the same opener and ancestor scroll offsets after Back. Task cases also confirm Details remains selected after return. Receipts bind the synthetic image hashes and retain the per-frame state observations.

The signed Linux archive contains the focused regression test at `tests/ui/design-image-parity.test.mjs`. Run it with Node's test runner to check fixture validation, loopback transport and return assertions. A live journey requires the qualified renderer and matching owner originals for the normal app.

## Render and check the live qualification

The renderer uses the fixed clock, UTC timezone and en-US locale of the recipe, the release-pinned headless Chromium, DPR 1, reduced motion, and a fresh browser context for each frame. It waits for the expected app route, landmark, fonts and two animation frames, then captures the whole viewport with animations disabled and the caret hidden. It compares decoded PNG color and alpha samples at 1440×900 and 390×844 in dark and light. There are no masks or pixel tolerances. Every launch that takes or checks an original passes the flags of [chromium-flags.mjs](worker/chromium-flags.mjs); partial raster is off there because it made equal runs differ in a few edge pixels. A receipt records both PNG hashes, the rectangle enclosing the different pixels and the number of different pixels. Any differing pixel blocks. A browser or runtime change that changes pixels requires a confirmed matching runtime or new owner evidence.

For the separate pilot, compare the real PR result with the genuine merge-group result using managed publishing and the Fleet issuer readbacks. Verify the issuer App, check run, exact head, receipt external ID, selected owner decision, member PR receipts, archive and policy hashes, and all actual and original image hashes. Inspect `receipts/<externalId>.json` in the verifier state directory. The protected service rechecks current selection and provider identity before publishing success. A change while the PR or group remains active is re-evaluated on the next check. The GitHub report is a point-in-time observation.

Inside the receipt, `evidenceState: "absent"` means confirmed visual scope lacks a current exact-head selection or admission. `"blocked"` means a verified input was stale or incompatible, a route assertion failed, or pixels differed. Both publish failure. `"unknown"` concludes `action_required` naming the path when impact is unmapped, and leaves the check pending when a provider fact or worker result could not be confirmed. Confirm an actual mismatch and a missing or stale selection on different exact candidates before treating the positive path as qualified. The operator controls rule activation after qualification.

## Restart and rotation

Restart `fleet-design-verifier.service` and check that a fresh host report advances `authentication.authenticatedAt` and `expiresAt`. Once its Fleet identity is configured, the new authentication also appears in `lastReady`. On clean stop the service revokes its current installation token. Superseded tokens expire on GitHub's schedule.

To rotate the App key, the operator prepares the replacement key for App `5962560`, then encrypts it into an adjacent file and switches the encrypted credential atomically. Set `FLEET_DESIGN_NEW_APP_KEY_FILE` to the operator's private input file on PDS18.

```sh
set -eu
umask 077
systemd-creds encrypt --with-key=host --name=github-app.pem "$FLEET_DESIGN_NEW_APP_KEY_FILE" \
  /etc/credstore.encrypted/fleet-design-verifier.github-app.pem.next
mv -T /etc/credstore.encrypted/fleet-design-verifier.github-app.pem.next \
  /etc/credstore.encrypted/fleet-design-verifier.github-app.pem
systemctl restart fleet-design-verifier.service
```

Verify the new public fingerprint and a fresh acquisition in host status and Fleet `lastReady`, then revoke the superseded App key at GitHub. Compare genuine PR and merge-group runs against the App identity, exact head and corresponding retained receipt. Repeat the check after a new PR head. Keep release enforcement pending until the protected visual path is qualified.

## Managed publishing readiness

The Fleet worker runs `project-publishing/capabilities` and `project-publishing/status` through the execution's project grant and its host mediator. Capability shows the repository, branch, provider, merge grant and available actions. Status confirms the exact PR head and provider state or confirms `UNPUBLISHED`. Operators can also read `publishing_capabilities` and `publishing_status` for project `fleet`. These reads expose no credentials. The [delivery order](../../docs/designs/fleet-delivery-pipeline.md#8-workers-merge-and-watch-their-own-pull-requests) describes the publish, exact-head `code-review`, readiness and merge lifecycle.

For a rollback, stop the service or rerun the installer from the previous verified release which contains it. Keep the App credential and state directory in place. Upgrade one instance at a time.

Pair activation and rollback with their compatible policy files. Before activating the image-aware release, retain the last working `parity.json` in place and verify its hash. Register `parity-v2.json` alongside it. After activation, read the new release revision and verify a known legacy flow on its exact candidate with the version-2 policy hash in the retained receipt. When rolling back to a release with version-1 support, the installer's atomic `current` switch and restart select the retained `parity.json` automatically. Verify its hash, read back the restored release revision and verify the legacy flow again with the version-1 policy hash. If registration accidentally replaced `parity.json`, stop the service and atomically restore the saved version-1 bytes before activating the older release. A deployment or a fresh provider probe does not establish that any candidate check succeeded.

### Renderer outage and check conclusion

A renderer outage is only a failed isolated-renderer job (probe, render, compare, incomplete capture matrix) or a signed-release or host pin mismatch. The real error goes into `visualParityReason`. A visual candidate then concludes `action_required` with that reason, and Fleet's observe operation accepts that state. Anything else keeps its handling:

Tests are in `tests/ui/`: `renderer-state` (RS), `design-verifier` (DV). Each row has at least one test that fails on the code before T-FLT-1119.

| Cause | Class | Check conclusion | Reason | Test |
|---|---|---|---|---|
| Probe fails (for example a pin mismatch) | renderer outage | `action_required` | `Visual parity is unavailable: <probe error>` | RS "the real probe error reaches the status reason…", RS "a signed-release mismatch from the probe…", DV "the verifier gives each original head…" (`down`) |
| Render, compare or probe job fails | renderer outage | `action_required` | `Visual parity is unavailable: <job error>` | RS "failure table: only a failed renderer job is an outage", RS "provider can proceed while one probe waits…" |
| Render or compare reply is unreadable or incomplete (capture matrix, route observations, PNG, image journey, pixel count or bounds) | renderer outage | `action_required` | same | RS "malformed render and compare replies…", RS "incomplete render frames and comparison replies…" |
| Outage, but the change maps to no visual case | not visual | `success` (nonvisual) | unchanged | DV "the verifier gives each original head…" (`nonvisualDown`) |
| Renderer busy | wait | pending | `Protected renderer is busy. The renderer will retry.` | RS "failure table: only a failed renderer job is an outage" |
| Fleet evidence 503, timeout or decoding error | not an outage | pending (unknown) | `Protected verification could not confirm provider or local evidence` | DV "the verifier gives each original head…" (`fleetDown`), RS "a Fleet failure during measure leaves a healthy renderer…" |
| Git, input or archive error | not an outage | pending (unknown) | same | DV "the verifier gives each original head…" (`gitDown`), RS "a Fleet or Git failure during measure is not reclassified…" |
| Build job error | not an outage | unchanged | unchanged | RS "failure table: only a failed renderer job is an outage" |
| Pixels differ, route or selection blocked | design finding | `failure` | the finding | RS "failure table…" (blocked passes through), DV "the verifier gives each original head…" (`stale`) |
| Renderer unavailable for 30 minutes | Fleet problem (Live) | unchanged | the renderer reason | RS "the provider heartbeat carries the renderer failure…", RS "an unavailable renderer stalls the alert…" |

`status.json` records `visualParitySince` while the renderer is unavailable, and the provider heartbeat to Fleet carries it as `paritySince` with `parityReason`. After 30 minutes Fleet opens the problem `problem:design-verifier:visual-parity` naming the reason (Live status pill); a heartbeat with the renderer back clears it. The verifier also sets `visualParityStalled: true` and writes a journal error line starting with `<3>ALERT`.
