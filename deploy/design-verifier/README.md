# Fleet design verifier

Install this service independently of candidate CI, on a protected Linux systemd host with Git, OpenSSL 3, and the Fleet release tool store at `/opt/fleet-agent/releases/tools` (filled by the Fleet agent release). The service runs the release-pinned Node from that store, not the system `/usr/bin/node`, which stays for Fleet code mode. The installer requires the operator's administrative account. The verifier uses a private systemd state directory and runs as the static service user `fleet-render`. It polls GitHub for open PRs targeting `main` and temporary merge queue branches, reads the exact Git objects in a bare repository, and runs only released code.

The service reports provider readiness independently of isolated renderer readiness. Leave the repository's existing rules in effect while qualifying the visual path. See the [design approval contract](../../docs/designs/fleet-delivery-pipeline.md#design-approval) for cutover requirements.

## Host renderer backend (default)

The default backend renders on the host, with no VM, no container, no OCI base image, no Podman and no KVM. `fleet-design-verifier.service` sets `FLEET_DESIGN_RENDERER_BACKEND=host` and runs as the static service user `fleet-render` (not `DynamicUser`). `install-host-renderer.sh` creates that user; the host decision in the tight repository records it.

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

**Scope.** The host backend serves the probe, the parity flow and, through the host capture service below, signed designer capture. The VM units, `vm-broker.py` and the OCI-rootfs renderer stay until the VM removal task (T-FLT-1207), which starts only after the host capture acceptance below. `host-payload.json` binds every file of the tool payloads and scripts byte for byte (T-FLT-1217).

### Host capture (T-FLT-1210, owner decision Q-FLT-2034)

`fleet-design-host-capture.socket` listens on the same path and group as the VM capture socket (`/run/fleet-design-capture/broker.sock`, `root:fleet-design-capture-client` 0660, directory 0710), so the executor client is unchanged. Systemd starts `fleet-design-host-capture.service` as `fleet-render` on a connection. `host-capture.py` runs the unchanged wire protocol and the unchanged permit check, spent-permit ledger and receipt check of `vm-capture.py` / `vm-capture-host.py` (same signed request, `FDCA`, `FDB1`, `FDC1`, `FDR1`, `FDE1`, no weaker check). Only the runner differs: it writes the four admitted inputs to a 0700 job directory and runs `designer.mjs capture-job` with `FLEET_DESIGN_RENDERER_BACKEND=host`, so every build, render and compare job of the capture runs in bwrap over the host (read-only binds, no network, own scratch tmpfs, Chromium's sandbox on, pins checked per job). The designer's Node orchestration runs under the unit, not in a second bwrap (inside a single-uid user namespace root-owned release files read as `nobody` and fail its root-ownership trust checks); the Git and tar source import of the uploaded bundle runs in bwrap like the render jobs. A client that disconnects cancels the designer (its process group is killed). The unit bounds it: `MemoryMax=2G`, `MemorySwapMax=0`, `TasksMax=256`, `CPUQuota=200%`, `PrivateNetwork=yes`, empty capability set, `NoNewPrivileges`, `ProtectSystem=strict`, and its own 256 MiB `TemporaryFileSystem=/tmp` that holds the designer's 0700 scratch directory (`designer-allocation.mjs` checks it on the host backend).

Differences from the VM broker, each deliberate:
- The ledger lives in `/var/lib/fleet-design-capture/capture-permits.sqlite3` (the unit's state directory, `fleet-render` 0700) and keeps the same clock high-water mark.
- The launch manifest is `/etc/fleet-design-capture/launch.json` (`{"version":1,"releaseCommit":"<40 hex>"}`, root-owned). Its sha256 is `launchSha256` of the signed installation; the manifest commit and the installed release's `release.json` commit must equal the signed producer commit. There is no golden or firmware.
- The operator file is `/etc/fleet-design-capture/capture.json` (root-owned, same fields as the VM `capture.json`). `runtime` is the host runtime evidence printed by `host-capture-identity.mjs`; the coordinator's capture installation carries the same `launchSha256` and `runtime`. A receipt with another runtime is refused (`FDE1` code 4).
- After a job nothing but the service may remain in its cgroup; a survivor keeps `run.fence.*` in the state directory, the service exits, and the next start refuses until an operator reviews it.

Access: root owns the socket, so the executor sees a root server peer. The running executor has no `fleet-design-capture-client` group, so its account gets an ACL on the directory and the socket from `/etc/tmpfiles.d/fleet-design-host-capture.conf`. The socket unit applies the ACL after every start, because each start makes a new socket file.

The verifier runs as the same user, so the capture unit has its own PID namespace (`PrivatePIDs=yes`) and cannot reach the verifier's credentials, state or configuration (`InaccessiblePaths`).

**Release.** `build-release.sh` makes `host-payload.json` from the pinned archives and fails without it; `verify-release.sh` checks it against the pins and the shipped scripts. On a host without the file the backend refuses every job with `the release host-payload.json is absent or unreadable`, and `host-capture-admin.py` refuses to start. No release before the one that adds `host-capture-admin.py` holds the file: do not install such a release on a host that uses the host backend.

**Install on PDS18.** All steps run as root. `host-capture-admin.py` is the only operator tool; Node and the renderer in it run as `fleet-render`. The order is fixed: `install` refuses until `qualify` has passed for the same release, and the VM path serves captures until then.

```sh
# 1. Install the signed release (next section, up to and including its install.sh).
admin=/opt/fleet-design-verifier/current/deploy/design-verifier/host-capture-admin.py
"$admin" check      # 2. dry run: preconditions, each file with its diff, each unit state; writes nothing
"$admin" qualify    # 3. acceptance next to the live VM path; must end with "PASS: host capture qualified"
"$admin" install    # 4. backup, then cutover; restores the backup by itself when a step fails
"$admin" verify     # 5. installed files equal this release, live socket, connection as the executor account, forged permit refused
"$admin" rollback   # only to go back: restores the files and unit states saved by the last install
```

A lost terminal or a stop signal ends in the same restore as a failed step. After a power loss or a kill during `install`, run `rollback`; `install` refuses until then. After more than one `install`, plain `rollback` restores the earlier host pin. To go back to the VM path, name the backup of the first install: `"$admin" rollback /var/backups/fleet-design-capture/<first>`. When the restored pin names another release, `rollback` says so; run `install.sh` of that release next.

Step 1 replaces the verifier release that the VM broker's pin names. The VM pin follows only with `repin.sh`, so read the coordinator's pin-drift Problem as expected between steps 1 and 4.

What each command does with root:
- `qualify` creates a throwaway key pair, a configuration under `/run/fleet-capture-qualify.*`, two transient units in `/run/systemd/system` made from the release units (only the socket path, state directory and names differ) and the state directory `/var/lib/fleet-design-host-capture-qualify`. It removes all of them at the end and writes `/etc/fleet-design-capture/qualified.json`. It never reads the coordinator's signing key. The checks: the stock probe; two signed captures whose archive members are byte-identical (`handoff.json` is left out, because it names the execution); a replayed permit, a permit of another key, a permit for another request and a valid permit from another account, all refused; no Chromium process with `--no-sandbox` and every renderer under seccomp, in a namespace below the browser's and under the AppArmor profile; `MemoryPeak` at most 2 GiB with no OOM kill.
- `install` saves the files and unit states to `/var/backups/fleet-design-capture/<time>`. It writes `/etc/fleet-design-capture/repin-retired`, disables `fleet-design-repin.timer`, stops a running re-pin and takes the re-pin lock, so no re-pin can move `current` again (`repin.sh`, its unit and `install.sh` all honour the marker). It writes `launch.json`, `capture.json`, the tmpfiles entry and the two units, removes `fleet-design-vm.service.d/capture.conf`, disables `fleet-design-capture.socket`, restarts the VM broker without it, and starts the host socket. After the executor account can connect, it writes `capture-installation.json`; the coordinator reads that file before the VM one on every use, so it signs for the host from that moment, without a restart.
- `capture.json` keeps the public key that the VM broker pins. Set `FLEET_CAPTURE_PUBLIC_KEY` to use another one, and `FLEET_CAPTURE_CLIENT` when the executor account is not `fleet-agent`.

After every later release run its `install.sh`, then `qualify`, `install` and `verify` again: the pin names one release, and captures are refused until then. `qualified.json` holds the last passed release and its peak memory. The VM removal (T-FLT-1207) starts only after `verify` and one real capture through the coordinator have passed on PDS18.

Creating `fleet-render` and the font, bwrap and AppArmor setup stay in `install-host-renderer.sh`. Tests: `tests/ui/host-capture.test.py` covers the permit, ledger, refusal and rollback paths.

**Check on a host.**

```sh
node=$(sed -n 's/^ExecStart=\([^ ]*\) .*/\1/p' deploy/design-verifier/fleet-design-verifier.service)
systemd-run --quiet --wait --pipe -p User=fleet-render -p NoNewPrivileges=yes \
  -p 'RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK' \
  -E FLEET_DESIGN_RENDERER_BACKEND=host "$node" "$(pwd -P)/deploy/design-verifier/renderer-probe.mjs"
```

Then read `/var/lib/fleet-design-verifier/status.json` as described below. Two consecutive parity runs of one scenario must give byte-identical PNGs: the per-frame `actualSha256` values of the two receipts are equal (`originalSha256` comes from the selected reference and proves nothing about the render).

**Parity references.** `/etc/fleet-design-verifier/parity-v2.json` keeps its format. Its references were taken on the VM backend; re-take them on the host backend with the parity flow below and list every difference from the VM references in the task. The host backend renders with the system's font stack (above) instead of the OCI image, so the first re-take may differ at glyph edges.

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

   `install-host-renderer.sh` is idempotent. It creates the static user `fleet-render` when it is missing, checks that the release-pinned Node is in the release tool store and that every package of `host-fonts.json` is installed at its pinned version, copies `/usr/bin/bwrap` to `/opt/fleet-design-host/bin/bwrap` (`root:fleet-render`, 0750) when it differs, installs `/etc/apparmor.d/fleet-design-bwrap` when it differs and reloads it with `apparmor_parser -r` on every run, and installs the toolchain and `/opt/fleet-design-host/runtime.json` when the lock changed. A missing font package fails with its name and pinned version; install it with `apt-get install <package>=<version>` and run the script again. Run the script again after an apt upgrade of `bubblewrap`, so the copy follows the system package. Check the profile with `grep fleet-design /sys/kernel/security/apparmor/profiles`: both `fleet-design-bwrap (enforce)` and `fleet-design-sandbox (enforce)`. `install.sh` installs the unit (`User=fleet-render`, `FLEET_DESIGN_RENDERER_BACKEND=host`, the pinned Node), switches `current` and restarts the service. With the host backend the VM configuration's release pin (`check-pin.mjs`) does not hold the switch, because the host backend never reads it.

   On a host that ran the VM backend before, remove the verifier drop-in `fleet-design-verifier.service.d/vm-identity.conf` before `install.sh`: the host backend needs no VM socket group. The broker units and the VM stay until the VM removal task retires them.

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

## Provision the isolated renderer

The release includes `install-renderer.sh`, two bundled controller entry points, the pinned build input manifest, the release's frozen npm inputs, and the static PNG comparator on Linux amd64. Use the same signed release for the coordinator's evidence operation and the protected issuer. The current verifier's Fleet identity and GitHub App credentials are sufficient.

1. Provision `bubblewrap` on the protected Linux host. Enable unprivileged user namespaces for this runtime and Chromium's sandbox according to the host's local security policy. The renderer refuses to start if either namespace boundary cannot be established.
2. Preload an approved Linux amd64 OCI base by digest into the root Podman store. It must be a clean OS image with GNU tar, glibc, fontconfig, the Chromium shared libraries and the font inventory of the designer's renderer. Image provenance and fonts are operator inputs. The installer does not start an OCI container. It exports its filesystem, installs Node, Playwright and Chromium from the signed Fleet pins, and populates a frozen npm dependency tree with lifecycle scripts disabled. Host tools used in this preparation are Podman, jq, curl, GNU tar, unzip, corepack and runuser.
3. Run from the newly verified release directory as root. Replace the image reference with the exact approved one already in the root store. On upgrades with the same runtime inputs reuse the existing rootfs. To replace it, stop the service and move the previous rootfs to a private rollback location first.

   ```sh
   systemctl stop fleet-design-verifier.service
   sh deploy/design-verifier/install-renderer.sh 'REGISTRY/IMAGE@sha256:BASE_IMAGE_DIGEST'
   systemd-run --quiet --wait --pipe -p DynamicUser=yes -p NoNewPrivileges=yes \
     /usr/bin/node "$(pwd -P)/deploy/design-verifier/renderer-probe.mjs"
   sh deploy/design-verifier/install.sh
   ```

The installer prepares the empty fixed `/trusted` directory and `/trusted-compare` file inside the renderer rootfs before it becomes read-only. For a rootfs installed by an earlier release, stop the verifier first and run the signed release's `deploy/design-verifier/prepare-renderer-mounts.sh /opt/fleet-design-renderer/rootfs` as the operator, then repeat the stock probe. The helper refuses symlinks and incompatible existing targets; it does not replace the image or alter any credentials.

The OCI-rootfs bwrap renderer and the VM backend stay in code until the VM removal task and are selected only when `FLEET_DESIGN_RENDERER_BACKEND` is not `host`; the unit sets `host`. The OCI-rootfs bwrap renderer is the fallback. The optional [protected VM backend](VM-PROTOCOL.md) requires a separately qualified root-managed broker socket, immutable launch manifest and protected configuration. A missing configuration uses the existing local backend; a present but invalid configuration fails closed. Installing the configuration, granting the socket and enabling visual work require the independent VM integration and exact-head qualification; a signed package or protocol fixture test alone does not qualify them. The optional release files `fleet-design-verifier-vm.conf` and `fleet-design-vm-tmpfiles.conf` provide the scoped verifier group and a traversable `root:fleet-design-vm-client` socket directory. An operator installs them only after creating the dedicated static group with no account members and after qualifying the broker, manifest and guest; do not install either for the default local renderer. The socket's `DirectoryMode` alone does not set its parent group. Verify the group, directory and socket ownership/modes and denial for unrelated processes, including after verifier restart, before treating the binding as authorized.

The signed Linux bundle contains `fleet-design-vm.socket`, `fleet-design-vm.service`, `vm-broker.py`, `vm-preflight.py`, `fleet-design-vm-guest.service`, `vm-guest.py`, `vm-guest-worker.py`, the bundled `vm-guest-worker.mjs`, and `fleet-design-vm-worker.socket` and `fleet-design-vm-worker.service`. Install the signed `vm-capture.py` next to the host broker and guest supervisor. For a separately approved installation, the operator stages the broker and preflight scripts as root-owned files in `/opt/fleet-render-vm/bin`, installs the socket and service under `/etc/systemd/system`, and supplies the separately reviewed golden, root-owned `/opt/fleet-render-vm/bin/launch.json`, bounded state filesystem and public-digest `/etc/fleet-render-vm/image.env`. The broker's launch manifest fields are `version`, `goldenSha256`, `biosSha256`, `releaseSha256`, `guestWorkerSha256`, `runtimeSha256` and `releaseCommit`. The operator must establish that the approved golden actually contains the verified signed release, guest worker and runtime named by that manifest; the broker verifies the golden and firmware bytes but does not inspect a guest filesystem. The verifier's protected VM config pins the exact manifest bytes and signed release/runtime; the guest probe reports its root-owned worker and runtime digests for comparison. This is a consistency check, not independent guest attestation. Install the three guest units together inside the reviewed golden. Enable only the supervisor. Its boot dependencies create a root-only Unix socket and start the fixed worker directly as `fleet-render-worker`. The supervisor reports ready after the worker handshake. It sends one validated protected operation and payload or selects the fixed capture staging paths. PID 1 powers off the guest when the supervisor finishes. The three units and their signed entrypoints must be qualified together. These operator steps are not performed by the ordinary verifier installer and must not be automated or enabled before qualification.

After startup, read `/var/lib/fleet-design-verifier/status.json`. Require `provider: "ready"`, `fleetEvidence: "ready"`, `visualParity: "ready"` and the expected release revision. The probe launches sandboxed Chromium and loads a page on the new network namespace's loopback. This is runtime readiness. A candidate qualifies only when its own App check and retained receipt confirm parity.

Each job starts without inherited environment or directory access. It gets a read-only rootfs and protected helpers, a fresh user, mount, PID and network namespace, and bounded scratch mounts under a watchdog and the service cgroup. Git archives enter the build guest over standard input after file types, paths and export attributes have been checked. Build and browser guests have separate writable filesystems. The browser gets only the normal `app/build.mjs` outputs and synthetic operation fixtures. The comparator runs in a third guest with only the two PNGs. Production data, tokens, cookies, verifier state and control sockets stay outside all three guests. The installer and protected service users never share a writable toolchain with a candidate.

## Re-pin to a new release

One procedure, run as root on PDS18 after each release; the timer `fleet-design-repin.timer` runs it every 10 minutes and it does nothing while the pin is current. It needs node, tar, gzip, flock, git and systemctl, and names a missing tool before doing anything; JSON is read with node, not jq.

```sh
/opt/fleet-design-verifier/current/deploy/design-verifier/repin.sh --check   # writes nothing; exit 1 = the pin differs
/opt/fleet-design-verifier/current/deploy/design-verifier/repin.sh           # re-pin
```

1. The updater stages the deployed release's signed archive under `<state>/renderer/<archive sha>/` (see Fleet qualification target).
2. `repin.sh` verifies the Ed25519 signature of `SHA256SUMS` and the archive digest, then extracts `./deploy/design-verifier/repin.sh`, `repin.mjs` and `build-golden.sh` from that signed archive exactly as the release ships them and runs them. A missing member or a failed check stops the run with an error; it never falls back to the installed scripts, and `--check` takes the same path.
3. Staging changes nothing the broker, the verifier or the coordinator reads. Only one re-pin runs at a time: a second run (timer or manual) finds the kernel lock `/run/fleet-design-repin.lock` held and exits 75. The release is extracted under `/opt/fleet-design-verifier/releases/v<version>`. A golden is built offline by `build-golden.sh` when `/var/lib/fleet-render-vm-golden/<version>.qcow2` is missing, on the machine (`pc`) and firmware (SeaBIOS `bios-256k.bin`, or `BIOS`) the broker boots it with; the output directory is created. The golden and the signed broker files are copied next to their targets as `.next`, and `repin.mjs` computes every hash itself (golden, firmware, archive, guest worker, runtime, base bundle, launch manifest) into `/etc/fleet-render-vm/repin.next/`. A failed build or staging step leaves the old broker files, `launch.json`, golden and `current` exactly as they were.
4. Drain: `repin.sh` creates `/var/lib/fleet-render-vm/repin-drain`. The broker then admits no new job (a capture gets `FDB1`, the updater's probe and the stock probe get `FVBU`) and marks the job it runs in `work/job-active` until it settles. `repin.sh` waits up to `DRAIN_WAIT` seconds (300) for that marker, once per run; a job that runs longer lifts the drain and exits 75, and the timer retries. Each such run is counted in `/etc/fleet-render-vm/repin-blocked.json`; after 3 in a row, or 30 minutes, the coordinator opens the Problem `problem:design-verifier:repin-blocked`, and a completed re-pin removes the record. A job marker left by a broker that is not running does not hold the re-pin. The drain marker names its re-pin; TERM, INT and HUP lift it, and a marker whose re-pin is gone (the lock is free) is cleared by the next run.
5. Swap, all renames: `install.sh` switches `current`, then the broker files and golden, then `launch.json`, `capture.json`, `image.env`, `vm-backend.json` and last `capture-installation.json`. The idle broker and the verifier restart, `/etc/fleet-render-vm/repinned` records the release and the drain is lifted. Still under the lock, the re-pin prunes releases under `/opt/fleet-design-verifier/releases/` and goldens under `/var/lib/fleet-render-vm-golden/` to those of `current` and the previous pin (`/etc/fleet-render-vm/repin-previous`; on the first re-pin over a hand pin it is seeded from the release `current` ran before the swap), and never removes the golden the broker opens or the one `launch.json` pins. A step that fails leaves `--check` and the timer reporting drift until a retry completes the whole sequence; the coordinator needs no restart.
6. The capture base needs no hand edit: the signed Linux release carries `deploy/design-verifier/base.bundle`, the depth-one bundle of its commit made by `base-bundle.sh` during the release build and checked by `verify-release.sh`. The re-pin checks that its one head is the release commit and pins its path and SHA-256 in `capture-installation.json` (`baseBundle`). On the first capture the coordinator retains the bundle as the Fleet original `source-base-v<version>.bundle` after checking the digest, and reuses it after.

`--check` hashes the golden the broker actually opens, `/opt/fleet-render-vm/image.qcow2`. Digests are cached in `/var/cache/fleet-design-repin/hashes.json` by device, inode, size and mtime, so the timer hashes the multi-GiB golden once per change, not every 10 minutes; the swap renames the staged golden, so its digest carries over. `install.sh` installs and enables `fleet-design-repin.timer`. The first time, extract the release that carries these scripts under `/opt/fleet-design-verifier/releases/` and run its `deploy/design-verifier/repin.sh` directly (the old `current` has none). The re-pin refuses a runtime whose lock or tool versions differ from the release's `build-inputs.json` (reinstall the renderer first). The deployed release is the updater's `deployed-version` record of the last successful coordinator update, so a refused later release leaves the deployed one staged and re-pinned. The drift Problem serves operators of the protected verifier path; it is independent of the owner-selection design flow.

Configure `/etc/fleet-render-vm/repin.env` once with `CLIENT_UID`, `PUBLIC_KEY` (the capture signing public key), `BASE_IMAGE` (the cloud image goldens are built on) and optionally `BIOS` and `STATE`. Nothing in it names a release. The coordinator opens the Problem `problem:design-verifier:pin-drift` when the pinned release is neither the deployed release nor the one before it. `build-golden.sh` is not qualified on hardware by its tests: after the first run, qualify the golden with the protected stock probe and one signed capture as described above.

## Capture app originals in a designer execution

The `pack` command runs in the Fleet Design preset's existing sandbox. Run `capture-job`, `capture`, `replay` and `compare` only in a separate credential-free Linux amd64 VM with no designer shell, no other execution under the importer uid and no designer access to its private storage. That VM must already have the approved renderer rootfs, bubblewrap, Chromium user namespaces and a bounded execution allocation. T-FLT-186 tracks integration proof of this separation; the CLI cannot establish it merely by creating a private directory. The caller must already run inside a unified cgroup with finite memory, PID and CPU limits; the CLI checks its actual cgroup before starting the renderer. Capture and replay also require `TMPDIR` to be a private, per-job tmpfs mount owned by the caller, mode 0700 and at most 256 MiB; the CLI verifies its mount and capacity before importing the Git bundle. Provision the mount outside the CLI and destroy it after the job. Use the `designer.mjs` from the signed Fleet release installed there. The same pinned rootfs supplies the app build, font inventory and browser used by protected rendering. Run one capture at a time. The command refuses other platforms.

Capture uses an explicit list of edited files and a self-contained base bundle from the project at the exact signed release commit. The signed Linux release carries it as `deploy/design-verifier/base.bundle` (`base-bundle.sh`), and the coordinator retains it as a Fleet result when the re-pin pins it (see Re-pin to a new release). The designer receives it as an input artifact. Use the authorized job boundary below to qualify the return path before offering new originals. Do not give the VM execution credentials or use another execution to retain the originals. The producer can create a bounded depth-one bundle from a trusted project checkout using `git init --bare`, then `git fetch --depth=1 --no-tags` of the signed commit into `refs/heads/release`, and `git bundle create ... refs/heads/release`. Verify the commit and its tree against the signed release before retaining the bundle. The importer declares that commit as the sole shallow boundary, verifies all included objects and signed build pins, and binds the base tree and bundle digest in the replay manifest. The base bundle may be at most 60 MiB; the complete retained source must fit the existing 64 MiB source limit. The pack step reads only the named allowed files and never invokes Git in the designer checkout. In the separate VM, the importer creates a private Git repository, checks the signed release commit and build pins, and does not access the designer checkout. Place private fixtures and outputs under `.egm/` and use invented data.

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

Rotate the signed guest and its exact broker and coordinator bindings through the protected procedure below. The originating Linux executor also needs the release that carries the updated replay validator. Read back the installed identities, then exercise `design_capture` through verified stage and artifact return from an authorized designer execution on one of the new routes. An owner offer still follows the normal sealing workflow.

### Host job contract

The current Fleet Design execution calls `design_capture` with a stable `requestId`:

Start the task-linked **Design** preset with the project's `designer` role mapped to `codex-designer`, under a person already authorized to direct work in Fleet. The dispatch tool list is derived from the director's operation grants. A machine PM grant does not include `design_capture` or `design_offer`. If the original turn ran under a machine director, use the supported person-directed Design launch with the existing project grant. The signed Linux origin must report staging readiness for the new execution.

1. Call `status` to read the configured release commit before packing. Save the packed `overlay.json` and exact `fixture.json` with the execution's existing artifact tool. Wait for those artifacts to be stored.
2. Call `start` with `overlayArtifactId` and `fixtureArtifactId`. Fleet resolves the current project role, session, task and running execution. An authorized designer can run on any signed native Linux executor that reports fresh staging readiness for that execution. The executor probes the same anonymous-file write, sync, close and link used for publication in the input directory recorded by the actual launch. The coordinator checks the origin's own authenticated report before registering the job, handing out the permit or granting archive access. It chooses the approved base bundle and the fixed `pds18-native` renderer. For a designer on PDS18, the renderer client also checks the input directory after broker admission and before sending the permit. For a separate origin, the destination stays on the originating executor and is checked there when publishing the returned archive. Expired pending captures are settled even while the broker is unavailable. A repeated request reads its existing job. A different request or changed input in that execution returns a conflict.
3. Use `status` while the job runs and `stage` after success. On a confirmed failure, both can return `result.failurePhase` from the child’s `process.closed` evidence. The fixed values are `guest_failed` for a guest-reported failure, `toolchain` if the capture worker could not run Git or tar, `guest_transport` for failure to obtain a valid guest result and clean shutdown, and `result_rejected` if the broker rejected the returned receipt or archive. A missing phase means no classified evidence reached Fleet. Stage verifies the terminal receipt, the exact archive, complete PNGs and the producer's replay grammar. It returns the archive ID, digest and verified file inventory. Retry with the same request ID or use `agent_tool_result` for a pending coordinator request. The same durable transfer retries interrupted reads.
4. In the originating designer execution, call `artifact_get` for the verified archive ID. The coordinator checks current authority and orders the read grant against cancellation, child execution stop and initial project membership revocation. A granted download may finish. A revocation committed first denies the read. The executor publishes the complete verified bytes atomically under a fresh input filename. Check the downloaded archive digest against the stage result, then extract and inspect the originals and save the source, recipes and original PNGs through that execution's ordinary artifact tool. The verified receipt and raw archive have no direct browser or project-wide download. Regular scene capture uses its existing tools.
5. Use `cancel` to stop the capture or revoke its pending return. Cancelling or ending the originating execution also fences return. A later turn has a different execution ID. No capture result by itself creates an owner offer.

Fleet reuses the durable script job envelope with a fixed capture discriminator. The executor selects the compiled host client directly. The job does not use the ordinary shell runner or MCP. The client stages only immutable artifact IDs owned by the designer or selected by the operator, verifies input sizes and SHA-256s, and sends bytes over the local broker socket. The broker starts the signed entry in the credential-free guest:

```sh
node "$FLEET_DESIGN_RELEASE/deploy/design-verifier/designer.mjs" capture-job \
  --job-input "$CAPTURE_PRIVATE_INPUT" --out "$CAPTURE_PRIVATE_OUTPUT"
```

The guest reads `request.json`, `base.bundle`, `overlay.json` and `fixture.json`. The request records the project, task, session, designer execution, separate host job, nonce, signed base and exact artifact hashes. The guest reconstructs the packaged source against the overlay before returning `capture.tar` and `receipt.json`. The outer archive starts with the handoff and includes the source archive, recipes and PNGs. The receipt records the request, release, runtime, reconstructed source, and archive digests. Fleet releases stage only after an authenticated terminal host receipt and stored outputs. The host closes or withholds partial outputs on failure or cancellation. The host client holds the output in bounded anonymous memory until the complete response and EOF. It follows the normal artifact verification continuation for a remote store without starting another multipart upload. The executor verifies the uploaded bytes as a stream without publishing a local copy. The first designer-readable archive is the download authorized by the coordinator.

### PDS18 broker binding

The re-pin writes the approved base bundle, signed producer, runtime and exact `launch.json` SHA-256 to `/etc/fleet-render-vm/capture-installation.json` (override: `FLEET_DESIGN_CAPTURE_INSTALLATION_FILE`). The coordinator reads that file on every use, so a new pin applies with no restart; a present but unreadable file is unconfigured. Without the file it falls back to the `FLEET_DESIGN_CAPTURE_INSTALLATION` JSON. The JSON fields are `host` (only `pds18-native`), either `baseBundle` (`path` and `sha256`, retained as an artifact on first use) or `baseArtifact` (an artifact ID), `producer`, `runtime` and `launchSha256`. Configure the private Ed25519 seed through `FLEET_DESIGN_CAPTURE_SIGNING_KEY_FILE` and install its public key in the broker. The seed file holds 32 bytes encoded as hex with no group or other permissions. The coordinator checks current designer authority immediately before signing. The permit signs the fixed purpose, host, job, request digest, installation digest and expiry. It travels only through authenticated host transport and the fixed broker client.

The executor advertises `design-capture-broker-v2` when the root-owned socket `/run/fleet-design-capture/broker.sock` is present. It checks the Linux server peer UID. The broker checks the pinned executor UID and the Ed25519 permit. It marks the job spent on the bounded volume before launch. That record survives restart and prevents replay after a wall-clock rollback.

An idle broker acknowledges capture with `FDCA`. A busy broker replies `FDB1` before receiving the permit. The client retries explicit busy every two seconds with the same job and unspent permit until admission, cancellation or the existing job or permit deadline. After admission a transport failure is terminal because the permit may have been spent. After `FDCA`, the client sends `FDC1` and five frames with big-endian 32-bit lengths. The host-only permit is at most 1 KiB. The four required guest files in order are `request.json` at most 8 KiB, `base.bundle` at most 60 MiB, `overlay.json` at most 3 MiB, and `fixture.json` at most 256 KiB. The request pins the other three files. The broker verifies the signed producer, runtime and launch-manifest binding before spending the permit or allocating a guest. No host paths cross the socket.

The broker verifies the approved golden and reuses T199's private virtio framing. The guest receives only the four files and runs the fixed signed capture. A disconnected client cancels the guest. Fleet's execution stop fences artifact return even when a stop races with a completed broker result.

The broker returns `FDR1` followed by the 32-bit receipt and archive lengths, exactly those bytes and EOF. The limits are 8 KiB and 100 MiB. A successful return requires matching release and runtime, guest shutdown, clean QEMU exit, virtio EOF and confirmation that the shared cgroup, scratch and durable fence were cleaned up.

#### Install from a verified release

1. Use one normal signed Fleet Linux amd64 release for host broker, executor, guest and coordinator. Verify the signed checksums using the existing Fleet release procedure before staging files. Keep the existing T199 bounded volume, KVM and cgroup checks. Both sockets share one broker and one VM allocation. Each keeps its own filesystem group and protocol.
2. In a fresh offline golden build, install the root-owned signed release and all three guest units from the protected VM procedure. Provision the unprivileged `fleet-render-worker` user and group with UID and GID 990 for the capture tmpfs. Install `fleet-design-vm-guest-capture.conf` as the supervisor's `capture.conf` drop-in, `fleet-design-vm-worker-capture.conf` as the worker's `capture.conf` drop-in, and `fleet-design-vm-worker-capture-tmpfiles.conf` under `/etc/tmpfiles.d/`. Enable only the supervisor. The static worker starts with a private network namespace, an empty capability bounding set, a finite cgroup and a fresh 256 MiB tmpfs. The guest permits `AF_NETLINK` for bubblewrap's loopback setup and has no NIC. The host broker keeps its Unix-only policy. Qualify the protected stock probe and capture in this same signed golden.
3. Power off and measure the golden. Establish that it contains the signed release, both worker entries, guest units and pinned runtime. Record the SHA-256s of the release archive, bootstrap worker, designer bundle, runtime and golden. Bind the golden, BIOS, release, worker and runtime with the existing T199 `launch.json` and image procedure. Approve the matching protected verifier launch identity separately before cutting over the shared golden.
4. With the broker drained and stopped, install `vm-broker.py`, `vm-preflight.py`, `vm-capture.py` and `vm-capture-host.py` as root-owned files in `/opt/fleet-render-vm/bin/`. Install `fleet-design-capture.socket` under `/etc/systemd/system/`, `fleet-design-vm-capture.conf` as `/etc/systemd/system/fleet-design-vm.service.d/capture.conf`, and `fleet-design-capture-tmpfiles.conf` under `/etc/tmpfiles.d/`. Create `fleet-design-capture-client` as a dedicated system group with only the PDS18 executor account as member. Refresh the executor's group membership during the approved cutover. The directory uses `root:fleet-design-capture-client` mode 0710 and the socket mode 0660. The protected verifier group and project-browser grants are separate.
5. Install root-owned `/opt/fleet-render-vm/bin/capture.json` with these fields. Use `version` (1), `host` (`pds18-native`), `clientUid` (executor UID), `publicKey` (the coordinator's 32-byte Ed25519 public key in lowercase hex), `launchSha256` (exact `launch.json` bytes), `producer` (signed `commit`, `version` and `target`), and `runtime` (`imageSha256`, `fontSha256`, `lockSha256`, `node`, `chromium` and `playwright`). Use the same producer, runtime and launch digest in the coordinator, together with its approved base artifact. Its private seed stays on the coordinator.
6. Run `systemd-analyze verify`, provision the directory with `systemd-tmpfiles --create /etc/tmpfiles.d/fleet-design-capture-tmpfiles.conf`, reload the manager and start the two socket units. Read back socket permissions, the effective shared broker cgroup and the live stock T199 probe under its protected identity. Confirm denial for an unrelated local account and rejection of an invalid permit from the executor account. A present socket reports capability. A signed capture round trip establishes readiness.

#### Qualify and roll back

Run `node --test tests/ui/vm-transport.test.mjs` from the installed release. Qualify one ordinary Fleet designer execution with invented fixtures. Check valid dispatch and same-execution stage and save. Reject permit replay. Cancel one owned test job and confirm QEMU, sockets and scratch disappear. Capture and replay the selected normal-route cells with the same signed release and inspect actual focus and scroll on return. Retain the signed release, terminal receipt, hashes and protected stock probe. Unconfirmed teardown retains the existing `run.fence.*` marker and blocks the next start. Use T199's operator clearance before restarting.

### Fleet qualification target

The proposed PDS18 updater target stages a fixed set of host and guest renderer components from a signed Fleet Linux amd64 release. Normal signed native rollout delivers the updater binary through its existing healthy-release copy. The existing protected rotation defines the required broker and golden checks. Production activation still needs a Fleet-managed cutover of the exact staged broker and independently qualified golden into that protected binding, plus the protected approval record. This target stages inputs and qualifies the resulting installation.

The updater reads no approval file: it builds the approval from the installed signed release and the launch manifest, and takes the release commit from the signed archive's `release.json`. Staging verifies that commit against the signed archive, retains the files and, once the re-pin below has written `launch.json`, runs the probe. Until then the receipt says `staged` with reason `approved_launch_not_observed`. A malformed signed archive is `refused` with reason `signed_stage_refused` for that release version, archive digest and launch digest; the updater downloads it once and logs the refusal once, and a new release or a changed launch manifest tries again. A failed download or signature fetch is retried and says `signed_stage_unavailable` or `signed_release_unavailable`. The target accepts no file path, command, account, socket or image selection.

The timer retains the signed archive, detached signature and allowlisted files under the updater's root-only state directory, keyed by archive digest. It verifies the complete inventory and each member against that archive before using a cached stage. It syncs the staged files and directory before publication and syncs the parent after the rename. A directory sync error stops qualification. A later tick clears its abandoned staging directory and verifies any published stage again. Later approvals preserve the prior staged bytes and running renderer. The approved cutover still owns the previous golden and launch manifest for rollback.

The current protected broker first checks the exact signed broker, launch manifest, golden and firmware on the live connection. Only after that confirmation does the updater durably claim the request and send a nonce-bound start. A legacy broker, missing socket or pre-dispatch refusal leaves the request available for retry. A changed tuple with the same request ID is refused. An uncertain claim or lost result stays unconfirmed. Reuse of a terminal request reads its historical receipt. Resolve uncertain teardown under the existing broker fence procedure before approving another request.

`design_renderer_readiness` reads the updater's typed receipt within project `fleet`; an agent read also requires an execution assigned to PDS18. `staged` means the signed payload is ready for the approved cutover. `checked` records the actual UID/GID, staging access, worker allocation, private scratch, and any Git and tar checks that ran. It includes confirmed VM teardown and the exact release and launch identity. An omitted Git or tar field means its prerequisites were unavailable. The timestamp identifies that particular probe. Capture and protected visual qualification retain their existing approvals and evidence.

For rollback, stop capture dispatch and drain the job. Disable and stop the capture socket, remove its broker drop-in and tmpfiles definition, and reload systemd. If the shared golden changed, restore the matching signed protected broker, golden and launch manifest together. Keep the spent-permit ledger and cleanup fences. Read back the protected socket and stock probe.

`source.tar` contains four regular files: `base.bundle`, `overlay.json`, `overlay.patch` and `replay.json`. The replay manifest retains the frozen fixture and clock, base and reconstructed trees, renderer and release identities and ordered original hashes. The recipe records the effective product and installed dependency input hashes. Verify the retained archive digest before unpacking its four named files into a fresh private directory. Replay uses the same signed renderer and exact base:

```sh
node "$FLEET_DESIGN_RELEASE/deploy/design-verifier/designer.mjs" replay \
  --base-bundle "$FLEET_INPUT_DIR/retained-source/base.bundle" --replay "$FLEET_INPUT_DIR/retained-source"
```

The admitted writer can apply the reviewed `overlay.patch` with `git apply --index --binary` on the recorded base. Carry the product overlay into delivery. The frozen fixture, clock and other replay data travel with the retained evidence. Fixtures and rendered application inputs must be deterministic; replay checks the resulting hashes and there is no random seed. Use `designer.mjs compare --before <capture-dir> --after <capture-dir>` to compare two complete captures of the same fixture on the same runtime. It verifies the PNG hashes and reports differing pixel counts and bounds using the existing comparator. Exit status 2 means a confirmed difference.

The protected issuer still requires a separately reviewed operator route and impact mapping for the exact selection. The designer-only Details click supplies originals. The protected verifier's own route and gesture policy determines which cases it can qualify.

Keep the full dependency pin list in each recipe. The released issuer and its matching build worker can carry identical pins once and encode a larger inventory for the existing 96 KiB transport. The worker checks each decoded file hash before the build. Install the matching signed controllers and worker together.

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

The renderer uses the fixed clock, UTC timezone and en-US locale of the recipe, the release-pinned headless Chromium, DPR 1, reduced motion, and a fresh browser context for each frame. It waits for the expected app route, landmark, fonts and two animation frames, then captures the whole viewport with animations disabled and the caret hidden. It compares decoded PNG color and alpha samples at 1440×900 and 390×844 in dark and light. There are no masks or pixel tolerances. A receipt records both PNG hashes, the rectangle enclosing the different pixels and the number of different pixels. Any differing pixel blocks. A browser or runtime change that changes pixels requires a confirmed matching runtime or new owner evidence.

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

A renderer outage is only a failed isolated-renderer job (probe, render, compare, incomplete capture matrix) or a signed-release or VM identity mismatch. The real error goes into `visualParityReason`. A visual candidate then concludes `action_required` with that reason, and Fleet's observe operation accepts that state. Anything else keeps its handling:

Tests are in `tests/ui/`: `renderer-state` (RS), `design-verifier` (DV), `design-verifier-pin` (PIN). Each row has at least one test that fails on the code before T-FLT-1119.

| Cause | Class | Check conclusion | Reason | Test |
|---|---|---|---|---|
| Probe fails (including `validateVMConfig`, for example a pinned release commit that differs from the deployed one) | renderer outage | `action_required` | `Visual parity is unavailable: <probe error>` | RS "the real probe error reaches the status reason…", RS "a signed-release mismatch from the probe…", DV "the verifier gives each original head…" (`down`) |
| Render, compare or probe job fails | renderer outage | `action_required` | `Visual parity is unavailable: <job error>` | RS "failure table: only a failed renderer job is an outage", RS "provider can proceed while one probe waits…" |
| Render or compare reply is unreadable or incomplete (capture matrix, route observations, PNG, image journey, pixel count or bounds) | renderer outage | `action_required` | same | RS "malformed render and compare replies…", RS "incomplete render frames and comparison replies…" |
| Outage, but the change maps to no visual case | not visual | `success` (nonvisual) | unchanged | DV "the verifier gives each original head…" (`nonvisualDown`) |
| VM busy | wait | pending | `Protected VM is busy. The renderer will retry.` | RS "failure table: only a failed renderer job is an outage" |
| Fleet evidence 503, timeout or decoding error | not an outage | pending (unknown) | `Protected verification could not confirm provider or local evidence` | DV "the verifier gives each original head…" (`fleetDown`), RS "a Fleet failure during measure leaves a healthy renderer…" |
| Git, input or archive error | not an outage | pending (unknown) | same | DV "the verifier gives each original head…" (`gitDown`), RS "a Fleet or Git failure during measure is not reclassified…" |
| Build job error | not an outage | unchanged | unchanged | RS "failure table: only a failed renderer job is an outage" |
| Pixels differ, route or selection blocked | design finding | `failure` | the finding | RS "failure table…" (blocked passes through), DV "the verifier gives each original head…" (`stale`) |
| Renderer unavailable for 30 minutes | Fleet problem (Live) | unchanged | the renderer reason | RS "the provider heartbeat carries the renderer failure…", RS "an unavailable renderer stalls the alert…" |
| `vm-backend.json` pins another release commit at install | refused switch | unchanged | `check-pin.mjs` message | PIN "the verifier does not switch current…" |

`status.json` records `visualParitySince` while the renderer is unavailable, and the provider heartbeat to Fleet carries it as `paritySince` with `parityReason`. After 30 minutes Fleet opens the problem `problem:design-verifier:visual-parity` naming the reason (Live status pill); a heartbeat with the renderer back clears it. The verifier also sets `visualParityStalled: true` and writes a journal error line starting with `<3>ALERT`.

`install.sh` refuses to switch `current` while `/etc/fleet-design-verifier/vm-backend.json` pins another release commit (`check-pin.mjs`). Re-qualify the golden guest and write the broker manifest and `vm-backend.json` for the new commit first; that step needs the owner's approval.
