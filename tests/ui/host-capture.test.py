#!/usr/bin/env python3
"""Host capture service: the signed permit, the spent-permit ledger and the refusals, with an invented signing key.
The permit and ledger code is host-capture-permit.py; these tests drive it through host-capture.py."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import socket
import struct
import subprocess
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2] / 'deploy/design-verifier'


def load(name):
    spec = importlib.util.spec_from_file_location(name, ROOT / (name + '.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


service = load('host-capture')
admin = load('host-capture-admin')
host = service.capture_permit
capture_output = service.capture_output
capture = service.capture
HASH = lambda data: hashlib.sha256(data).hexdigest()
SIGNING_SEED = '9d61b19deffd5a60ba844af492ec2cc4' + '4449c5697b326919703bac031cae7f60'
PUBLIC_KEY = 'd75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a'
STAGING_PARENT = '/dev/shm'  # in memory: these tests check logic, not fsync latency


def frame(data):
    return capture.FRAME.pack(len(data)) + data


class HostCaptureTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory(dir=STAGING_PARENT)))
        self.key = self.root / 'invented-key.der'
        self.key.write_bytes(bytes.fromhex('302e020100300506032b657004220420' + SIGNING_SEED))
        self.staging = self.root / 'staging'
        self.staging.mkdir()
        self.files = (b'invented git bundle', b'{"overlay":"fixture"}\n', b'{"fixture":"invented"}\n')
        execution = 'cc5fa420-047a-47a3-9450-0b7342810cb6'
        self.request = {
            'project': 'fleet', 'task': '42f5d989-991a-44d6-a105-c61be0fa3839',
            'session': 'e9280db1-e3d9-4aba-95f9-f430d37e3f0b', 'execution': execution, 'version': 1,
            'job': capture.job_id(execution), 'nonce': '3' * 64, 'base': 'a' * 40,
            **dict(zip(('baseSha256', 'overlaySha256', 'fixtureSha256'), map(HASH, self.files))),
        }
        self.config = {
            'version': 1, 'host': 'pds18-native', 'clientUid': os.getuid(), 'publicKey': PUBLIC_KEY,
            'launchSha256': 'b' * 64,
            'producer': {'commit': 'a' * 40, 'version': '1.fixture', 'target': 'linux-amd64'},
            'runtime': {'imageSha256': '0' * 64, 'fontSha256': '1' * 64, 'lockSha256': '2' * 64,
                        'node': 'test-node', 'chromium': 'test-chromium', 'playwright': 'test-playwright'},
        }
        self.expires = int(time.time()) + 100
        self.procs = self.root / 'cgroup.procs'
        self.procs.write_text(f'{os.getpid()}\n')
        self.calls, self.errors = [], []
        shim = type('Shim', (service.Shim,), {'attempt': staticmethod(lambda root: service.attempt(root, self.procs))})
        self.shim = shim

    def signed(self, request=None, sign_request=None, mutation=None, expires=None):
        request = self.request if request is None else request
        signing = request if sign_request is None else sign_request
        expiry = self.expires if expires is None else expires
        installation = capture.installation_digest(self.config)
        message = b'fleet:design-capture-permit:v2\n' + capture.encode({
            'job': signing['job'], 'host': 'pds18-native', 'requestSha256': HASH(capture.encode(signing)),
            'installationSha256': installation, 'expiresAt': expiry,
        })
        if mutation:
            message = mutation(message)
        msg = self.root / 'invented-message'
        msg.write_bytes(message)
        signature = subprocess.check_output(['/usr/bin/openssl', 'pkeyutl', '-sign', '-keyform', 'DER', '-rawin',
                                             '-inkey', str(self.key), '-in', str(msg)], timeout=3)
        return frame(capture.encode({'expiresAt': expiry, 'installationSha256': installation,
                                     'signature': signature.hex()})) + frame(capture.encode(request))

    def wire(self, **kwargs):
        return b'FDC1' + self.signed(**kwargs) + b''.join(map(frame, self.files))

    def manifest(self, _client, *, expected_identity, expected_commit):
        self.assertEqual(expected_commit, self.request['base'])
        self.calls.append('manifest')

    def reply(self, archive=b'invented archive', commit=None):
        receipt = capture.encode({
            'version': 1, 'request': self.request, 'requestSha256': HASH(capture.encode(self.request)),
            'producer': {**self.config['producer'], 'commit': commit or self.request['base']},
            'runtime': self.config['runtime'],
            'source': {'sha256': '1' * 64, 'baseTree': '2' * 40, 'tree': '3' * 40, 'patchSha256': '4' * 64, 'archiveSha256': '5' * 64},
            'capture': {'name': 'capture.tar', 'bytes': len(archive), 'sha256': HASH(archive)},
        })
        return capture.REPLY.pack(b'FDR1', len(receipt), len(archive)) + receipt + archive

    def runner(self, *args):
        self.calls.append('start')
        self.assertEqual(len(list(self.staging.glob('run.fence.*'))), 1)
        return 0, self.reply()

    def exchange(self, raw, runner=None, config=None, staging=None, manifest=None):
        client, server = socket.socketpair()
        client.settimeout(3)
        server.setblocking(False)

        def receive():
            with server:
                try:
                    host.serve_capture(self.shim, server, staging or self.staging, runner=runner or self.runner,
                                       manifest_loader=manifest or self.manifest, config_loader=lambda _: config or self.config)
                except BaseException as error:
                    self.errors.append(error)
        thread = threading.Thread(target=receive, daemon=True)
        thread.start()
        data = bytearray()
        try:
            try:
                client.sendall(raw)
                while part := client.recv(65536):
                    data.extend(part)
            except (BrokenPipeError, ConnectionResetError):
                pass
        finally:
            client.close()
            thread.join(3)
            self.assertFalse(thread.is_alive())
        return bytes(data)

    def test_valid_capture_returns_the_receipt_then_the_same_permit_is_refused(self):
        wire = self.wire()
        self.assertEqual(self.exchange(wire), self.reply())
        self.assertEqual(self.calls, ['manifest', 'start'])
        self.assertFalse(list(self.staging.glob('run.*')))
        self.assertEqual(self.exchange(wire), b'')
        self.assertIsInstance(self.errors[-1], ValueError)
        self.assertRegex(str(self.errors[-1]), 'already been spent')
        self.assertEqual(self.calls.count('start'), 1)

    def test_forged_and_malformed_permits_never_start_the_designer(self):
        other = {**self.request, 'nonce': '4' * 64}
        for name, raw, config in (
            ('wrong peer uid', self.wire(), {**self.config, 'clientUid': os.getuid() + 1}),
            ('forged: wrong key', self.wire(), {**self.config, 'publicKey': '2' * 64}),
            ('forged: other installation', self.wire(), {**self.config, 'runtime': {**self.config['runtime'], 'node': 'other'}}),
            ('forged: purpose', self.wire(mutation=lambda m: m.replace(b'capture-permit', b'preview-permit')), self.config),
            ('forged: host', self.wire(mutation=lambda m: m.replace(b'pds18-native', b'another-host')), self.config),
            ('forged: signed other request', self.wire(request=other, sign_request=self.request), self.config),
            ('forged: signature bytes', self.wire(mutation=lambda m: m + b'x'), self.config),
            ('wrong durable job', self.wire(request={**self.request, 'job': self.request['task']}), self.config),
            ('expired', self.wire(expires=int(time.time()) - 1), self.config),
            ('too far in future', self.wire(expires=int(time.time()) + 1000), self.config),
            ('protected protocol on the capture socket', b'FVMQ', self.config),
            ('oversized permit', b'FDC1' + struct.pack('>I', 1025), self.config),
            ('unapproved release', self.wire(request={**self.request, 'base': 'd' * 40}), self.config),
        ):
            with self.subTest(name=name):
                self.assertEqual(self.exchange(raw, config=config), b'')
        self.assertEqual(self.calls, [])

    def test_wrong_input_bytes_are_refused_and_the_spent_permit_is_not_reissued(self):
        ticket = b'FDC1' + self.signed()
        for name, payload in (
            ('input digest', frame(b'substituted') + b''.join(map(frame, self.files[1:]))),
            ('oversized bundle', struct.pack('>I', capture.FILES[1][1] + 1)),
            ('extra input', b''.join(map(frame, self.files)) + b'added bytes'),
        ):
            with self.subTest(name=name), tempfile.TemporaryDirectory(dir=STAGING_PARENT) as directory:
                self.assertEqual(self.exchange(ticket + payload, staging=Path(directory)), b'')
                self.assertEqual(self.exchange(self.wire(), staging=Path(directory)), b'')
        self.assertEqual(self.calls, [])

    def test_ledger_survives_wall_clock_rollback_and_refuses_unsafe_files(self):
        host.spend_permit(self.staging, self.request['job'], 110, 100)
        host.spend_permit(self.staging, self.request['task'], 130, 115)
        with self.assertRaisesRegex(ValueError, 'stale'):
            host.spend_permit(self.staging, self.request['job'], 110, 101)
        with self.assertRaisesRegex(ValueError, 'already been spent'):
            host.spend_permit(self.staging, self.request['task'], 130, 116)
        (self.staging / 'capture-permits.sqlite3').chmod(0o644)
        with self.assertRaisesRegex(ValueError, 'ownership or mode'):
            host.spend_permit(self.staging, 'another', 140, 117)

    def test_ledger_row_is_on_disk_before_the_designer_starts(self):
        def runner(*args):
            import sqlite3
            rows = sqlite3.connect(self.staging / 'capture-permits.sqlite3').execute('SELECT job FROM spent').fetchall()
            self.assertEqual(rows, [(self.request['job'],)])
            return 3, b''
        self.exchange(self.wire(), runner=runner)

    def test_launch_manifest_and_result_binding(self):
        def wrong_launch(*_, **_kw):
            raise ValueError('launch digest mismatch')
        self.assertEqual(self.exchange(self.wire(), manifest=wrong_launch), b'')
        self.assertEqual(self.calls, [])
        good = self.reply()
        for output in (good[:-1], good + b'junk', self.reply(commit='d' * 40), good[:-1] + bytes([good[-1] ^ 1])):
            with self.subTest(output=len(output)), tempfile.TemporaryDirectory(dir=STAGING_PARENT) as directory:
                self.assertEqual(self.exchange(self.wire(), staging=Path(directory), runner=lambda *_: (0, output)),
                                 capture.REPLY.pack(b'FDE1', capture.FAIL_RESULT, 0))

    def test_failure_phases_and_diagnostic(self):
        for code, status, body in ((capture.FAIL_TOOLCHAIN, 3, b''), (capture.FAIL_DESIGNER, 2, b'designer exit 1\nstderr line\n')):
            with self.subTest(code=code), tempfile.TemporaryDirectory(dir=STAGING_PARENT) as directory:
                self.assertEqual(self.exchange(self.wire(), staging=Path(directory), runner=lambda *_: (status, body)),
                                 capture.REPLY.pack(b'FDE1', code, len(body)) + body)

    def test_a_survivor_in_the_cgroup_keeps_the_fence_and_withholds_output(self):
        self.procs.write_text(f'{os.getpid()}\n999999\n')
        real = service.require_no_job_processes
        with patch.object(service, 'require_no_job_processes', lambda procs=None, wait=0: real(procs, 0.05)):
            self.assertEqual(self.exchange(self.wire()), b'')
        self.assertIsInstance(self.errors[-1], service.CleanupUnconfirmed)
        self.assertEqual(len(list(self.staging.glob('run.fence.*'))), 1)

    def test_host_launch_manifest_binds_the_installed_release(self):
        release = self.root / 'release'
        release.mkdir()
        (release / 'release.json').write_text(json.dumps({'commit': 'a' * 40}))
        launch = self.root / 'launch.json'
        launch.write_bytes(capture.encode({'version': 1, 'releaseCommit': 'a' * 40}))
        digest = hashlib.sha256(launch.read_bytes()).digest()
        owned = lambda path: os.open(path, os.O_RDONLY)  # the fixture is not root-owned
        with patch.object(service, 'trusted_file', owned):
            service.manifest_loader(None, expected_identity=digest, expected_commit='a' * 40, launch=launch, release=release)
            for name, identity, commit in (('launch digest', b'x' * 32, 'a' * 40), ('producer commit', digest, 'd' * 40)):
                with self.subTest(name), self.assertRaises(ValueError):
                    service.manifest_loader(None, expected_identity=identity, expected_commit=commit, launch=launch, release=release)
            (release / 'release.json').write_text(json.dumps({'commit': 'd' * 40}))
            with self.subTest('other installed release'), self.assertRaises(ValueError):
                service.manifest_loader(None, expected_identity=digest, expected_commit='a' * 40, launch=launch, release=release)

    def test_trusted_file_refuses_files_not_owned_by_root(self):
        path = self.root / 'config'
        path.write_text('{}')
        with self.assertRaisesRegex(ValueError, 'untrusted'):
            service.trusted_file(str(path))

    def test_runner_stages_the_four_inputs_runs_the_designer_with_host_env_and_cleans_up(self):
        seen = {}

        def designer(args, env, seconds, alive):
            seen.update(args=args, env=env, seconds=seconds)
            names = sorted(p.name for p in Path(args[args.index('--job-input') + 1]).iterdir())
            self.assertEqual(names, ['base.bundle', 'fixture.json', 'overlay.json', 'request.json'])
            out = Path(args[args.index('--out') + 1])
            out.mkdir()
            (out / 'receipt.json').write_bytes(b'{"receipt":1}')
            (out / 'capture.tar').write_bytes(b'archive')
            return 0, tempfile.TemporaryFile()
        payload = tempfile.TemporaryFile()
        payload.write(frame(capture.encode(self.request)) + b''.join(map(frame, self.files)))
        payload.seek(0)
        client, _peer = pair = socket.socketpair()
        scratch = self.root / 'scratch'
        scratch.mkdir()
        with patch.object(service, 'SCRATCH', str(scratch)), patch.object(service, 'NODE', '/pinned/node'):
            status, result = service.run_host(client, capture.OPERATION, b'n' * 32, b'h' * 32, payload,
                                              self.staging, designer=designer)
        self.assertEqual(status, 0)
        self.assertEqual(result, capture.REPLY.pack(b'FDR1', 13, 7) + b'{"receipt":1}' + b'archive')
        self.assertEqual(seen['args'][0], '/pinned/node')
        self.assertEqual(seen['env']['FLEET_DESIGN_RENDERER_BACKEND'], 'host')
        self.assertTrue(seen['env']['TMPDIR'].startswith(str(scratch)))
        self.assertEqual(list(scratch.iterdir()) + list(self.staging.iterdir()), [])

    def test_designer_failure_and_timeout_return_a_diagnostic_not_output(self):
        for code, head in ((1, b'designer exit 1\n'), (None, b'designer timed out\n')):
            with self.subTest(code=code):
                def designer(args, env, seconds, alive, code=code):
                    out = tempfile.TemporaryFile()
                    out.write(b'line from the designer\n')
                    return code, out
                payload = tempfile.TemporaryFile()
                payload.write(frame(capture.encode(self.request)) + b''.join(map(frame, self.files)))
                payload.seek(0)
                pair = socket.socketpair()
                with tempfile.TemporaryDirectory(dir=STAGING_PARENT) as scratch, patch.object(service, 'SCRATCH', scratch):
                    status, body = service.run_host(pair[0], capture.OPERATION, b'n' * 32, b'h' * 32,
                                                    payload, self.staging, designer=designer)
                self.assertEqual((status, body), (2, head + b'line from the designer\n'))

    def test_a_client_that_disconnects_mid_run_kills_the_designer(self):
        mine, theirs = socket.socketpair()
        mine.setblocking(False)
        threading.Timer(0.5, theirs.close).start()
        pids = self.root / 'pid'
        with tempfile.TemporaryDirectory(dir=STAGING_PARENT) as scratch, patch.object(service, 'SCRATCH', scratch):
            payload = tempfile.TemporaryFile()
            payload.write(frame(capture.encode(self.request)) + b''.join(map(frame, self.files)))
            payload.seek(0)
            started = time.monotonic()
            with patch.object(service, 'designer_args', return_value=['/bin/sh', '-c', f'echo $$ > {pids}; exec sleep 30']), \
                    self.assertRaises(EOFError):
                service.run_host(mine, capture.OPERATION, b'n' * 32, b'h' * 32, payload, self.staging)
        elapsed = time.monotonic() - started
        self.assertTrue(pids.exists(), 'the designer started before the disconnect')
        self.assertGreater(elapsed, 0.4)
        self.assertLess(elapsed, 5)
        with self.assertRaises(ProcessLookupError):
            os.kill(int(pids.read_text()), 0)

    def test_runner_refuses_any_other_operation(self):
        with self.assertRaises(ValueError):
            service.run_host(None, 1, b'n' * 32, b'h' * 32, None, self.staging)

    def test_a_second_connection_while_busy_gets_FDB1(self):
        listener = socket.socket(socket.AF_UNIX)
        path = str(self.root / 's.sock')
        listener.bind(path)
        listener.listen(2)
        release, running, stop = threading.Event(), threading.Event(), threading.Event()

        def handler(_connection):
            running.set()
            release.wait(3)
        loop = threading.Thread(target=service.schedule, args=(listener, handler, stop), daemon=True)
        loop.start()
        first = socket.socket(socket.AF_UNIX)
        first.connect(path)
        self.assertEqual(first.recv(4), b'FDCA')
        self.assertTrue(running.wait(2))
        second = socket.socket(socket.AF_UNIX)
        second.settimeout(2)
        second.connect(path)
        self.assertEqual(second.recv(4), b'FDB1')
        release.set()
        stop.set()
        loop.join(5)
        for s in (first, second, listener):
            s.close()


class UnitTests(unittest.TestCase):
    def test_the_unit_bounds_memory_and_has_no_network_or_capability(self):
        unit = (ROOT / 'fleet-design-host-capture.service').read_text()
        for line in ('User=fleet-render', 'MemoryMax=2G', 'MemorySwapMax=0', 'PrivateNetwork=yes', 'NoNewPrivileges=yes',
                     'CapabilityBoundingSet=', 'ProtectSystem=strict', 'RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK',
                     'TemporaryFileSystem=/tmp:size=256M,mode=1777,nosuid,nodev,noexec', 'PrivatePIDs=yes'):
            self.assertIn(line, unit.splitlines())
        for hidden in ('/run/credentials', '/etc/credstore.encrypted', '/var/lib/fleet-design-verifier'):
            self.assertRegex(unit, rf'(?m)^InaccessiblePaths=.*-{hidden}( |$)')
        self.assertIn('ExecStart=' + admin.node_path() + ' ', (ROOT / 'fleet-design-verifier.service').read_text())
        sock = (ROOT / 'fleet-design-host-capture.socket').read_text()
        for line in ('ListenStream=/run/fleet-design-capture/broker.sock', 'SocketGroup=fleet-design-capture-client',
                     'SocketMode=0660', 'SocketUser=root', 'Service=fleet-design-host-capture.service'):
            self.assertIn(line, sock.splitlines())


class AdminTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory(dir=STAGING_PARENT))).resolve()
        self.paths = admin.Paths(self.root)
        self.calls = []

    def test_both_sides_of_the_pin_carry_the_launch_digest_the_service_checks(self):
        producer = {'commit': 'a' * 40, 'version': '1.fixture', 'target': 'linux-amd64'}
        runtime = {'imageSha256': '0' * 64, 'fontSha256': '1' * 64, 'lockSha256': '2' * 64, 'node': 'n', 'chromium': 'c', 'playwright': 'p'}
        config = admin.host_config(producer, runtime, 1006, PUBLIC_KEY)
        path = self.root / 'capture.json'
        path.write_bytes(admin.encode(config))
        with patch.object(service.Shim, 'trusted_file', staticmethod(lambda p: os.open(p, os.O_RDONLY))):
            self.assertEqual(host.configuration(service.Shim, str(path)), config)
        self.assertEqual(config['launchSha256'], HASH(admin.launch_bytes(producer)))
        coordinator = admin.installation(config, '/release/base.bundle', '3' * 64)
        self.assertEqual(capture.installation_digest(coordinator), capture.installation_digest(config))

    def test_the_acceptance_units_are_the_release_units_on_a_throwaway_socket_and_state(self):
        account = type('Account', (), {'pw_uid': 1006, 'pw_gid': 1006})
        units = admin.qualify_units('/run/x', account)
        for name, text in units.items():
            shipped = (ROOT / name.replace('-qualify', '')).read_text()
            # Every isolation and limit line is the shipped one.
            changed = [l for l in shipped.splitlines() if l not in text.splitlines()]
            self.assertTrue(all(l.split('=')[0] in ('ConditionPathExists', 'Conflicts', 'ListenStream', 'SocketGroup', 'DirectoryMode',
                                                    'ExecStartPost', 'Service', 'RequiresMountsFor', 'StateDirectory') for l in changed), changed)
            self.assertNotIn('/run/fleet-design-capture', text)
            self.assertNotIn('/var/lib/fleet-design-capture ', text)

    def test_rollback_restores_every_saved_file_and_unit_state(self):
        p = self.paths
        p.launch.parent.mkdir(parents=True)
        p.launch.write_text('{"releaseCommit":"old"}')
        states = {admin.SOCKET_UNIT: ('active', 'enabled')}

        def show(unit, prop):
            active, enabled = states.get(unit, ('inactive', ''))
            return {'ActiveState': active, 'UnitFileState': enabled}.get(prop, '')
        with patch.object(admin, 'show', show), patch.object(admin.signal, 'signal'), \
                patch.object(admin, 'release_identity', lambda _: {'commit': 'old'}), \
                patch.object(admin, 'run', lambda *a, **k: self.calls.append(' '.join(a[1:])) or ''):
            files = {p.launch: b'new', p.installation: b'new', p.units / admin.SOCKET_UNIT: b'new'}
            folder = admin.backup(p, files)
            admin.write(p.pending, folder.name.encode())
            for path, data in files.items():
                admin.write(path, data)
            admin.rollback(p)
        self.assertEqual(p.launch.read_text(), '{"releaseCommit":"old"}')
        self.assertFalse(any(path.exists() for path in (p.installation, p.units / admin.SOCKET_UNIT, p.pending)))
        order = [self.calls.index(c) for c in (f'stop {admin.SOCKET_UNIT} {admin.SERVICE_UNIT}', f'enable {admin.SOCKET_UNIT}', f'start {admin.SOCKET_UNIT}')]
        self.assertEqual(order, sorted(order))

    def test_rollback_refuses_a_backup_of_the_retired_vm_path(self):
        folder = self.paths.backups / '20261222T000000Z'
        folder.mkdir(parents=True)
        self.paths.launch.parent.mkdir(parents=True)
        self.paths.launch.write_text('live')
        off, on = {'active': False, 'enabled': False}, {'active': True, 'enabled': True}
        state = {'files': {str(self.paths.launch): None}, 'units': {admin.VM_SOCKET: on, 'fleet-design-vm.service': on, admin.SOCKET_UNIT: off}}
        (folder / 'state.json').write_text(json.dumps(state))
        with patch.object(admin, 'run', lambda *a, **k: self.calls.append(a) or ''), patch.object(admin.signal, 'signal'), \
                patch.object(admin, 'show', lambda *_: ''):
            with self.assertRaisesRegex(SystemExit, 'the VM served captures'):
                admin.rollback(self.paths)
            self.assertEqual((self.paths.launch.read_text(), self.calls), ('live', []))
            # The second install of the older tool: the VM broker still ran, but the host socket served captures.
            state['units'][admin.VM_SOCKET] = off
            (folder / 'state.json').write_text(json.dumps(state))
            admin.rollback(self.paths)
        self.assertFalse(self.paths.launch.exists())

    def test_install_refuses_while_the_vm_socket_is_active(self):
        with patch.object(admin, 'problems', lambda _: []), \
                patch.object(admin, 'show', lambda unit, _: 'active' if unit == admin.VM_SOCKET else 'inactive'), \
                self.assertRaisesRegex(SystemExit, 'still serves the VM'):
            admin.install(self.paths)


class ScheduleTests(unittest.TestCase):
    def test_a_cleanup_that_fails_during_accept_admits_no_further_job(self):
        ending, entered, owner, starts = threading.Event(), threading.Event(), [], []

        def handler(_client):
            starts.append(1)
            owner.append(threading.current_thread())
            entered.set()
            ending.wait(3)
            raise service.CleanupUnconfirmed('invented teardown failure')

        with tempfile.TemporaryDirectory(dir='/tmp') as folder, socket.socket(socket.AF_UNIX) as sock:
            address = str(Path(folder) / 's')
            sock.bind(address)
            sock.listen(2)

            class Listener:
                calls = 0

                def fileno(self):
                    return sock.fileno()

                def accept(self):
                    incoming = sock.accept()
                    self.calls += 1
                    if self.calls == 2:  # the owner ends between select and the admission decision
                        ending.set()
                        owner[0].join(2)
                    return incoming

            ended = []

            def loop():
                try:
                    service.schedule(Listener(), handler, threading.Event())
                except SystemExit as error:
                    ended.append(error.code)
            thread = threading.Thread(target=loop, daemon=True)
            thread.start()
            with socket.socket(socket.AF_UNIX) as first, socket.socket(socket.AF_UNIX) as second:
                first.connect(address)
                self.assertTrue(entered.wait(2))
                second.settimeout(2)
                second.connect(address)
                self.assertEqual(second.recv(4), b'')
            thread.join(3)
        self.assertEqual((starts, ended), ([1], [1]))


class OutputTests(unittest.TestCase):
    def test_a_failed_run_keeps_a_redacted_tail(self):
        # A designer that prints exactly 64 KiB keeps all of it: the header is extra.
        exact = tempfile.TemporaryFile()
        exact.write(b'a' * capture_output.TAIL_MAX)
        self.assertEqual(capture_output.diagnostic(exact, 1, False), b'designer exit 1\n' + b'a' * capture_output.TAIL_MAX)
        # A credential cut by the 64 KiB boundary is redacted whole.
        cut = tempfile.TemporaryFile()
        cut.write(b'token=' + b'S' * 100 + b'\n' + b'b' * (capture_output.TAIL_MAX - 50))
        self.assertNotIn(b'SSS', capture_output.diagnostic(cut, 1, False))
        small = tempfile.TemporaryFile()
        small.write(b'out line\nknown stderr line token=abcdefgh1234 sk-abcdefghij\x01\n')
        text = capture_output.diagnostic(small, 1, False)
        self.assertEqual(text, b'designer exit 1\nout line\nknown stderr line token=[redacted] [redacted]\n')
        self.assertTrue(capture_output.diagnostic(small, None, True).startswith(b'designer timed out\n'))

    def test_redacts_every_shared_secret_shape(self):
        # The same cases run against the executor's copy in go/contract/secret_patterns_test.go.
        cases = json.loads((ROOT / 'secret-patterns.cases.json').read_text(encoding='utf-8'))
        self.assertGreater(len(cases), 0)
        for case in cases:
            with self.subTest(case['shape']):
                self.assertEqual(capture_output.redact(case['text'].encode()).decode(), case['want'])
                with tempfile.TemporaryFile() as output:
                    output.write(case['text'].encode())
                    self.assertEqual(capture_output.diagnostic(output, 1, False), b'designer exit 1\n' + case['want'].encode())

    def test_drops_the_line_cut_by_the_window_start(self):
        # The read window starts 100 bytes into a token's value, so its name is outside the window. Later
        # redactions shrink the text by more than the margin, which pulls that first line into the kept tail:
        # only dropping the cut line keeps the rest of the value out.
        later = (b'token=' + b'A' * 1000 + b'\n') * 6
        rest = b'\n' + later + b'b' * (capture_output.TAIL_MAX + capture_output.REDACT_MARGIN - 100 - 1 - len(later))
        with tempfile.TemporaryFile() as output:
            output.write(b'x' * 5000 + b'token=' + b'S' * 200 + rest)
            text = capture_output.diagnostic(output, 1, False)
        self.assertNotIn(b'S', text)
        self.assertIn(b'token=[redacted]\n' * 6, text)

    def test_redaction_stays_linear_on_long_lines(self):
        started = time.monotonic()
        for line in (b'a.' * 40000, b'a:' * 40000, b'key' * 25000, b'x' * 70000 + b'@'):
            with tempfile.TemporaryFile() as output:
                output.write(line)
                capture_output.diagnostic(output, 1, False)
        self.assertLess(time.monotonic() - started, 10)


if __name__ == '__main__':
    unittest.main()
