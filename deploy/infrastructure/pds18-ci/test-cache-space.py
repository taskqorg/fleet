#!/usr/bin/python3
"""Run with python3 -B test-cache-space.py on Linux."""

from concurrent.futures import ThreadPoolExecutor
import errno
import fcntl
import os
from pathlib import Path
import runpy
import tempfile
import threading
import unittest
from unittest.mock import Mock, patch

manage = runpy.run_path(str(Path(__file__).with_name("cache-space.py")))["manage"]


class CacheSpaceTest(unittest.TestCase):
    def setUp(self):
        self.cache = Path(self.enterContext(tempfile.TemporaryDirectory()))

    def entry(self, name, age_mark):
        path = self.cache / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(b"cache block" * 1024)
        os.utime(path, (age_mark, age_mark))
        return path

    def test_prune_empty_under_and_at_cap(self):
        self.assertEqual(manage("prune", self.cache), 1)
        keep = self.entry("00/keep-d", 1)
        self.assertEqual(manage("prune", self.cache), 1)
        with patch.dict(manage.__globals__, CAP=keep.stat().st_blocks * 512):
            self.assertEqual(manage("prune", self.cache), 1)
        self.assertTrue(keep.is_file())

    def test_prune_to_strictly_below_target_in_go_recency_order(self):
        oldest = self.entry("00/oldest-a", 2)
        older = self.entry("01/older-d", 3)
        newest = self.entry("02/newest-d/tool", 1)
        os.utime(newest.parent, (4, 4))
        size = newest.stat().st_blocks * 512
        with patch.dict(manage.__globals__, CAP=2 * size, TARGET=2 * size):
            self.assertEqual(manage("prune", self.cache), 0)
        self.assertFalse(oldest.exists())
        self.assertFalse(older.exists())
        self.assertTrue(newest.is_file())

    def test_recent_reads_count_even_when_go_cannot_refresh_mtime(self):
        recent = self.entry("00/recent-d", 1)
        os.utime(recent, (4, 1))
        cold = self.entry("01/cold-d", 2)
        colder = self.entry("02/colder-d", 1)
        size = recent.stat().st_blocks * 512
        with patch.dict(manage.__globals__, CAP=2 * size, TARGET=2 * size):
            self.assertEqual(manage("prune", self.cache), 0)
        self.assertTrue(recent.is_file())
        self.assertFalse(cold.exists())
        self.assertFalse(colder.exists())

    def test_guard_only_clears_below_threshold_and_rechecks_after_lock(self):
        entry = self.entry("00/entry-d", 1)
        with patch.dict(manage.__globals__, MIN_FREE=25, free_bytes=lambda fd: 25):
            self.assertEqual(manage("guard", self.cache), 0)
        with patch.dict(manage.__globals__, MIN_FREE=25, free_bytes=Mock(side_effect=[24, 25])):
            self.assertEqual(manage("guard", self.cache), 0)
        self.assertTrue(entry.is_file())
        inode = self.cache.stat().st_ino
        with patch.dict(manage.__globals__, MIN_FREE=25, free_bytes=lambda fd: 24):
            self.assertEqual(manage("guard", self.cache), 0)
        self.assertEqual(list(self.cache.iterdir()), [])
        self.assertEqual(self.cache.stat().st_ino, inode)

    def test_low_space_stops_unconfigured_jobs_without_claiming_a_clear(self):
        entry = self.entry("00/entry-d", 1)
        with patch.dict(manage.__globals__, MIN_FREE=25, free_bytes=lambda fd: 24):
            self.assertEqual(manage("guard-unconfigured", self.cache), 1)
        self.assertTrue(entry.is_file())
        with patch.dict(manage.__globals__, MIN_FREE=25, free_bytes=lambda fd: 25):
            self.assertEqual(manage("guard-unconfigured", self.cache), 0)

    def test_cleanup_waits_for_a_consumer_that_already_resolved_a_path(self):
        for mode in ("prune", "guard"):
            with self.subTest(mode=mode):
                entry = self.entry("00/in-use-d", 1)
                blocked = threading.Event()
                flock = fcntl.flock

                def observe_contention(fd, operation):
                    try:
                        flock(fd, operation | fcntl.LOCK_NB)
                    except OSError as error:
                        if error.errno != errno.EWOULDBLOCK:
                            raise
                        blocked.set()
                        flock(fd, operation)

                with ThreadPoolExecutor() as executor, patch.dict(
                    manage.__globals__, CAP=1, TARGET=1, free_bytes=lambda fd: 0
                ):
                    consumer = os.open(self.cache, os.O_DIRECTORY)
                    try:
                        flock(consumer, fcntl.LOCK_SH)
                        with patch.object(fcntl, "flock", observe_contention):
                            cleanup = executor.submit(manage, mode, self.cache)
                            self.assertTrue(blocked.wait(5))
                            self.assertEqual(entry.read_bytes(), b"cache block" * 1024)
                    finally:
                        os.close(consumer)
                    self.assertEqual(cleanup.result(timeout=5), 0)
                self.assertFalse(entry.exists())


if __name__ == "__main__":
    unittest.main()
