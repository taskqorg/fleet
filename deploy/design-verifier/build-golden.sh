#!/bin/sh
# Build the offline golden guest of one signed release: build-golden.sh <stage> <base image> <out.qcow2>
# The guest installs the signed archive, the pinned runtime and the three guest units from a seed ISO, then powers off.
# A failed provisioning step leaves the guest running, so the timeout fails the build: nothing is published.
# Needs qemu-system-x86_64, qemu-img and genisoimage. Qualify the result with repin.sh --check and the protected probe.
# The guest is built on the machine and firmware the broker boots it with (vm-broker.py: pc, SeaBIOS bios-256k.bin).
set -eu
stage=$1 base=$2 out=$3
bios=${BIOS:-/usr/share/seabios/bios-256k.bin}
runtime=${RUNTIME_DIR:-/opt/fleet-design-renderer/rootfs/opt/fleet-design-runtime}
for tool in node qemu-system-x86_64 qemu-img genisoimage timeout tar; do
  command -v "$tool" >/dev/null 2>&1 || { echo "build-golden.sh needs $tool, which is not on PATH" >&2; exit 1; }
done
version=$(node -e 'const v = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).version;
if (typeof v !== "string" || !v) process.exit(1); console.log(v);' "$stage/release.json") ||
  { echo "$stage/release.json names no version" >&2; exit 1; }
mkdir -p "$(dirname "$out")"
work=$(mktemp -d /var/tmp/golden.XXXXXX)
trap 'rm -rf "$work"' EXIT
cp "$stage/fleet-$version-linux-amd64.tgz" "$work/release.tgz"
tar -C "$runtime" -cf "$work/runtime.tar" .
cat >"$work/meta-data" <<META
instance-id: golden-$version
META
cat >"$work/user-data" <<USER
#cloud-config
users: []
runcmd:
  - |
    set -e
    mkdir -p /seed /opt/fleet-design-verifier/releases/v$version /opt/fleet-design-runtime
    mount -o ro /dev/disk/by-label/cidata /seed
    tar -xzf /seed/release.tgz -C /opt/fleet-design-verifier/releases/v$version
    tar -xf /seed/runtime.tar -C /opt/fleet-design-runtime
    ln -sfn /opt/fleet-design-verifier/releases/v$version /opt/fleet-design-verifier/current
    groupadd -g 990 fleet-render-worker
    useradd -u 990 -g 990 -M -s /usr/sbin/nologin fleet-render-worker
    cp /opt/fleet-design-verifier/current/deploy/design-verifier/fleet-design-vm-guest.service /etc/systemd/system/
    cp /opt/fleet-design-verifier/current/deploy/design-verifier/fleet-design-vm-worker.service /opt/fleet-design-verifier/current/deploy/design-verifier/fleet-design-vm-worker.socket /etc/systemd/system/
    install -D /opt/fleet-design-verifier/current/deploy/design-verifier/fleet-design-vm-guest-capture.conf /etc/systemd/system/fleet-design-vm-guest.service.d/capture.conf
    install -D /opt/fleet-design-verifier/current/deploy/design-verifier/fleet-design-vm-worker-capture.conf /etc/systemd/system/fleet-design-vm-worker.service.d/capture.conf
    cp /opt/fleet-design-verifier/current/deploy/design-verifier/fleet-design-vm-worker-capture-tmpfiles.conf /etc/tmpfiles.d/
    systemctl enable fleet-design-vm-guest.service
    sync
    echo GOLDEN-PROVISIONED-OK > /dev/ttyS0
    poweroff
USER
genisoimage -quiet -output "$work/seed.iso" -volid cidata -joliet -rock "$work/user-data" "$work/meta-data" "$work/release.tgz" "$work/runtime.tar"
qemu-img create -q -f qcow2 -F qcow2 -b "$base" "$work/overlay.qcow2"
timeout 1800 qemu-system-x86_64 -machine pc,accel=kvm -bios "$bios" -cpu host -smp 4 -m 4096 -display none -no-reboot -nic none -serial "file:$work/console.log" \
  -drive "file=$work/overlay.qcow2,if=virtio,format=qcow2" -drive "file=$work/seed.iso,media=cdrom,readonly=on"
# Clean QEMU exit alone is not success: the guest must report completed provisioning on its console.
grep -q GOLDEN-PROVISIONED-OK "$work/console.log"
# A standalone image: the broker refuses a backing file.
qemu-img convert -O qcow2 "$work/overlay.qcow2" "$out.new"
mv -f "$out.new" "$out"
