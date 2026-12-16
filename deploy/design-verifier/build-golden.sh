#!/bin/sh
# Build the offline golden guest of one signed release: build-golden.sh <stage> <base image> <out.qcow2>
# The base is the previous golden (repin.sh passes the one the broker opens). Nothing boots, nothing is downloaded and
# no cloud-init runs: an overlay of the base is attached with qemu-nbd, its root is mounted on the host and this
# script installs the signed archive and the three guest units into it, then the overlay is converted to a standalone
# image. Every step is idempotent: a guest that already holds the worker user, the units or an older release is updated.
# The runtime inside the base is kept; set RUNTIME_DIR to an installed renderer's runtime to replace it.
# Also: build-golden.sh --extract <image> <path in guest> <dest>   copy one file out of an image (read-only).
# Needs qemu-img, qemu-nbd, mount, umount, tar and root. Qualify the result with repin.sh --check and the stock probe.
# The guest is the machine the broker boots (vm-broker.py: pc, SeaBIOS bios-256k.bin); this script never boots it.
set -eu
runtime=${RUNTIME_DIR:-}

mnt= dev= work=
# Always runs on exit: unmount, detach, remove the scratch directory.
cleanup() {
  if [ -n "$mnt" ] && mountpoint -q "$mnt" 2>/dev/null; then sync; umount "$mnt" || true; fi
  if [ -n "$dev" ]; then qemu-nbd --disconnect "$dev" >/dev/null 2>&1 || true; fi
  if [ -n "$mnt" ]; then rmdir "$mnt" 2>/dev/null || true; fi
  if [ -n "$work" ]; then rm -rf "$work"; fi
}
trap cleanup EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

# with_tree <image> <ro|rw> <function>: attach the image, mount its root, run the function with TREE set.
with_tree() {
  image=$1 mode=$2 fn=$3
  for tool in qemu-nbd mount umount modprobe mountpoint; do
    command -v "$tool" >/dev/null 2>&1 || { echo "build-golden.sh needs $tool, which is not on PATH" >&2; return 1; }
  done
  modprobe nbd max_part=16 || { echo 'build-golden.sh cannot load the nbd kernel module' >&2; return 1; }
  free=
  for n in 0 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
    [ -e "/sys/block/nbd$n/pid" ] || { free=/dev/nbd$n; break; }
  done
  [ -n "$free" ] || { echo 'no free /dev/nbdN device' >&2; return 1; }
  mnt=$(mktemp -d "${TMPDIR:-/var/tmp}/golden-mnt.XXXXXX")
  ro=; [ "$mode" = ro ] && ro=--read-only
  qemu-nbd --connect="$free" $ro "$image" >/dev/null
  dev=$free
  if command -v udevadm >/dev/null 2>&1; then udevadm settle; else sleep 1; fi
  mopt=rw; [ "$mode" = ro ] && mopt=ro
  for part in "$dev"p[0-9]* "$dev"; do
    [ -e "$part" ] || [ "$part" = "$dev" ] || continue
    for opt in "$mopt" "$mopt,nouuid"; do # nouuid: an XFS root with the host's own UUID
      mount -o "$opt" "$part" "$mnt" 2>/dev/null || continue
      for sub in "" /root; do # /root: a btrfs root subvolume
        if [ -f "$mnt$sub/etc/passwd" ] && [ -d "$mnt$sub/usr" ]; then
          TREE=$mnt$sub
          "$fn" # set -e stays active here: a failed step exits and the EXIT trap unmounts and detaches
          sync; umount "$mnt"; qemu-nbd --disconnect "$dev" >/dev/null; dev=
          return 0
        fi
      done
      umount "$mnt"
      break
    done
  done
  echo "no root filesystem found in $image" >&2
  return 1
}

# Copy one file out of the guest root, resolving every link inside the guest the way chroot would: an absolute link
# starts at the guest root, ".." stops at it, and nothing is read from the host. Names are passed as arguments, so a
# newline in a name survives. A missing file, a loop or a non-regular file fails.
extract_file() {
  node -e '
const fs = require("fs"), path = require("path");
const [root, src, dest] = process.argv.slice(1);
// A trailing slash means "." : it, like "." and "..", is only valid after a directory.
const parts = s => { const a = s.split("/").filter(Boolean); if (s.endsWith("/")) a.push("."); return a; };
let todo = parts(src), stack = [], hops = 0;
while (todo.length) {
  const c = todo.shift();
  if (c === "." || c === "..") {
    let d = false; try { d = fs.lstatSync(path.join(root, ...stack)).isDirectory(); } catch {}
    if (!d) { console.error(src + " does not resolve in the guest: " + c + " after a file"); process.exit(1); }
    if (c === "..") stack.pop();
    continue;
  }
  const cand = path.join(root, ...stack, c);
  let st; try { st = fs.lstatSync(cand); } catch (e) { console.error(src + " does not exist in the guest"); process.exit(1); }
  if (st.isSymbolicLink()) {
    if (++hops > 40) { console.error(src + " has too many links in the guest"); process.exit(1); }
    const t = fs.readlinkSync(cand);
    if (t.startsWith("/")) stack = [];
    todo = parts(t).concat(todo);
  } else stack.push(c);
}
const real = path.join(root, ...stack);
if (!fs.lstatSync(real).isFile()) { console.error(src + " is not a regular file in the guest"); process.exit(1); }
fs.copyFileSync(real, dest);' "$TREE" "$SRC" "$DEST"
}

provision() {
  R=$TREE
  rt=$R/opt/fleet-design-runtime
  if [ -n "$runtime" ]; then
    # Two steps, so a failing creating tar (a file changed while read) fails the build too.
    tar -C "$runtime" -cf "$work/runtime.tar" .
    rm -rf "$rt"; mkdir -p "$rt"; tar -C "$rt" -xf "$work/runtime.tar" --no-same-owner
  fi
  [ -f "$rt/runtime.json" ] || { echo "the guest holds no renderer runtime: missing $rt/runtime.json in $base (install the renderer or set RUNTIME_DIR)" >&2; return 1; }
  rels=$R/opt/fleet-design-verifier/releases
  mkdir -p "$rels"
  for old in "$rels"/v*; do [ -e "$old" ] && rm -rf "$old"; done
  mkdir -p "$rels/v$version"
  tar -xzf "$work/release.tgz" -C "$rels/v$version" --no-same-owner
  ln -sfn "/opt/fleet-design-verifier/releases/v$version" "$R/opt/fleet-design-verifier/current"
  # -o: gid 990 may already belong to another group in the guest; the units name this group and need the number 990.
  grep -q '^fleet-render-worker:' "$R/etc/group" || groupadd --root "$R" -o -g 990 fleet-render-worker
  grep -q '^fleet-render-worker:' "$R/etc/passwd" || useradd --root "$R" -u 990 -g fleet-render-worker -M -s /usr/sbin/nologin fleet-render-worker
  dv=$rels/v$version/deploy/design-verifier
  sd=$R/etc/systemd/system
  mkdir -p "$sd/fleet-design-vm-guest.service.d" "$sd/fleet-design-vm-worker.service.d" "$sd/multi-user.target.wants" "$R/etc/tmpfiles.d"
  cp "$dv/fleet-design-vm-guest.service" "$dv/fleet-design-vm-worker.service" "$dv/fleet-design-vm-worker.socket" "$sd/"
  cp "$dv/fleet-design-vm-guest-capture.conf" "$sd/fleet-design-vm-guest.service.d/capture.conf"
  cp "$dv/fleet-design-vm-worker-capture.conf" "$sd/fleet-design-vm-worker.service.d/capture.conf"
  cp "$dv/fleet-design-vm-worker-capture-tmpfiles.conf" "$R/etc/tmpfiles.d/"
  ln -sfn /etc/systemd/system/fleet-design-vm-guest.service "$sd/multi-user.target.wants/fleet-design-vm-guest.service"
}

if [ "${1:-}" = --extract ]; then
  [ $# = 4 ] || { echo 'usage: build-golden.sh --extract <image> <path in guest> <dest>' >&2; exit 2; }
  SRC=$3 DEST=$4
  with_tree "$2" ro extract_file
  exit
fi

stage=$1 base=$2 out=$3
for tool in node qemu-img tar; do
  command -v "$tool" >/dev/null 2>&1 || { echo "build-golden.sh needs $tool, which is not on PATH" >&2; exit 1; }
done
[ "$(id -u)" = 0 ] || { echo 'build-golden.sh must run as root' >&2; exit 1; }
[ -f "$base" ] || { echo "the base golden $base does not exist" >&2; exit 1; }
version=$(node -e 'const v = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).version;
if (typeof v !== "string" || !v) process.exit(1); console.log(v);' "$stage/release.json") ||
  { echo "$stage/release.json names no version" >&2; exit 1; }
if [ -n "$runtime" ]; then [ -f "$runtime/runtime.json" ] || { echo "no renderer runtime: missing $runtime/runtime.json" >&2; exit 1; }; fi
mkdir -p "$(dirname "$out")"
work=$(mktemp -d /var/tmp/golden.XXXXXX)
cp "$stage/fleet-$version-linux-amd64.tgz" "$work/release.tgz"
qemu-img create -q -f qcow2 -F qcow2 -b "$base" "$work/overlay.qcow2"
with_tree "$work/overlay.qcow2" rw provision
# A standalone image: the broker refuses a backing file.
qemu-img convert -O qcow2 "$work/overlay.qcow2" "$out.new"
mv -f "$out.new" "$out"
