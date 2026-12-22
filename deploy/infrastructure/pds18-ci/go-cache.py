#!/usr/bin/python3
"""Coordinate the warm Go build cache on the PDS18 guest."""

from contextlib import contextmanager
import fcntl
import glob
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import time

CACHE = Path("/srv/ci-cache/go-build")
STATE = Path("/var/lib/fleet-ci-cache")
READY = Path("/etc/fleet-ci-cache/ready")
GIB = 1024**3
PRUNE_GRACE_SECONDS = 15 * 60
PRUNE_RETRY_SECONDS = 5


def check_mount():
    options = subprocess.check_output(
        ["findmnt", "--mountpoint", CACHE, "--noheadings", "--output", "VFS-OPTIONS"],
        text=True,
    ).strip().split(",")
    # Strict atime is reported without an atime-suppressing flag in mountinfo.
    if {"noatime", "relatime", "nodiratime", "noexec"} & set(options):
        raise RuntimeError("PDS18 Go cache needs an executable strict-atime mount")


def check_available():
    if not READY.is_file():
        raise RuntimeError("PDS18 Go cache cutover is incomplete")
    check_mount()


@contextmanager
def cache_lock(exclusive, *, blocking=True):
    # Priority cleanup holds the entry gate while it waits for active readers.
    flags = 0 if blocking else fcntl.LOCK_NB
    mode = fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH
    with (STATE / "entry.lock").open("rb") as entry, (STATE / "cache.lock").open("rb") as lock:
        try:
            fcntl.flock(entry, fcntl.LOCK_EX | flags)
            try:
                fcntl.flock(lock, mode | flags)
            finally:
                fcntl.flock(entry, fcntl.LOCK_UN)
        except BlockingIOError:
            if blocking:
                raise
            yield None
            return
        check_available()
        if exclusive and any((STATE / "leases").iterdir()):
            raise RuntimeError("PDS18 Go cache has an interrupted command lease. See Guest disk space.")
        yield lock


def guard():
    if free_bytes() >= 25 * GIB:
        check_available()
        return
    with cache_lock(exclusive=True):
        available = free_bytes()
        if available >= 25 * GIB:
            print(f"PDS18 Go cache filesystem now has {available / GIB:.1f} GiB free", flush=True)
            return
        print(f"PDS18 Go cache filesystem has {available / GIB:.1f} GiB free. Clearing {CACHE}.", flush=True)
        for path in CACHE.iterdir():
            if path.is_dir() and not path.is_symlink():
                shutil.rmtree(path)
            else:
                path.unlink()
        print(f"Cleared {CACHE} before build.", flush=True)


def free_bytes():
    fs = os.statvfs(CACHE)
    return fs.f_bavail * fs.f_frsize


def trim_root():
    subprocess.run(["fstrim", "--verbose", "/"], check=True)


def cache_bytes():
    # Use allocated blocks rather than apparent size. Include cache directory overhead.
    return int(subprocess.check_output(["du", "-sx", "-B1", CACHE]).split()[0])


def evict(used):
    files = []
    for directory, _, names in os.walk(CACHE, onerror=raise_walk_error):
        for name in names:
            path = Path(directory, name)
            if path == CACHE / "trim.txt":
                continue
            info = path.lstat()
            if not stat.S_ISREG(info.st_mode):
                continue
            # Go's cache files have one link. Keep accounting correct if a link exists.
            size = info.st_blocks * 512 if info.st_nlink == 1 else 0
            files.append((info.st_atime_ns, path, size))

    for _, path, size in sorted(files):
        path.unlink()
        used -= size
        if used < 30 * GIB:
            break


@contextmanager
def prune_lock(progress_path):
    check_available()
    start = time.monotonic()
    deadline = start + PRUNE_GRACE_SECONDS
    waiting = False
    while True:
        if free_bytes() < 25 * GIB:
            reason = "less than 25 GiB free"
            break
        if progress_path.read_bytes() != b"0":
            reason = "unfinished prune"
            break
        if time.monotonic() >= deadline:
            reason = "ordinary wait limit reached"
            break
        with cache_lock(exclusive=True, blocking=False) as lock:
            if lock is not None:
                if waiting:
                    print(f"PDS18 Go cache prune acquired lock after {time.monotonic() - start:.1f}s", flush=True)
                yield
                return
        if not waiting:
            print("PDS18 Go cache prune waiting without holding the entry gate", flush=True)
            waiting = True
        remaining = deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(PRUNE_RETRY_SECONDS, remaining))

    print(f"PDS18 Go cache prune waiting with priority: {reason}", flush=True)
    with cache_lock(exclusive=True):
        print(f"PDS18 Go cache prune acquired priority lock after {time.monotonic() - start:.1f}s", flush=True)
        yield


def prune():
    progress_path = STATE / "prune.state"
    with prune_lock(progress_path), progress_path.open("r+b", buffering=0) as progress:
        pending = progress.read(1)
        used = cache_bytes()
        if used <= 40 * GIB and pending == b"0":
            return

        # Reuse the reserved block even when there are no free inodes or data blocks.
        if pending != b"1":
            progress.seek(0)
            progress.write(b"1")
            os.fsync(progress.fileno())
        if used >= 30 * GIB:
            evict(used)
            used = cache_bytes()
        if used >= 30 * GIB:
            raise RuntimeError(f"PDS18 Go cache is still {used} bytes after eviction")
        print(f"Pruned {CACHE} to {used} bytes.", flush=True)
        trim_root()
        progress.seek(0)
        progress.write(b"0")
        os.fsync(progress.fileno())


# Other warm caches: (name, root globs, unit kind, high GiB, low GiB).
# A unit is what is evicted whole, oldest newest-access first, so nothing is left half deleted:
#   "file"    one file (pnpm store: content-addressed, refetched on a miss)
#   "dir:N"   a directory N levels below the root (toolchain <tool>/<version>, Playwright browser directory;
#             names starting with "." or "__" such as Playwright's .links registry are never units)
#   "gomod"   an extracted module directory (a name with "@") or a file under cache/ (download and vcs data)
EXTRA_CACHES = (
    ("tool", ("/home/ci*/actions-runner/_work/_tool",), "dir:2", 10, 7),
    ("pnpm", ("/home/ci*/setup-pnpm/node_modules/.bin/store", "/home/ci*/.local/share/pnpm/store"), "file", 15, 10),
    ("gomod", ("/srv/ci-cache/gomod",), "gomod", 10, 7),
    ("playwright", ("/srv/ci-cache/ms-playwright",), "dir:1", 6, 4),
)


def workers_active():
    # Setup actions and unwrapped steps use these caches without the cache lock, so prune only while no job runs.
    return subprocess.run(["pgrep", "-f", "Runner.Worker"], stdout=subprocess.DEVNULL).returncode == 0


def job_started():
    # Runner job-started hook: wait out a prune holding the exclusive lock, so no setup step resolves a cached
    # tool the prune is about to delete.
    if READY.is_file():
        with cache_lock(exclusive=False):
            pass


def entries(unit):
    """Return (recency ns, [(inode key, blocks bytes, nlink)]) for a unit: its files and directories.

    Recency is the newest access time of its regular files only: a symlink's or directory's own atime changes
    when the scan lists it. A unit without regular files uses its modification time."""
    newest = None
    found = []
    paths = [unit]
    if unit.is_dir() and not unit.is_symlink():
        for directory, dirs, names in os.walk(unit, onerror=raise_walk_error):
            paths += [Path(directory, n) for n in dirs + names]
    paths += [s for s in vcs_sidecars(unit) if s.exists()]
    for path in paths:
        info = path.lstat()
        if stat.S_ISREG(info.st_mode):
            newest = max(newest or 0, info.st_atime_ns)
        # A directory's link count is its subdirectories: it is never shared with the outside.
        found.append(((info.st_dev, info.st_ino), info.st_blocks * 512, 1 if stat.S_ISDIR(info.st_mode) else info.st_nlink))
    if newest is None:
        newest = unit.lstat().st_mtime_ns
    return newest, found


def vcs_sidecars(unit):
    """The <id>.info and <id>.lock files Go keeps next to a cached VCS repository under GOMODCACHE/cache/vcs."""
    if unit.parent.name != "vcs" or unit.parent.parent.name != "cache" or not unit.is_dir() or unit.is_symlink():
        return []
    return [unit.with_name(unit.name + suffix) for suffix in (".info", ".lock")]


def tree_used(root):
    """Allocated bytes of the whole root, each inode once, directories and retained paths included."""
    seen = {}
    for directory, dirs, names in os.walk(root, onerror=raise_walk_error):
        for path in [Path(directory)] + [Path(directory, n) for n in dirs + names]:
            info = path.lstat()
            seen[(info.st_dev, info.st_ino)] = info.st_blocks * 512
    return sum(seen.values())


def extra_units(root, kind):
    root = Path(root)
    if kind == "file":
        found = [Path(d, n) for d, _, names in os.walk(root, onerror=raise_walk_error) for n in names]
    elif kind == "gomod":
        found = []
        for directory, dirs, names in os.walk(root, onerror=raise_walk_error):
            here = Path(directory)
            if here == root / "cache":
                # A cached VCS repository is one unit; download data goes file by file.
                for d, ds, ns in os.walk(here):
                    if Path(d) == here / "vcs":
                        # A repository and its <id>.info and <id>.lock sidecars are one unit, named by the directory.
                        found += [Path(d, n) for n in ds + ns if not (n.endswith((".info", ".lock")) and n[:-5] in ds)]
                        ds.clear()
                    else:
                        found += [Path(d, n) for n in ns]
                dirs.clear()
                continue
            for name in [d for d in dirs if "@" in d]:
                found.append(here / name)
                dirs.remove(name)
    else:
        found = [root]
        for _ in range(int(kind.split(":")[1])):
            found = [c for d in found if d.is_dir() and not d.is_symlink() for c in d.iterdir()
                     if not c.name.startswith((".", "__"))]
    return [(path, *entries(path)) for path in found if path.lstat()]


def extra_plan(root, kind, high, low):
    """Return (path, bytes freed) units to remove, oldest access first. Empty at or under high.

    Occupied space counts each inode once across the whole cache. An inode frees its blocks only when every link
    to it is inside the cache and all of them are removed (a store file hard-linked into node_modules stays)."""
    units = extra_units(root, kind)
    blocks, nlinks, left = {}, {}, {}
    for _, _, found in units:
        for key, size, nlink in found:
            blocks[key], nlinks[key] = size, nlink
            left[key] = left.get(key, 0) + 1
    inside = dict(left)
    # Everything the root occupies counts toward the cap, including directories and paths that are never evicted.
    used = tree_used(root)
    if used <= high * GIB:
        return []
    plan = []
    for path, _, found in sorted(units, key=lambda unit: (unit[1], str(unit[0]))):
        if used < low * GIB:
            break
        freed = 0
        for key, size, _ in found:
            left[key] -= 1
            if left[key] == 0 and nlinks[key] == inside[key]:
                freed += size
        plan.append((path, freed))
        used -= freed
    return plan


def remove_unit(path):
    sidecars = vcs_sidecars(path)
    if path.is_dir() and not path.is_symlink():
        # Go extracts modules read-only. Never follow a link out of the unit.
        for directory, dirs, _ in os.walk(path):
            for name in dirs:
                child = Path(directory, name)
                if not child.is_symlink():
                    child.chmod(0o755)
        path.chmod(0o755)
        shutil.rmtree(path)
    else:
        path.unlink()
    for sidecar in sidecars:
        sidecar.unlink(missing_ok=True)


def prune_extra(dry_run=False):
    # The same exclusive lock as the Go cache prune, so no cache wrapper runs while entries are removed.
    with prune_lock(STATE / "prune.state"):
        if workers_active():
            print("A runner job is active: the other caches are left alone until the next run.", flush=True)
            return
        removed = 0
        for name, patterns, kind, high, low in EXTRA_CACHES:
            for root in sorted({Path(m) for pattern in patterns for m in glob.glob(pattern)}):
                if not root.is_dir():
                    continue
                if os.path.realpath(root) != str(root):
                    print(f"{name} {root}: skipped, the path or an ancestor is a symlink", flush=True)
                    continue
                plan = extra_plan(root, kind, high, low)
                freed = sum(size for _, size in plan)
                print(f"{name} {root}: {'would remove' if dry_run else 'removing'} {len(plan)} units, {freed / GIB:.2f} GiB", flush=True)
                for path, size in plan:
                    print(f"  {path} ({size / GIB:.2f} GiB)", flush=True)
                    if not dry_run:
                        if workers_active():
                            print("A runner job started: stopping.", flush=True)
                            return
                        remove_unit(path)
                removed += freed
        print(f"{'Would free' if dry_run else 'Freed'} {removed / GIB:.2f} GiB from the other caches.", flush=True)
        if removed and not dry_run:
            trim_root()


def raise_walk_error(error):
    raise error


def run_with_cache(command):
    with cache_lock(exclusive=False) as lock:
        # Refresh Go's trim timestamp atomically. Go's own age trim could otherwise
        # unlink files another slot is using. Protected workflow commands last <24h.
        with tempfile.NamedTemporaryFile(mode="w", dir=CACHE, delete=False) as stamp:
            stamp.write(str(int(time.time())))
            os.fchmod(stamp.fileno(), 0o644)
        os.replace(stamp.name, CACHE / "trim.txt")
        # If the wrapper is killed, retain the lease even if the kernel closes its
        # lock fd before every descendant has exited.
        with tempfile.NamedTemporaryFile(dir=STATE / "leases", prefix=f"{os.getuid()}-", delete=False) as lease:
            lease_path = Path(lease.name)
        result = subprocess.run(
            command, env={**os.environ, "GOCACHE": str(CACHE)}, pass_fds=(lock.fileno(),)
        )
        if 0 <= result.returncode < 128:
            lease_path.unlink()
        return result.returncode if result.returncode >= 0 else 128 - result.returncode


def main():
    match sys.argv[1:]:
        case ["check"]:
            check_mount()
        case ["guard"]:
            guard()
        case ["prune"]:
            prune()
        case ["job-started"]:
            job_started()
        case ["prune-extra"]:
            prune_extra()
        case ["prune-extra", "--dry-run"]:
            prune_extra(dry_run=True)
        case ["run", *command] if command:
            return run_with_cache(command)
        case _:
            raise RuntimeError("usage: fleet-ci-go-cache check | guard | prune | prune-extra [--dry-run] | job-started | run command [arg ...]")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, subprocess.CalledProcessError, RuntimeError) as error:
        sys.exit(f"PDS18 Go cache: {error}")
