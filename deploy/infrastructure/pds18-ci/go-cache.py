#!/usr/bin/python3
"""Coordinate the warm Go build cache on the PDS18 guest."""

from contextlib import contextmanager
import fcntl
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
        case ["run", *command] if command:
            return run_with_cache(command)
        case _:
            raise RuntimeError("usage: fleet-ci-go-cache check | guard | prune | run command [arg ...]")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, subprocess.CalledProcessError, RuntimeError) as error:
        sys.exit(f"PDS18 Go cache: {error}")
