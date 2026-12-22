"""Run with python3 deploy/infrastructure/pds18-ci/test_go_cache.py."""

import importlib.util
import multiprocessing
import os
from pathlib import Path
import subprocess
import tempfile
import threading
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

    def blob(self, path, access_time, units=8):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(b"x" * (units * cache.GIB))
        os.utime(path, (access_time, 100))
        return path

    def run_extra(self, caches, dry_run=False, active=False):
        with patch.object(cache, "EXTRA_CACHES", caches), patch.object(cache, "workers_active", return_value=active):
            cache.prune_extra(dry_run=dry_run)

    def test_extra_plan_per_cache_kind(self):
        # 5 units of 8 against high 30, low 20: the three oldest go (40 -> 16).
        tool = self.root / "_tool"
        for i in range(1, 6):
            self.blob(tool / f"node/v{i}/bin", 100 + i)
        pw = self.root / "ms-playwright"
        for i in range(1, 6):
            self.blob(pw / f"chromium-{i}/chrome", 100 + i)
        self.blob(pw / ".links/old", 1)  # the registry is never a unit
        mod = self.root / "gomod"
        for i in range(1, 6):
            self.blob(mod / f"example.com/m{i}@v1.0.0/a.go", 100 + i)
        self.blob(mod / "cache/download/x.zip", 50, units=1)
        pnpm = self.root / "pnpm"
        for i in range(1, 6):
            self.blob(pnpm / f"f{i}", 100 + i)
        for root, kind, first in ((tool, "dir:2", "v1"), (pw, "dir:1", "chromium-1"), (mod, "gomod", "x.zip"), (pnpm, "file", "f1")):
            plan = cache.extra_plan(root, kind, 30, 20)
            self.assertEqual(plan[0][0].name, first, kind)
            self.assertNotIn(".links", [p.name for p, _ in plan], kind)
            self.assertEqual(cache.extra_plan(root, kind, 60, 20), [], kind)
        # A module is removed whole, never file by file.
        names = {p.name for p, _ in cache.extra_plan(mod, "gomod", 30, 20)}
        self.assertTrue(all(n == "x.zip" or "@" in n for n in names))

    def test_inodes_count_once_across_units_and_external_links_free_nothing(self):
        tool = self.root / "_tool"
        shared = self.blob(tool / "node/v1/big", 100, units=8)
        (tool / "node/v2").mkdir(parents=True)
        os.link(shared, tool / "node/v2/big")
        # The file once (8) plus four directory blocks is 12, not 20 with the file twice: under high 15, nothing to prune.
        self.assertEqual(cache.extra_plan(tool, "dir:2", 15, 5), [])
        store = self.root / "pnpm"
        linked = self.blob(store / "linked", 100)
        os.link(linked, self.root / "node_modules_copy")
        self.blob(store / "a", 200)
        self.blob(store / "b", 300)
        plan = cache.extra_plan(store, "file", 12, 6)
        # linked frees nothing, so the planner goes on to evict a and b.
        self.assertEqual([(p.name, f > 0) for p, f in plan], [("linked", False), ("a", True), ("b", True)])

    def test_prune_extra_dry_run_then_real_run_and_read_only_modules(self):
        mod = self.root / "gomod"
        for i in range(1, 6):
            self.blob(mod / f"m{i}@v1/a.go", 100 + i)
            (mod / f"m{i}@v1/a.go").chmod(0o444)
            (mod / f"m{i}@v1").chmod(0o555)
        caches = (("gomod", (str(mod),), "gomod", 30, 20),)
        self.run_extra(caches, dry_run=True)
        self.assertEqual(len(list(mod.iterdir())), 5)
        self.trim.assert_not_called()
        self.trim.side_effect = None
        self.run_extra(caches)
        self.assertEqual(sorted(p.name for p in mod.iterdir()), ["m4@v1", "m5@v1"])
        self.trim.assert_called_once()
        for p in mod.iterdir():
            p.chmod(0o755)

    def test_symlinked_directory_is_not_followed_when_removing(self):
        outside = self.root / "outside"
        outside.mkdir()
        outside.chmod(0o700)
        unit = self.root / "unit"
        unit.mkdir()
        (unit / "link").symlink_to(outside)
        (unit / "dangling").symlink_to(self.root / "gone")
        cache.remove_unit(unit)
        self.assertFalse(unit.exists())
        self.assertEqual(outside.stat().st_mode & 0o777, 0o700)

    def test_symlinked_root_is_skipped(self):
        real = self.root / "real"
        for i in range(1, 6):
            self.blob(real / f"f{i}", 100 + i)
        link = self.root / "link"
        link.symlink_to(real)
        self.run_extra((("pnpm", (str(link),), "file", 30, 20),))
        self.assertEqual(len(list(real.iterdir())), 5)

    def test_vcs_repository_is_one_unit(self):
        mod = self.root / "gomod"
        self.blob(mod / "cache/vcs/abc/HEAD", 100, units=8)
        self.blob(mod / "cache/vcs/abc/objects/pack", 900, units=8)
        self.blob(mod / "cache/download/x.zip", 500, units=8)
        paths = [p for p, _ in cache.extra_plan(mod, "gomod", 1, 0)]
        self.assertIn(mod / "cache/vcs/abc", paths)
        self.assertNotIn(mod / "cache/vcs/abc/HEAD", paths)

    def test_vcs_sidecar_goes_with_its_repository_and_recency_ignores_links(self):
        mod = self.root / "gomod"
        self.blob(mod / "cache/vcs/abc/HEAD", 100)
        self.blob(mod / "cache/vcs/abc.info", 50, units=1)
        plan = cache.extra_plan(mod, "gomod", 1, 0)
        self.assertEqual([p.name for p, _ in plan if p.parent.name == "vcs"], ["abc"])
        cache.remove_unit(mod / "cache/vcs/abc")
        self.assertFalse((mod / "cache/vcs/abc.info").exists())
        tool = self.root / "_tool"
        self.blob(tool / "node/v1/bin", 100)
        (tool / "node/v1/link").symlink_to("bin")
        os.utime(tool / "node/v1/link", (300, 100), follow_symlinks=False)
        self.blob(tool / "node/v2/bin", 200)
        (tool / "node/v3").mkdir()
        os.utime(tool / "node/v3", (1000, 50))
        order = [p.name for p, _ in cache.extra_plan(tool, "dir:2", 1, 0)]
        self.assertEqual(order, ["v3", "v1", "v2"])

    def test_vcs_sidecars_only_for_repositories_under_cache_vcs(self):
        mod = self.root / "gomod"
        self.blob(mod / "cache/vcs/abc/HEAD", 100)
        self.blob(mod / "cache/vcs/abc.info", 50, units=1)
        self.blob(mod / "cache/vcs/abc.lock", 50, units=1)
        # A download file whose parent happens to be named vcs is one file: its .info neighbour is another unit.
        self.blob(mod / "cache/download/example.com/vcs/@v/list", 60, units=1)
        self.blob(mod / "cache/download/sumdb/lookup/vcs/m", 70, units=1)
        self.blob(mod / "cache/download/sumdb/lookup/vcs/m.info", 900, units=1)
        plan = {p: f for p, f in cache.extra_plan(mod, "gomod", 1, 0)}
        self.assertNotIn(mod / "cache/vcs/abc.lock", plan)
        self.assertNotIn(mod / "cache/vcs/abc.info", plan)
        self.assertIn(mod / "cache/download/sumdb/lookup/vcs/m.info", plan)
        # The repository unit frees its sidecars' blocks too.
        self.assertGreaterEqual(plan[mod / "cache/vcs/abc"], 10 * cache.GIB)
        cache.remove_unit(mod / "cache/vcs/abc")
        self.assertFalse((mod / "cache/vcs/abc.lock").exists())
        cache.remove_unit(mod / "cache/download/sumdb/lookup/vcs/m")
        self.assertTrue((mod / "cache/download/sumdb/lookup/vcs/m.info").exists())

    def test_cap_counts_directories_and_retained_paths(self):
        pw = self.root / "ms-playwright"
        self.blob(pw / ".links/x", 100, units=8)
        self.blob(pw / "chromium-1/chrome", 100, units=8)
        self.blob(pw / "chromium-2/chrome", 200, units=8)
        # The root holds 24, the units only 16: a cap of 20 is exceeded only when .links counts.
        self.assertNotEqual(cache.extra_plan(pw, "dir:1", 20, 8), [])
        self.assertEqual(cache.extra_plan(pw, "dir:1", 30, 8), [])

    def test_extra_prune_waits_while_a_job_runs(self):
        store = self.root / "pnpm"
        for i in range(1, 6):
            self.blob(store / f"f{i}", 100 + i)
        self.run_extra((("pnpm", (str(store),), "file", 30, 20),), active=True)
        self.assertEqual(len(list(store.iterdir())), 5)

    def test_job_started_waits_for_a_running_prune(self):
        ready = self.root / "ready"
        ready.touch()
        with patch.object(cache, "READY", ready):
            with cache.cache_lock(exclusive=True):
                p = threading.Thread(target=cache.job_started)
                p.start()
                p.join(0.5)
                self.assertTrue(p.is_alive())
            p.join(5)
            self.assertFalse(p.is_alive())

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

    def test_ordinary_prune_yields_to_new_builds_until_its_deadline(self):
        for reach_deadline in (False, True):
            with self.subTest(reach_deadline=reach_deadline):
                for i in range(6):
                    self.entry(f"entry-{i}", 100 + i)
                context = multiprocessing.get_context("fork")
                start = context.Event()
                deferred = context.Event()
                retry = context.Event()
                waiting_with_priority = context.Event()

                def prune_after_start():
                    if not start.wait(5):
                        raise TimeoutError("build did not acquire the shared lock")
                    clock = [0.0]
                    cache_lock_inode = (cache.STATE / "cache.lock").stat().st_ino
                    flock = cache.fcntl.flock

                    def wait(delay):
                        deferred.set()
                        if not retry.wait(5):
                            raise TimeoutError("did not receive permission to retry")
                        clock[0] += cache.PRUNE_GRACE_SECONDS if reach_deadline else delay

                    def observe_priority(fd, operation):
                        if operation == cache.fcntl.LOCK_EX and os.fstat(fd.fileno()).st_ino == cache_lock_inode:
                            waiting_with_priority.set()
                        return flock(fd, operation)

                    with (
                        patch.object(cache, "free_bytes", return_value=83 * cache.GIB),
                        patch.object(cache.time, "monotonic", side_effect=lambda: clock[0]),
                        patch.object(cache.time, "sleep", side_effect=wait),
                        patch.object(cache.fcntl, "flock", side_effect=observe_priority),
                    ):
                        cache.prune()

                worker = context.Process(target=prune_after_start)
                worker.start()
                self.addCleanup(self.reap, worker)
                with cache.cache_lock(exclusive=False):
                    start.set()
                    self.assertTrue(deferred.wait(5))
                    with cache.cache_lock(exclusive=False, blocking=False) as new_build:
                        self.assertIsNotNone(new_build, "an ordinary prune fenced a new build")
                    if reach_deadline:
                        retry.set()
                        self.assertTrue(waiting_with_priority.wait(5))
                        with cache.cache_lock(exclusive=False, blocking=False) as new_build:
                            self.assertIsNone(new_build, "a priority prune did not fence new builds")
                    self.assertTrue((self.directory / "entry-0").exists())
                retry.set()
                worker.join(5)
                self.assertEqual(worker.exitcode, 0)
                self.assertFalse((self.directory / "entry-0").exists())

    def test_pressure_and_unfinished_prune_use_priority_immediately(self):
        for free_gib, pending in ((24, b"0"), (83, b"1")):
            with self.subTest(free_gib=free_gib, pending=pending):
                (cache.STATE / "prune.state").write_bytes(pending)
                with (
                    patch.object(cache, "free_bytes", return_value=free_gib * cache.GIB),
                    patch.object(cache, "cache_lock", wraps=cache.cache_lock) as lock,
                ):
                    cache.prune()
                lock.assert_called_once_with(exclusive=True)

    def test_ordinary_prune_still_refuses_interrupted_build_lease(self):
        for i in range(6):
            self.entry(f"entry-{i}", 100 + i)
        (cache.STATE / "leases" / "interrupted").touch()
        with patch.object(cache, "free_bytes", return_value=83 * cache.GIB):
            with self.assertRaisesRegex(RuntimeError, "interrupted command lease"):
                cache.prune()
        self.assertTrue((self.directory / "entry-0").exists())
        self.trim.assert_not_called()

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
