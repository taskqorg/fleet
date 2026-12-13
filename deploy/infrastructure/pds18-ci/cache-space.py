#!/usr/bin/python3
"""Manage the PDS18 Go build cache while holding its directory lock."""

import argparse
import errno
import fcntl
import os
from pathlib import Path
import stat
import subprocess
import sys

GIB = 1024**3
CAP = 40 * GIB
TARGET = 30 * GIB
MIN_FREE = 25 * GIB


def free_bytes(cache_fd):
    usage = os.fstatvfs(cache_fd)
    return usage.f_bavail * usage.f_frsize


def clear_if_low(cache, cache_fd):
    available = free_bytes(cache_fd)
    if available < MIN_FREE:
        print(f"Go build cache filesystem has {available} bytes free (below 25 GiB). Clearing {cache}.", flush=True)
        subprocess.run(["find", str(cache), "-xdev", "-mindepth", "1", "-ignore_readdir_race", "-delete"], check=True)


def raise_walk_error(error):
    raise error


def prune(cache):
    entries = []
    subdirs = []
    for directory, dirs, files in os.walk(cache, onerror=raise_walk_error):
        parent = Path(directory)
        # Go updates the directory's mtime when it returns a cached executable.
        executable = parent != cache and parent.name.endswith("-d")
        last_used = parent.stat().st_mtime_ns if executable else None
        subdirs.extend(parent / name for name in dirs)
        for name in files:
            path = parent / name
            info = path.lstat()
            if stat.S_ISREG(info.st_mode):
                # Kernel atime also reflects reads by slots that cannot set Go's mtime mark.
                recency = max(info.st_atime_ns, info.st_mtime_ns, last_used or 0)
                entries.append((recency, info.st_blocks * 512, path))

    used = sum(size for _, size, _ in entries)
    if used <= CAP:
        print(f"Go build cache: {used} allocated file bytes (at or below cap).")
        return False

    remaining = used
    for _, size, path in sorted(entries):
        path.unlink()
        remaining -= size
        if remaining < TARGET:
            break
    for directory in reversed(subdirs):
        try:
            directory.rmdir()
        except OSError as error:
            if error.errno not in (errno.ENOTEMPTY, errno.ENOTDIR):
                raise
    print(f"Go build cache: pruned from {used} to {remaining} allocated file bytes.")
    return True


def manage(mode, cache):
    cache_fd = os.open(cache, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        if mode != "prune":
            available = free_bytes(cache_fd)
            if available >= MIN_FREE:
                return 0
            if mode == "guard-unconfigured":
                print(f"::error::PDS18 cache filesystem has {available} bytes free (below 25 GiB). "
                      "Shared cache cleanup needs the guest upgrade in the PDS18 Guest disk space runbook.",
                      file=sys.stderr)
                return 1
        fcntl.flock(cache_fd, fcntl.LOCK_EX)
        if mode == "guard":
            clear_if_low(cache, cache_fd)
            return 0
        # ExecCondition skips fstrim when there is nothing to reclaim.
        return 0 if prune(cache) else 1
    finally:
        os.close(cache_fd)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("guard", "guard-unconfigured", "prune"))
    parser.add_argument("cache", type=Path)
    args = parser.parse_args()
    try:
        if not args.cache.is_absolute() or args.cache.resolve() != args.cache or args.cache == Path("/"):
            raise ValueError("cache must be an absolute directory path without symlinks, below /")
        return manage(args.mode, args.cache)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        print(f"Go build cache {args.mode} failed: {error}", file=sys.stderr)
        return 255  # ExecCondition records operational errors as a failed unit.


if __name__ == "__main__":
    sys.exit(main())
