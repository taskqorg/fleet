#!/usr/bin/python3
"""Signed designer capture on the host, no VM (tight.md D4, T-FLT-1210).

Systemd owns the socket (fleet-design-host-capture.socket) and starts this service as fleet-render. The wire protocol,
the permit check, the spent-permit ledger and the receipt check are the ones of vm-capture.py and vm-capture-host.py,
unchanged: only the runner differs. The runner stages the four admitted inputs, runs the designer with the host
renderer (every build, render and compare job in bwrap: read-only binds, no network, own scratch tmpfs) and returns
the same FDR1 reply."""
import hashlib
import importlib.util
import os
from pathlib import Path
import select
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tempfile
import threading
import time
from contextlib import contextmanager

STATE = os.environ.get('STATE_DIRECTORY', '/var/lib/fleet-design-capture')
# Only the root-owned unit sets these two; the acceptance run of host-capture-admin.py names its own throwaway pair.
CAPTURE_SOCKET = os.environ.get('FLEET_DESIGN_CAPTURE_SOCKET', '/run/fleet-design-capture/broker.sock')
ETC = os.environ.get('FLEET_DESIGN_CAPTURE_ETC', '/etc/fleet-design-capture')
CONFIG = ETC + '/capture.json'
LAUNCH = ETC + '/launch.json'
RELEASE = '/opt/fleet-design-verifier/current'
NODE = os.environ.get('FLEET_DESIGN_NODE', '')
SCRATCH = '/tmp'  # the unit mounts a private 256 MiB tmpfs here
CGROUP = '/sys/fs/cgroup'
ENV = {'PATH': '/usr/bin:/bin', 'HOME': '/nonexistent', 'LANG': 'C.UTF-8', 'FLEET_DESIGN_RENDERER_BACKEND': 'host'}
DESIGNER_SECONDS = 595  # as in the guest: the job ends before the 620 s broker work limit
CHUNK = 65536


def load_sibling(name):
    spec = importlib.util.spec_from_file_location(name, Path(__file__).with_name(name + '.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


capture = load_sibling('vm-capture')
capture_host = load_sibling('vm-capture-host')
capture_guest = load_sibling('vm-capture-guest')
guest_worker = load_sibling('vm-guest-worker')  # diagnostic(): the redacted tail of a failed designer run


class CleanupUnconfirmed(Exception):
    pass


def trusted_file(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
            raise ValueError('untrusted operator file')
    except BaseException:
        os.close(fd)
        raise
    return fd


def close_input(fd):
    try:
        os.close(fd)
    except OSError as error:
        raise CleanupUnconfirmed('operator descriptor cleanup unconfirmed') from error


def run_checked(args, client, timeout, pass_fds=(), capture=False):
    try:
        done = subprocess.run(args, pass_fds=pass_fds, stdin=subprocess.DEVNULL, check=True, timeout=timeout,
                              stdout=subprocess.PIPE if capture else subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                              env={'PATH': '/usr/bin:/bin', 'HOME': '/nonexistent', 'LANG': 'C'}, start_new_session=True)
    except subprocess.TimeoutExpired as error:
        raise TimeoutError('helper timed out') from error
    return done.stdout or b''


def recv_exact(sock, length, deadline):
    result = bytearray()
    while len(result) < length:
        remaining = deadline - time.monotonic()
        if remaining <= 0 or not select.select([sock], [], [], remaining)[0]:
            raise TimeoutError('frame deadline')
        part = sock.recv(min(CHUNK, length - len(result)))
        if not part:
            raise EOFError('truncated frame')
        result.extend(part)
    return bytes(result)


def send_all(sock, data, deadline):
    view = memoryview(data)
    while view:
        left = deadline - time.monotonic()
        if left <= 0 or not select.select([], [sock], [], left)[1]:
            raise TimeoutError('send deadline')
        written = sock.send(view)
        if written <= 0:
            raise EOFError('send closed')
        view = view[written:]


def client_alive(client):
    if select.select([client], [], [], 0)[0]:
        raise EOFError('client disconnected or sent an extra frame')


def own_cgroup_procs():
    with open('/proc/self/cgroup', encoding='ascii') as f:
        path = next(line[3:].strip() for line in f if line.startswith('0::'))
    if '..' in path.split('/'):
        raise ValueError('cgroup path escapes the hierarchy')
    return Path(CGROUP + path) / 'cgroup.procs'


def reap_orphans():
    """The service is PID 1 of its own PID namespace (PrivatePIDs), so a killed job's orphans end as its children.
    Called only when no job runs, so it takes no exit status subprocess waits for."""
    try:
        while os.getpid() == 1 and os.waitpid(-1, os.WNOHANG)[0]:
            pass
    except ChildProcessError:
        pass


def require_no_job_processes(procs=None, wait=5.0):
    """Nothing but this service may remain in its cgroup once a job settles. A survivor keeps the fence."""
    procs = own_cgroup_procs() if procs is None else procs
    deadline = time.monotonic() + wait
    while True:
        reap_orphans()
        left = {int(p) for p in procs.read_text().split()} - {os.getpid()}
        if not left:
            return
        if time.monotonic() >= deadline:
            raise CleanupUnconfirmed('job processes outlived the capture')
        time.sleep(0.05)


@contextmanager
def attempt(root, procs=None):
    """The fence of the VM broker: a directory that stays when cleanup is unconfirmed and then blocks the next start."""
    try:
        fence = Path(tempfile.mkdtemp(prefix='run.fence.', dir=root))
    except OSError as error:
        raise CleanupUnconfirmed('Cannot establish cleanup fence') from error
    handles = []
    unconfirmed = False
    try:
        yield handles
    except CleanupUnconfirmed:
        unconfirmed = True
        raise
    finally:
        failed = False
        for handle in handles:
            try:
                os.close(handle) if isinstance(handle, int) else handle.close()
            except Exception:
                failed = True
        try:
            require_no_job_processes(procs)
        except Exception:
            failed = True
        if not unconfirmed and not failed:
            try:
                fence.rmdir()
            except Exception:
                failed = True
        if failed:
            raise CleanupUnconfirmed('Attempt cleanup unconfirmed; operator review required')


def release_commit(release=RELEASE):
    raw = Path(release, 'release.json').read_bytes()
    value = capture.exact_json(raw).get('commit')
    if not capture.matches(value, capture.COMMIT):
        raise ValueError('release identity unavailable')
    return value


def manifest_loader(_client, *, expected_identity, expected_commit, launch=LAUNCH, release=RELEASE):
    """The host's launch manifest: the root-owned launch.json whose bytes the signed installation pins by digest, and the
    installed release, which must be the signed producer. The service holds no image and no firmware."""
    fd = trusted_file(launch)
    try:
        raw = os.read(fd, 8193)
    finally:
        close_input(fd)
    if hashlib.sha256(raw).digest() != expected_identity:
        raise ValueError('host launch manifest differs from the signed installation')
    if capture.exact_json(raw).get('releaseCommit') != expected_commit or release_commit(os.path.realpath(release)) != expected_commit:
        raise ValueError('installed release differs from the signed producer')
    return expected_identity, None, None


def split_inputs(payload, directory):
    """The admitted payload is the request frame and three file frames, already digest-checked; write them as the four files."""
    def read(size):
        data = payload.read(size)
        if len(data) != size:
            raise ValueError('short capture payload')
        return data
    for name, maximum, _ in capture.FILES:
        raw = read(capture.frame_size(read, maximum))
        fd = os.open(directory / name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, 'wb') as file:
            file.write(raw)
    if payload.read(1):
        raise ValueError('extra capture payload')


def designer_args(directory, release=RELEASE, node=None):
    node = NODE if node is None else node
    return [node, os.path.join(os.path.realpath(release), 'deploy/design-verifier/designer.mjs'), 'capture-job',
            '--job-input', str(directory / 'input'), '--out', str(directory / 'results' / 'output')]


def run_designer(args, env, seconds, alive=lambda: None):
    """(exit code or None on timeout, the combined output file). The whole process group dies with the job, also when
    `alive` raises because the client went away."""
    output = tempfile.TemporaryFile()
    process = subprocess.Popen(args, stdin=subprocess.DEVNULL, stdout=output, stderr=subprocess.STDOUT, env=env,
                               start_new_session=True)
    deadline = time.monotonic() + seconds
    try:
        while True:
            alive()
            try:
                return process.wait(timeout=max(0.01, min(0.2, deadline - time.monotonic()))), output
            except subprocess.TimeoutExpired:
                if time.monotonic() >= deadline:
                    return None, output
    finally:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        process.wait()


def run_host(client, op, nonce, request_hash, payload, _image, _bios, root, *, designer=run_designer):
    """Same contract as the VM runner: (0, FDR1 output) or (status 2 or 3, diagnostic)."""
    if op != capture.OPERATION:
        raise ValueError('host capture runs only the capture operation')
    for executable in ('/usr/bin/git', '/usr/bin/tar'):
        try:
            subprocess.run([executable, '--version'], check=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, env=ENV, timeout=5)
        except (OSError, subprocess.SubprocessError):
            return capture.GUEST_TOOLCHAIN_STATUS, b''
    job = Path(tempfile.mkdtemp(prefix='job.', dir=root))
    scratch = Path(tempfile.mkdtemp(prefix='scratch.', dir=SCRATCH))
    try:
        (job / 'input').mkdir(mode=0o700)
        (job / 'results').mkdir(mode=0o700)
        split_inputs(payload, job / 'input')
        client_alive(client)
        # The scratch is a 0700 directory of the unit's own tmpfs; designer-allocation checks it before importing the bundle.
        code, output = designer(designer_args(job), {**ENV, 'TMPDIR': str(scratch)}, DESIGNER_SECONDS, lambda: client_alive(client))
        with output:
            if code != 0:
                return 2, guest_worker.diagnostic(output, code, code is None)
        return 0, capture_guest.collect_output(capture, job / 'results', os.getuid())
    finally:
        shutil.rmtree(job, ignore_errors=True)
        shutil.rmtree(scratch, ignore_errors=True)
        if job.exists() or scratch.exists():
            raise CleanupUnconfirmed('job files outlived the capture')


class Shim:
    """The slice of the VM broker that vm-capture-host.py asks for."""
    capture = capture
    STATE = STATE
    trusted_file = staticmethod(trusted_file)
    close_input = staticmethod(close_input)
    run_checked = staticmethod(run_checked)
    recv_exact = staticmethod(recv_exact)
    send_all = staticmethod(send_all)
    client_alive = staticmethod(client_alive)
    attempt = staticmethod(attempt)


def serve(client, root=STATE):
    capture_host.serve_capture(Shim, client, root, runner=run_host, manifest_loader=manifest_loader,
                               config_loader=lambda broker: capture_host.configuration(broker, CONFIG))


def main():
    os.umask(0o077)
    if os.environ.get('LISTEN_PID') != str(os.getpid()) or os.environ.get('LISTEN_FDS') != '1':
        raise RuntimeError('missing systemd-owned listener')
    if not NODE.startswith('/'):
        raise RuntimeError('FLEET_DESIGN_NODE names the release-pinned Node')
    if any(Path(STATE).glob('run.fence.*')):
        raise RuntimeError('a retained cleanup fence needs operator review before the next capture')
    listener = socket.socket(fileno=3)
    if listener.family != socket.AF_UNIX or listener.getsockname() != CAPTURE_SOCKET:
        raise RuntimeError('invalid capture listener')
    stop = threading.Event()
    for number in (signal.SIGTERM, signal.SIGINT):
        signal.signal(number, lambda *_: stop.set())
    schedule(listener, serve, stop)


def schedule(listener, handler, stop):
    """One job at a time. A contender is told FDB1 (busy) and closed; the client retries with the same unspent permit."""
    active = None
    fenced = threading.Event()

    def worker(connection):
        with connection:
            try:
                send_all(connection, b'FDCA', time.monotonic() + 1)
                handler(connection)
            except CleanupUnconfirmed:
                fenced.set()
                print('renderer fenced: capture cleanup requires operator review', file=sys.stderr, flush=True)
            except (OSError, ValueError, EOFError, TimeoutError, RuntimeError, subprocess.SubprocessError) as error:
                print('capture job unconfirmed: ' + type(error).__name__, file=sys.stderr, flush=True)

    while not stop.is_set() and not fenced.is_set():
        if active is not None and not active.is_alive():
            active.join()
            active = None
        if not select.select([listener], [], [], 0.1)[0]:
            continue
        incoming, _ = listener.accept()
        incoming.setblocking(False)
        if active is not None and active.is_alive():
            with incoming:
                try:
                    send_all(incoming, b'FDB1', time.monotonic() + 0.1)
                except (OSError, EOFError, TimeoutError):
                    pass
            continue
        active = threading.Thread(target=worker, args=(incoming,), daemon=True)
        active.start()
    if active is not None:
        active.join(15)
    if fenced.is_set():
        raise SystemExit(1)


if __name__ == '__main__':
    main()
