"""Run with python3 deploy/infrastructure/pds18-ci/test_go_cache.py."""

import importlib.util
import multiprocessing
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("go_cache", Path(__file__).with_name("go-cache.py"))
cache = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cache)


class CacheTest(unittest.TestCase):
    def setUp(self):
        self.tmp = self.enterContext(tempfile.TemporaryDirectory())
        self.root = Path(self.tmp)
        self.directory = self.root / "go-build"
        self.directory.mkdir()
        state = self.root / "state"
        state.mkdir()
        (state / "leases").mkdir()
        (state / "prune.state").write_bytes(b"0")
        for name in ("entry.lock", "cache.lock"):
            (state / name).touch()
        self.enterContext(patch.multiple(cache, CACHE=self.directory, STATE=state, GIB=4096))
        self.enterContext(patch.object(cache, "check_available"))
        self.trim = self.enterContext(patch.object(cache, "trim_root", side_effect=self.check_trim_size))

    def check_trim_size(self):
        allocated = int(subprocess.check_output(["du", "-sx", "-B1", self.directory]).split()[0])
        self.assertLess(allocated, 30 * cache.GIB)

    def entry(self, name, access_time):
        path = self.directory / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(b"x" * (8 * cache.GIB))
        os.utime(path, (access_time, 100))
        return path

    def test_prune_empty_and_under_cap(self):
        cache.prune()
        path = self.entry("keep", 100)
        cache.prune()
        self.assertTrue(path.exists())
        self.trim.assert_not_called()

    def test_prune_oldest_accesses_before_trimming(self):
        files = [self.entry(f"entry-{i}", i + 100) for i in range(1, 6)]
        executable = self.entry("00/hash-d/tool", 200)
        executable.chmod(0o755)

        cache.prune()

        self.assertEqual([p.exists() for p in files], [False, False, False, True, True])
        self.assertTrue(executable.exists())
        self.trim.assert_called_once()

    def test_retry_finishes_eviction_started_above_cap(self):
        paths = [self.entry(f"entry-{i}", i + 100) for i in range(6)]

        def interrupt_eviction(_):
            for path in paths[:2]:
                path.unlink()
            raise OSError("interrupted after dropping below the start watermark")

        with patch.object(cache, "evict", side_effect=interrupt_eviction):
            with self.assertRaisesRegex(OSError, "interrupted"):
                cache.prune()

        self.assertGreaterEqual(cache.cache_bytes(), 30 * cache.GIB)
        self.assertLessEqual(cache.cache_bytes(), 40 * cache.GIB)
        cache.prune()
        self.assertFalse(paths[2].exists())
        self.trim.assert_called_once()

    def test_retry_trims_after_eviction_already_finished(self):
        for i in range(6):
            self.entry(f"entry-{i}", i + 100)
        progress = cache.STATE / "prune.state"
        inode = progress.stat().st_ino
        with patch.object(cache, "trim_root", side_effect=OSError("trim unavailable")):
            with self.assertRaisesRegex(OSError, "trim unavailable"):
                cache.prune()
        self.check_trim_size()
        self.assertEqual(progress.read_bytes(), b"1")

        cache.prune()
        self.trim.assert_called_once()
        self.assertEqual(progress.read_bytes(), b"0")
        self.assertEqual(progress.stat().st_ino, inode)

    def test_guard_keeps_above_threshold_and_clears_below_it(self):
        path = self.entry("00/hash-d/tool", 100)
        with patch.object(cache, "free_bytes", return_value=25 * cache.GIB):
            cache.guard()
        self.assertTrue(path.exists())
        with patch.object(cache, "free_bytes", return_value=25 * cache.GIB - 1):
            cache.guard()
        self.assertEqual(list(self.directory.iterdir()), [])
        self.trim.assert_not_called()

    def test_both_cleanups_wait_for_a_resolved_path_to_be_consumed(self):
        for cleanup in (cache.guard, cache.prune):
            with self.subTest(cleanup=cleanup.__name__):
                for i in range(6):
                    self.entry(f"entry-{i}", 100 + i)
                path = self.directory / "entry-0"
                context = multiprocessing.get_context("fork")
                start = context.Event()
                reached_lock = context.Event()
                flock = cache.fcntl.flock

                def attempt_cleanup():
                    if not start.wait(5):
                        raise TimeoutError("consumer never acquired the lock")

                    def signal_before_exclusive_lock(fd, operation):
                        if operation == cache.fcntl.LOCK_EX:
                            reached_lock.set()
                        return flock(fd, operation)

                    with patch.object(cache, "free_bytes", return_value=0):
                        with patch.object(cache.fcntl, "flock", side_effect=signal_before_exclusive_lock):
                            cleanup()

                # A separate process must enter the lock protocol before the
                # protected consumer opens the resolved path.
                worker = context.Process(target=attempt_cleanup)
                worker.start()
                self.addCleanup(self.reap, worker)
                with cache.cache_lock(exclusive=False):
                    start.set()
                    self.assertTrue(reached_lock.wait(5))
                    self.assertTrue(path.exists())
                    self.assertEqual(path.read_bytes(), b"x" * (8 * cache.GIB))
                    # The read updates atime. Keep this test's eviction target
                    # deterministic so it also checks the cleaner resumed.
                    os.utime(path, (100, 100))
                worker.join(5)
                self.assertEqual(worker.exitcode, 0)
                self.assertFalse(path.exists())

    @staticmethod
    def reap(worker):
        if worker.is_alive():
            worker.kill()
        worker.join()

    def test_interrupted_work_fences_deletion(self):
        path = self.entry("keep", 100)
        with patch.object(cache, "free_bytes", return_value=0):
            (cache.STATE / "leases" / "interrupted").touch()
            for cleanup in (cache.guard, cache.prune):
                with self.assertRaisesRegex(RuntimeError, "interrupted command lease"):
                    cleanup()
        self.assertTrue(path.exists())


if __name__ == "__main__":
    unittest.main()
