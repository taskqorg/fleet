# Executor delivery

How executor files are built in CI, published and fetched by a host. Language and port order: [stack](fleet-stack.md).

## Build

- `release.yml` job `build` packs the release tarballs after the merge for linux/amd64 and darwin/arm64 with `deploy/build-release.sh` (`CGO_ENABLED=0`, `-trimpath`, each binary checked static) into the workflow artifact `release` with `SHA256SUMS` ([checks per change](fleet-delivery-pipeline.md#checks-per-change)); those are the bytes the release signs. The Linux binaries are static, so there is no glibc requirement.
- Pull requests and the merge queue build no tarballs.
- Releases: A host runs a release from GitHub Releases, published by `.github/workflows/release.yml` on a `v*` tag; each tarball carries the executor, the gateway, the coordinator and `fleet-update` ([self-update](fleet-self-update.md)).
- PDS18 is amd64 ([PDS Codex environment](../pds-codex-environment.md)); the Mac is arm64. WSL uses the Linux file. Windows without WSL is not a target; a Windows executor is not built.

## Publication and trust

- GitHub Releases are lasting and public. `SHA256SUMS` is signed with the release key (Ed25519); `fleet-update` checks the signature against its compiled-in public key, then each tarball's SHA-256. The release also carries GitHub build provenance (`provenance.sigstore.jsonl`, `gh attestation verify`).
- macOS files are not Developer ID signed or notarized. No signing identity and no automatic quarantine removal are added. Not built: signing.

## Fetch and update

Every host updates itself with `fleet-update` ([self-update](fleet-self-update.md)); the first install downloads a release by hand ([deploy runbook](../../deploy/README.md#first-install-pds18-the-owners-mac-wsl)).

## Exact-release replay

Problems duty can use retained replay evidence from its authorized execution or from the project's executor release replay workflow. Pin the installed release tag and full commit from the delivery observation. Replay verifies the published platform archive with the updater's signature and digest checks and requires its signed release metadata to match both pins. The evidence names the actual replay environment separately from the executor that originally installed the release.

Run scope checks only in a project-authorized disposable Linux VM or disposable Windows VM running WSL2, with a non-root systemd user manager and cgroup v2 memory controls. Windows uses the Linux archive, but its evidence must come from the WSL environment and report Fleet's `win32` placement. The replay uses a fresh home and state directory, an authenticated loopback coordinator, a fixed script and a bounded worker allocation. It never registers the replay host with Fleet or changes a service installation or swap setting. On WSL the swap observation is from the WSL kernel.

Retain the replay record with the task, including the independently observed installation it refers to. A passing scope replay includes a successful startup poll and matching update signal, the exact release and platform in the command poll, the script's observed scope controls and the executor's failed receipt with reason `out of memory`, plus matching before and after swap configuration from the same kernel. Each configuration sample also records each device's measured `/proc/swaps` usage in KiB. The script records the worker cgroup's swap usage in bytes after touching its first memory block. Host usage can vary independently of this scope. This exercises the executor's scope-local classification through its normal script worker path. The coordinator's agent-run retry policy is outside the replay. Missing provenance, permission, platform or observations stay explicit gaps. A replay does not establish historical startup on the production executor.

For Linux, dispatch **Executor release replay** in the Fleet repository with those pins. The disposable GitHub-hosted job exposes the JSON in the public **Executor replay evidence** annotation on the workflow run summary and uploads the same record as `executor-release-replay-linux`. Match the run's verifier revision and the record's replay pins, link the run and save the JSON on the task. A workflow run proves only the platform it exercised.

The disposable VM provisioner writes its current `/proc/sys/kernel/random/boot_id` to the root-owned `/run/fleet-executor-replay` file with mode `0444`. This is the runtime permit for pressure and belongs only to that authorized disposable environment and boot. The Linux workflow sets it up within its own runner. A missing, stale or writable permit leaves pressure unavailable.

On an authorized disposable Windows WSL2 environment with this permit, run the installed verifier as the disposable user with a working systemd user manager:

```sh
fleet-update replay-executor disposable '<vTAG>' '<full-commit>' win32 > executor-replay.json
```

Use `startup` for an authorized isolated environment whose systemd user bus is unavailable or where pressure is outside the grant. It runs the verified executable with a private user bus address, serves no work commands and returns `startup_verified` after the startup signal and matching command poll.

Use `verify-artifact` instead of `disposable` for signature, digest and revision readback alone. This mode executes no archived binary and returns `artifact_verified`. Only `passed` from the disposable run establishes the scope observations. Retain the JSON even on failure.
