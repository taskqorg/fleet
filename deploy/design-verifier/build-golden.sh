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
      for sub in "" /root; do # /root: a btrfs root subvolume, a real directory (a link would leave the guest)
        if [ -n "$sub" ] && [ -L "$mnt$sub" ]; then continue; fi
        if guest_path "$mnt$sub" /etc/passwd file 2>/dev/null && guest_path "$mnt$sub" /usr dir 2>/dev/null; then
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

# Resolve a path inside the guest root the way chroot would, and copy it out when it is a file: guest_path ROOT PATH file|dir [DEST].
# An absolute link starts at the guest root, ".." stops at it, nothing is read from the host. Names are bytes (a newline or a
# byte that is not UTF-8 survives); a missing path, a loop, the wrong type, or "." / ".." / a trailing slash after a file fails.
guest_path() {
  node -e '
const fs = require("fs");
const [root, src, kind, dest] = process.argv.slice(1);
const S = Buffer.from("/"), DOT = Buffer.from("."), DOTDOT = Buffer.from("..");
const parts = b => { const a = []; let from = 0;
  for (let i = 0; i <= b.length; i++) if (i === b.length || b[i] === 47) { if (i > from) a.push(b.subarray(from, i)); from = i + 1; }
  if (b.length && b[b.length - 1] === 47) a.push(DOT); return a; };
const at = stack => Buffer.concat([Buffer.from(root), ...stack.flatMap(c => [S, c])]);
const die = m => { console.error(src + " " + m); process.exit(1); };
let todo = parts(Buffer.from(src)), stack = [], hops = 0;
while (todo.length) {
  const c = todo.shift();
  if (c.equals(DOT) || c.equals(DOTDOT)) {
    let d = false; try { d = fs.lstatSync(at(stack)).isDirectory(); } catch {}
    if (!d) die("does not resolve in the guest: . or .. after a file");
    if (c.equals(DOTDOT)) stack.pop();
    continue;
  }
  const cand = at([...stack, c]);
  let st; try { st = fs.lstatSync(cand); } catch { die("does not exist in the guest"); }
  if (st.isSymbolicLink()) {
    if (++hops > 40) die("has too many links in the guest");
    const t = fs.readlinkSync(cand, { encoding: "buffer" });
    if (t[0] === 47) stack = [];
    todo = parts(t).concat(todo);
  } else stack.push(c);
}
const real = at(stack), st = fs.lstatSync(real);
if (kind === "dir" ? !st.isDirectory() : !st.isFile()) die("is not a " + (kind === "dir" ? "directory" : "regular file") + " in the guest");
if (kind === "file" && dest) fs.copyFileSync(real, dest);' "$1" "$2" "$3" "${4:-}"
}
extract_file() { guest_path "$TREE" "$SRC" file "$DEST"; }

# Host writes must never traverse guest links: absolute guest links otherwise resolve on the host.
# Existing runtime links are read by guest_path when no replacement is requested.
safe_write_paths() {
  node - "$TREE" "$runtime" <<'NODE'
const fs = require('fs');
const path = require('path');
const [root, runtime] = process.argv.slice(2);
const paths = [
  '/opt/fleet-design-verifier/releases', '/opt/fleet-design-verifier/current',
  '/etc/passwd', '/etc/group', '/etc/shadow', '/etc/gshadow', '/etc/login.defs',
  '/etc/systemd/system/fleet-design-vm-guest.service.d/capture.conf',
  '/etc/systemd/system/fleet-design-vm-worker.service.d/capture.conf',
  '/etc/systemd/system/fleet-design-vm-guest.service',
  '/etc/systemd/system/fleet-design-vm-worker.service',
  '/etc/systemd/system/fleet-design-vm-worker.socket',
  '/etc/systemd/system/multi-user.target.wants/fleet-design-vm-guest.service',
  '/etc/tmpfiles.d/fleet-design-vm-worker-capture-tmpfiles.conf'
];
if (runtime) paths.push('/opt/fleet-design-runtime');
for (const p of paths) {
  const parts = p.split('/').filter(Boolean);
  let here = root;
  for (let i = 0; i < parts.length; i++) {
    here = path.join(here, parts[i]);
    try {
      const st = fs.lstatSync(here);
      const replacedLink = i === parts.length - 1 && (p.endsWith('/current') || p.endsWith('/multi-user.target.wants/fleet-design-vm-guest.service'));
      if (st.isSymbolicLink() && !replacedLink) throw Error('guest write path is a symlink: ' + p);
    } catch (e) { if (e.code !== 'ENOENT') { console.error(e.message); process.exit(1); } }
  }
}
NODE
}

provision() {
  R=$TREE
  safe_write_paths
  rt=$R/opt/fleet-design-runtime
  if [ -n "$runtime" ]; then
    # Two steps, so a failing creating tar (a file changed while read) fails the build too.
    tar -C "$runtime" -cf "$work/runtime.tar" .
    rm -rf "$rt"; mkdir -p "$rt"; tar -C "$rt" -xf "$work/runtime.tar" --no-same-owner
  fi
  guest_path "$R" /opt/fleet-design-runtime/runtime.json file 2>/dev/null || { echo "the guest holds no renderer runtime: missing $rt/runtime.json in $base (install the renderer or set RUNTIME_DIR)" >&2; return 1; }
  rels=$R/opt/fleet-design-verifier/releases
  mkdir -p "$rels"
  for old in "$rels"/v*; do [ -e "$old" ] && rm -rf "$old"; done
  mkdir -p "$rels/v$version"
  tar -xzf "$work/release.tgz" -C "$rels/v$version" --no-same-owner
  ln -sfn "/opt/fleet-design-verifier/releases/v$version" "$R/opt/fleet-design-verifier/current"
  # -o: gid 990 may already belong to another group in the guest; the units name this group and need the number 990.
  grep -q '^fleet-render-worker:' "$R/etc/group" || groupadd --root "$R" -o -g 990 fleet-render-worker
  grep -q '^fleet-render-worker:' "$R/etc/passwd" || useradd --root "$R" -u 990 -g fleet-render-worker -M -s /usr/sbin/nologin fleet-render-worker
  awk -F: '$1 == "fleet-render-worker" && $3 == 990 { ok=1 } END { exit !ok }' "$R/etc/group" || { echo 'fleet-render-worker group must have gid 990' >&2; return 1; }
  awk -F: '$1 == "fleet-render-worker" && $3 == 990 && $4 == 990 { ok=1 } END { exit !ok }' "$R/etc/passwd" || { echo 'fleet-render-worker user must have uid and gid 990' >&2; return 1; }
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
