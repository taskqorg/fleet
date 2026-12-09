#!/usr/bin/env python3
"""Fixed VM framing and fail-closed behavior; no VM or host services are started."""
import hashlib
import importlib.util
import io
import os
from pathlib import Path
from unittest.mock import patch
import socket
import struct
import subprocess
import tempfile
import threading
import time
import unittest

ROOT = Path(__file__).resolve().parents[2]
def load(name, path):
    spec = importlib.util.spec_from_file_location(name, ROOT / path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module
broker = load('broker', 'deploy/design-verifier/vm-broker.py')
guest = load('guest', 'deploy/design-verifier/vm-guest.py')
H = lambda b: hashlib.sha256(b).digest()


class TransportTests(unittest.TestCase):
    def setUp(self):
        # This fixture runs outside the protected service cgroup.
        self.cgroup = patch.object(broker, 'require_empty_job_cgroup', return_value=None)
        self.cgroup.start()
        self.addCleanup(self.cgroup.stop)

    def request(self, op, nonce, body=b'', digest=None):
        return broker.REQUEST.pack(b'FVMQ', 1, op, b'\0\0', nonce, len(body), digest or H(body)) + body

    def test_image_format_rejects_external_data_and_backing(self):
        import json
        valid = {'format': 'qcow2', 'virtual-size': 12 * 1024**3}
        broker.validate_image_info(json.dumps([valid]).encode())
        broker.validate_image_info(json.dumps([{**valid, 'virtual-size': 25 * 1024**3}]).encode())
        for image in ({**valid, 'backing-filename': '/other'}, {**valid, 'format':'raw'},
                      {**valid, 'format-specific': {'data': {'data-file':'/other'}}},
                      {**valid, 'virtual-size': 26 * 1024**3}):
            with self.assertRaises(ValueError):
                broker.validate_image_info(json.dumps([image]).encode())
        with self.assertRaises(ValueError):
            broker.validate_image_info(json.dumps([valid, valid]).encode())

    def test_qmp_negotiation_uses_one_boot_deadline_and_disconnect(self):
        qmp, peer = socket.socketpair(); client, remote = socket.socketpair()
        class Process:
            def poll(self): return None
        def slow():
            try:
                for c in b'{"QMP":{}}\n':
                    peer.send(bytes([c])); time.sleep(0.04)
            except OSError: pass
        thread = threading.Thread(target=slow); thread.start()
        try:
            with self.assertRaises(TimeoutError):
                broker.qmp_negotiate(qmp, Process(), client, time.monotonic()+0.12)
        finally:
            qmp.close(); peer.close(); client.close(); remote.close(); thread.join(timeout=2)
        qmp, peer = socket.socketpair(); client, remote = socket.socketpair(); remote.close()
        try:
            with self.assertRaises(EOFError): broker.qmp_negotiate(qmp, Process(), client, time.monotonic()+1)
        finally:
            qmp.close(); peer.close(); client.close()

    def test_qmp_connect_respects_deadline_with_full_unix_backlog(self):
        class Process:
            def poll(self): return None
        # Keep the filesystem socket address short even under a deeply nested TMPDIR.
        with tempfile.TemporaryDirectory(dir='/tmp') as root, socket.socket(socket.AF_UNIX) as listener, \
                socket.socket(socket.AF_UNIX) as filler:
            path = str(Path(root) / 'qmp.sock')
            listener.bind(path)
            listener.listen(0)
            filler.connect(path)
            client, peer = socket.socketpair()
            outcome = []
            def connect():
                try:
                    with broker.connect_qmp(path, Process(), client, time.monotonic() + 0.1):
                        outcome.append('connected')
                except TimeoutError:
                    outcome.append('timeout')
            thread = threading.Thread(target=connect)
            try:
                thread.start()
                thread.join(1)
                self.assertEqual(outcome, ['timeout'])
            finally:
                # Drain the queue if a regression blocks in connect.
                listener.settimeout(1)
                with listener.accept()[0]:
                    pass
                thread.join(1)
                client.close(); peer.close()

    def test_qmp_negotiation_accepts_complete_exchange(self):
        qmp, peer = socket.socketpair(); client, remote = socket.socketpair()
        class Process:
            def poll(self): return None
        def guest():
            peer.sendall(b'{"QMP":{}}\r\n')
            data = bytearray()
            while not data.endswith(b'\n'): data.extend(peer.recv(1024))
            peer.sendall(b'{"return":{}}\r\n')
        thread = threading.Thread(target=guest); thread.start()
        try: broker.qmp_negotiate(qmp, Process(), client, time.monotonic()+2)
        finally:
            thread.join(timeout=2); qmp.close(); peer.close(); client.close(); remote.close()
        self.assertFalse(thread.is_alive())

    def test_process_cleanup_attempts_reap_after_kill_failure(self):
        from unittest.mock import patch
        called = []
        class Process:
            pid = 123
            def poll(self): return None
            def wait(self, timeout): called.append('wait')
        def kill(_pid, sig):
            called.append('kill' if sig else 'probe')
            if sig: raise PermissionError('fixture')
            raise ProcessLookupError()
        with patch.object(broker.os, 'killpg', side_effect=kill):
            self.assertFalse(broker.cleanup_process(Process(), 1))
        self.assertEqual(called, ['kill', 'wait', 'probe'])

    def test_attempt_cleanup_closes_every_input_and_checks_cgroup_on_error(self):
        from unittest.mock import patch
        calls = []
        class Payload:
            def close(self): calls.append('payload'); raise OSError('fixture')
        with tempfile.TemporaryDirectory() as root:
            with patch.object(broker, 'send_all'), patch.object(broker, 'read_request', return_value=(1,0,H(b''),Payload())), \
                 patch.object(broker, 'client_alive'), patch.object(broker.os, 'close', side_effect=lambda fd:calls.append(fd)), \
                 patch.object(broker, 'require_empty_job_cgroup', side_effect=lambda:calls.append('cgroup')):
                with self.assertRaises(broker.CleanupUnconfirmed):
                    broker.serve(None, lambda _: (b'i'*32, 11, 12), lambda *_:(0,b''), root)
            self.assertEqual(calls, ['payload',11,12,'cgroup'])
            self.assertEqual(len(list(Path(root).glob('run.fence.*'))),1)

    def test_manifest_close_error_cannot_clear_helper_cleanup_fence(self):
        import json
        from unittest.mock import patch
        digest = '0' * 64
        manifest = json.dumps({
            'version': 1, 'releaseCommit': 'a' * 40, 'goldenSha256': digest, 'biosSha256': digest,
            'releaseSha256': digest, 'guestWorkerSha256': digest, 'runtimeSha256': digest,
        }).encode()
        with tempfile.TemporaryDirectory() as root:
            with patch.object(broker, 'send_all'), patch.object(broker, 'read_request', return_value=(1,0,H(b''),io.BytesIO())), \
                    patch.object(broker, 'trusted_file', side_effect=[100, 101]), \
                    patch.object(broker.os, 'read', return_value=manifest), \
                    patch.object(broker, 'digest_file', return_value=digest), \
                    patch.object(broker, 'validate_image_fd', side_effect=broker.CleanupUnconfirmed('fixture helper')), \
                    patch.object(broker.os, 'close', side_effect=[None, OSError('fixture close')]):
                with self.assertRaises(broker.CleanupUnconfirmed):
                    broker.serve(None, root=root)
            self.assertEqual(len(list(Path(root).glob('run.fence.*'))), 1)

    def test_guest_fixed_request_and_response(self):
        nonce = b'n' * 32
        source = io.BytesIO(self.request(1, nonce))
        op, got_nonce, digest, payload = guest.read_request(source, tempfile.gettempdir())
        self.assertEqual((op, got_nonce, digest, payload.read()), (1, nonce, H(b''), b''))
        payload.close()
        for raw in (self.request(1, nonce, b'x'), self.request(3, nonce, b'abc', b'0' * 32), self.request(1, nonce)[:-1]):
            with self.assertRaises((ValueError, EOFError)):
                guest.read_request(io.BytesIO(raw), tempfile.gettempdir())
        source = io.BytesIO(self.request(1, nonce))
        guest.serve(source, tempfile.gettempdir(), lambda op, data, root: (0, b'{"probe":true}'))
        source.seek(broker.REQUEST.size)
        response = guest.RESPONSE.unpack(source.read(guest.RESPONSE.size))
        self.assertEqual(response[3:8], (0, b'\0', nonce, H(b''), b'\0' * 32))
        self.assertEqual(source.read(), b'{"probe":true}')

    def test_authorized_socket_challenge_and_post_cleanup_reply(self):
        client, server = socket.socketpair()
        order = []
        def runner(c, op, nonce, digest, payload, fd, bios_fd, root):
            self.assertEqual(payload.read(), b'')
            order.extend(['job', 'shutdown', 'reap', 'cleanup'])
            return 0, b'{"ready":true}'
        def work():
            with server:
                broker.serve(server, lambda _client: (b'i' * 32, os.open('/dev/null', os.O_RDONLY), os.open('/dev/null', os.O_RDONLY)), runner, tempfile.gettempdir())
        thread = threading.Thread(target=work); thread.start()
        challenge = broker.recv_exact(client, 40, time.monotonic() + 3)
        self.assertEqual(challenge[:8], b'FVMB\x01\0\0\0')
        nonce = challenge[8:]
        client.sendall(self.request(1, nonce))
        header = broker.RESPONSE.unpack(broker.recv_exact(client, 144, time.monotonic() + 3))
        self.assertEqual(order, ['job', 'shutdown', 'reap', 'cleanup'])
        self.assertEqual((header[2], header[3], header[5], header[6], header[7]), (1, 0, nonce, H(b''), b'i' * 32))
        self.assertEqual(broker.recv_exact(client, header[8], time.monotonic() + 3), b'{"ready":true}')
        self.assertEqual(client.recv(1), b'')
        client.close(); thread.join(timeout=3); self.assertFalse(thread.is_alive())

    def test_qualification_requires_root_and_exact_signed_broker_and_launch(self):
        class Peer:
            def __init__(self, connection, uid):
                self.connection, self.uid = connection, uid

            def getsockopt(self, level, name, size):
                self.assert_peer(level, name, size)
                return struct.pack('3i', 1, self.uid, self.uid)

            @staticmethod
            def assert_peer(level, name, size):
                if (level, name, size) != (socket.SOL_SOCKET, socket.SO_PEERCRED, 12):
                    raise ValueError('expected kernel peer credentials')

            def __getattr__(self, name):
                return getattr(self.connection, name)

        launch, body = b'i' * 32, struct.pack('>IIB', 990, 990, 31)
        for uid, approved_broker, approved_launch, variant in (
            (99, broker.BROKER_SHA, launch, 'non_root'),
            (0, b'b' * 32, launch, 'wrong_broker'),
            (0, broker.BROKER_SHA, b'x' * 32, 'wrong_launch'),
            (0, broker.BROKER_SHA, launch, 'wrong_golden'),
            (0, broker.BROKER_SHA, launch, 'legacy_request'),
            (0, broker.BROKER_SHA, launch, 'no_start'),
            (0, broker.BROKER_SHA, launch, 'wrong_start'),
            (0, broker.BROKER_SHA, launch, 'valid'),
        ):
            with self.subTest(variant=variant):
                client, server = socket.socketpair()
                ran, errors = [], []

                def manifest(_, *, expected_identity):
                    if expected_identity != launch:
                        raise ValueError('launch differs')
                    if variant == 'wrong_golden':
                        raise ValueError('golden digest mismatch')
                    return launch, os.open('/dev/null', os.O_RDONLY), os.open('/dev/null', os.O_RDONLY)

                def run(_, op, nonce, digest, payload, fd, bios, root):
                    ran.append(op)
                    self.assertEqual(payload.read(), launch + broker.BROKER_SHA)
                    return 0, body

                def work():
                    with server:
                        try:
                            broker.serve(Peer(server, uid), manifest, run, tempfile.gettempdir())
                        except (ValueError, EOFError) as error:
                            errors.append(error)

                with client:
                    thread = threading.Thread(target=work)
                    thread.start()
                    challenge = broker.recv_exact(client, 40, time.monotonic() + 3)
                    request = self.request(6, challenge[8:], approved_launch + approved_broker)
                    client.sendall(request if variant == 'legacy_request' else b'FVQP' + request[4:])
                    if variant in ('valid', 'no_start', 'wrong_start'):
                        ready = broker.recv_exact(client, 104, time.monotonic() + 3)
                        self.assertEqual(ready, b'FVQA\x01\0\0\0' + challenge[8:] + launch + broker.BROKER_SHA)
                        self.assertEqual(ran, [])
                        if variant == 'no_start':
                            client.shutdown(socket.SHUT_WR)
                        elif variant == 'wrong_start':
                            client.sendall(b'FVQG\x01\0\0\0' + bytes(32))
                        else:
                            client.sendall(b'FVQG\x01\0\0\0' + challenge[8:])
                    if variant == 'valid':
                        response = broker.RESPONSE.unpack(broker.recv_exact(client, 144, time.monotonic() + 3))
                        self.assertEqual((response[2], response[3], response[7], response[8]), (6, 0, launch, 9))
                        self.assertEqual(broker.recv_exact(client, 9, time.monotonic() + 3), body)
                        self.assertEqual(ran, [6])
                        self.assertEqual(errors, [])
                    else:
                        try:
                            self.assertEqual(client.recv(1), b'')
                        except ConnectionResetError:
                            pass  # Rejection can close before receiving the body.
                        self.assertEqual(ran, [])
                        self.assertEqual(len(errors), 1)
                    thread.join(timeout=3)
                    self.assertFalse(thread.is_alive())

    def test_qualification_guest_fixture_is_removed_on_success_and_failure(self):
        readiness = load('readiness', 'deploy/design-verifier/vm-readiness.py')
        with tempfile.TemporaryDirectory() as tmp:
            state = Path(tmp)
            def worker():
                fixture = state / 'readiness/input/fixture'
                self.assertEqual(fixture.read_bytes(), b'fleet-renderer-readiness\n')
                self.assertEqual(fixture.stat().st_mode & 0o777, 0o440)
                self.assertEqual((state / 'readiness/results').stat().st_mode & 0o777, 0o700)
                return 0, b'fixture'
            with patch.object(readiness, 'STATE', state), patch.object(readiness.os, 'chown'):
                self.assertEqual(readiness.stage(worker), (0, b'fixture'))
                self.assertEqual(list(state.iterdir()), [])
                with self.assertRaises(TimeoutError):
                    readiness.stage(lambda: (_ for _ in ()).throw(TimeoutError()))
                self.assertEqual(list(state.iterdir()), [])

    def test_real_js_client_and_python_broker_framing(self):
        module = Path(os.environ.get('T199_CLIENT_MODULE', str(ROOT / 'deploy/design-verifier/vm-backend.mjs')))
        if not module.is_file():
            self.skipTest('client lands from the parallel T199 branch')
        with tempfile.TemporaryDirectory(dir='/tmp') as root:
            path = str(Path(root) / 'broker.sock')
            listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            listener.bind(path); listener.listen(1)
            errors = []
            def serve():
                try:
                    client, _ = listener.accept()
                    with client:
                        broker.serve(client, lambda _client: (b'i' * 32, os.open('/dev/null', os.O_RDONLY), os.open('/dev/null', os.O_RDONLY)),
                                     lambda *_: (0, b'{"probe":"fixture"}'), root)
                except BaseException as error:
                    errors.append(error)
            thread = threading.Thread(target=serve, daemon=True); thread.start()
            js = """import { createConnection } from 'node:net';
import { pathToFileURL } from 'node:url';
const { vmBackend } = await import(pathToFileURL(process.argv[1]));
const v = vmBackend({launchSha256: '69'.repeat(32)}, {connect:()=>createConnection(process.argv[2]),deadlineOverride:5000});
const result = await v.run('render', ['--probe']);
if (result.toString() !== '{\"probe\":\"fixture\"}') throw Error('unexpected reply');
"""
            try:
                completed = subprocess.run(['node', '--input-type=module', '-e', js, str(module), path],
                                           capture_output=True, timeout=8)
                self.assertEqual(completed.returncode, 0, completed.stderr.decode())
                thread.join(timeout=2)
                self.assertFalse(thread.is_alive())
                self.assertEqual(errors, [])
            finally:
                listener.close()

    def test_invalid_request_never_reaches_vm(self):
        for kind in ('nonce', 'hash', 'oversize', 'extra'):
            client, server = socket.socketpair()
            nonce = b'n' * 32
            request = self.request(1, b'x' * 32 if kind == 'nonce' else nonce,
                                   b'x' if kind == 'oversize' else b'', b'x' * 32 if kind == 'hash' else None)
            client.sendall(request + (b'bad' if kind == 'extra' else b''))
            with self.assertRaises(ValueError, msg=kind):
                broker.read_request(server, nonce, tempfile.gettempdir(), time.monotonic() + 1)
            client.close(); server.close()

    def test_guest_ready_is_required_before_job_clock(self):
        guest_sock, peer = socket.socketpair(); client, cpeer = socket.socketpair()
        class Process:
            def poll(self): return None
        try:
            peer.sendall(b'FVGR\x01\0\0\0')
            broker.wait_guest_ready(guest_sock, Process(), client, time.monotonic() + 1)
            peer.sendall(b'notready')
            with self.assertRaises(ValueError): broker.wait_guest_ready(guest_sock, Process(), client, time.monotonic() + 1)
            with self.assertRaises(TimeoutError): broker.wait_guest_ready(guest_sock, Process(), client, time.monotonic() + 0.02)
            cpeer.close()
            with self.assertRaises(EOFError): broker.wait_guest_ready(guest_sock, Process(), client, time.monotonic() + 1)
        finally:
            for sock in (guest_sock, peer, client, cpeer): sock.close()

    def test_guest_shutdown_event_required_and_response_bound(self):
        qmp, qpeer = socket.socketpair(); worker, wpeer = socket.socketpair(); client, cpeer = socket.socketpair()
        nonce = b'n' * 32; body = b'{"ok":true}'
        wpeer.sendall(broker.RESPONSE.pack(b'FVMR', 1, 1, 0, b'\0', nonce, H(b''), b'\0' * 32, len(body), H(body)) + body)
        qpeer.sendall(b'{"event":"SHUTDOWN","data":{"guest":true,"reason":"guest-shutdown"}}\n')
        class Process:
            returncode = 0
            def poll(self): return 0
        self.assertEqual(broker.wait_guest_response(worker, qmp, Process(), client, 1, nonce, H(b''), time.monotonic() + 2), (0, body))
        for s in (qmp, qpeer, worker, wpeer, client, cpeer): s.close()

    def test_guest_failure_and_spoofed_shutdown_do_not_pass(self):
        for kind in ('wrong-digest', 'reboot', 'guest-identity'):
            qmp, qpeer = socket.socketpair(); worker, wpeer = socket.socketpair(); client, cpeer = socket.socketpair()
            nonce = b'n' * 32; body = b'{}'
            digest = b'x' * 32 if kind == 'wrong-digest' else H(body)
            identity = b'x' * 32 if kind == 'guest-identity' else b'\0' * 32
            wpeer.sendall(broker.RESPONSE.pack(b'FVMR', 1, 1, 0, b'\0', nonce, H(b''), identity, len(body), digest) + body)
            reason = 'guest-reset' if kind == 'reboot' else 'guest-shutdown'
            qpeer.sendall(('{"event":"SHUTDOWN","data":{"guest":true,"reason":"' + reason + '"}}\n').encode())
            class Process:
                returncode = 0
                def poll(self): return 0
            with self.assertRaises(ValueError, msg=kind):
                broker.wait_guest_response(worker, qmp, Process(), client, 1, nonce, H(b''), time.monotonic() + 2)
            for s in (qmp, qpeer, worker, wpeer, client, cpeer): s.close()

    def test_disconnected_client_stops_wait_for_guest(self):
        listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        client, peer = socket.socketpair(); peer.close()
        class Process:
            def poll(self): return None
        with self.assertRaises(EOFError):
            broker.await_guest(listener, Process(), client, time.monotonic() + 1)
        listener.close(); client.close()

    def test_unconfirmed_image_cleanup_leaves_durable_fence(self):
        preflight = load('preflight', 'deploy/design-verifier/vm-preflight.py')
        with tempfile.TemporaryDirectory() as root:
            with patch.object(broker, 'send_all'), \
                 patch.object(broker, 'read_request', return_value=(1, 0, H(b''), io.BytesIO())), \
                 patch.object(broker, 'load_manifest', side_effect=broker.CleanupUnconfirmed('helper could not be reaped')):
                with self.assertRaises(broker.CleanupUnconfirmed):
                    broker.serve(None, broker.load_manifest, root=root)
            self.assertEqual(len(list(Path(root).glob('run.fence.*'))), 1)
            with self.assertRaises(ValueError): preflight.check_clean_work(root)

    def test_run_directory_failure_keeps_fence_if_cgroup_cleanup_unconfirmed(self):
        real = tempfile.mkdtemp
        with tempfile.TemporaryDirectory() as root:
            def mkdir(*args, **kwargs):
                if kwargs.get('prefix') == 'run.': raise OSError('fixture mkdir failure')
                return real(*args, **kwargs)
            with patch.object(broker.tempfile, 'mkdtemp', side_effect=mkdir), \
                 patch.object(broker, 'send_all'), \
                 patch.object(broker, 'read_request', return_value=(1, 0, H(b''), io.BytesIO())), \
                 patch.object(broker, 'require_empty_job_cgroup', side_effect=RuntimeError('unconfirmed')):
                with self.assertRaises(broker.CleanupUnconfirmed):
                    broker.serve(None, lambda _: (b'i' * 32, os.open('/dev/null', os.O_RDONLY), os.open('/dev/null', os.O_RDONLY)), root=root)
            self.assertEqual(len(list(Path(root).glob('run.fence.*'))), 1)

    def test_image_helper_kill_failure_is_unconfirmed(self):
        class Helper:
            pid = 12345
            stdout = None
            def poll(self): return None
            def wait(self, timeout): return 0
        with patch.object(broker.subprocess, 'Popen', return_value=Helper()), \
             patch.object(broker.time, 'sleep', side_effect=TimeoutError('fixture timeout')), \
             patch.object(broker.os, 'killpg', side_effect=PermissionError('fixture kill failure')):
            with self.assertRaises(broker.CleanupUnconfirmed):
                broker.run_checked(['fixture'], None, 5)

    def test_cleanup_failure_cannot_send_success(self):
        client, server = socket.socketpair(); called = []
        def runner(*args): called.append('cleanup failed'); raise RuntimeError('cleanup')
        def work():
            with server:
                try: broker.serve(server, lambda _client: (b'i' * 32, os.open('/dev/null', os.O_RDONLY), os.open('/dev/null', os.O_RDONLY)), runner, tempfile.gettempdir())
                except RuntimeError: pass
        thread = threading.Thread(target=work); thread.start()
        nonce = broker.recv_exact(client, 40, time.monotonic() + 3)[8:]
        client.sendall(self.request(1, nonce))
        self.assertEqual(client.recv(1), b'')
        self.assertEqual(called, ['cleanup failed'])
        client.close(); thread.join(timeout=3)


if __name__ == '__main__': unittest.main()
