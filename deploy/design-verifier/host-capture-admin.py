#!/usr/bin/python3 -I
"""Operator tool of the host capture service (T-FLT-1210; tight.md D4). Run as root from the installed, verified release:

    host-capture-admin.py check      dry run: preconditions and every file and unit the install would change; writes nothing
    host-capture-admin.py qualify    acceptance on a throwaway socket, key, ledger and state directory; the live capture path is not touched
    host-capture-admin.py install    back up, then cut the capture socket over to the host service (needs a passed qualify of this release)
    host-capture-admin.py verify     read the live service and send it one forged permit
    host-capture-admin.py rollback [backup]   restore the state saved by the last install (or the named backup directory)

The live signing key stays with the coordinator: this tool never reads it. qualify signs with a key it makes and deletes."""
import base64
import contextlib
import difflib
import fcntl
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import pwd
import re
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import uuid

HERE = Path(__file__).resolve().parent
RELEASE = HERE.parents[1]
MEMORY_MAX = 2 << 30
REPLY_MAX = 101 << 20  # above OUTPUT_MAX of the protocol
GROUP = 'fleet-design-capture-client'
SOCKET_UNIT, SERVICE_UNIT = 'fleet-design-host-capture.socket', 'fleet-design-host-capture.service'
VM_SOCKET, VM_SERVICE = 'fleet-design-capture.socket', 'fleet-design-vm.service'
REPIN_TIMER, REPIN_SERVICE = 'fleet-design-repin.timer', 'fleet-design-repin.service'
QUALIFY = 'fleet-design-host-capture-qualify'
ENV = {'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'LANG': 'C.UTF-8', 'HOME': '/root'}


class Paths:
    """Every path the tool writes or restores; tests point `root` at a temporary directory."""

    def __init__(self, root='/'):
        at = lambda path: Path(root) / path
        self.etc = at('etc/fleet-design-capture')
        self.launch = self.etc / 'launch.json'
        self.config = self.etc / 'capture.json'
        self.installation = self.etc / 'capture-installation.json'  # the coordinator reads this one on every use
        self.retired = self.etc / 'repin-retired'
        self.qualified = self.etc / 'qualified.json'
        self.units = at('etc/systemd/system')
        self.dropin = self.units / 'fleet-design-vm.service.d/capture.conf'
        self.tmpfiles = at('etc/tmpfiles.d/fleet-design-host-capture.conf')
        self.backups = at('var/backups/fleet-design-capture')
        self.pending = self.backups / 'pending'  # names the backup of an install that has not ended
        self.repin_blocked = at('etc/fleet-render-vm/repin-blocked.json')
        self.vm_config = at('opt/fleet-render-vm/bin/capture.json')
        self.current = at('opt/fleet-design-verifier/current')
        self.repin_lock = at('run/fleet-design-repin.lock')
        self.lock = at('run/fleet-design-host-capture.lock')


def load(name):
    spec = importlib.util.spec_from_file_location(name, HERE / (name + '.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def run(*args, check=True, timeout=120, **kw):
    done = subprocess.run(args, env=ENV, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout, **kw)
    if check and done.returncode:
        raise SystemExit(f'{" ".join(map(str, args[:4]))} failed: ' + (done.stderr or done.stdout).decode('utf-8', 'replace').strip()[-2000:])
    return done.stdout.decode('utf-8', 'replace').strip()


def show(unit, prop):
    return run('systemctl', 'show', unit, '-p', prop, '--value', check=False)


def encode(value):
    return json.dumps(value, separators=(',', ':')).encode()


def write(path, data, mode=0o644):
    path.parent.mkdir(parents=True, exist_ok=True)
    new = path.with_name(path.name + '.new')
    new.write_bytes(data)
    new.chmod(mode)
    os.replace(new, path)


# What the release and the host pin.

def release_identity(release=RELEASE):
    value = json.loads((release / 'release.json').read_text())
    commit, version, target = value.get('commit'), value.get('version'), value.get('target')
    if not re.fullmatch('[0-9a-f]{40}', str(commit)) or not version or target != 'linux-amd64':
        raise SystemExit('release.json does not name a Linux release')
    return {'commit': commit, 'version': version, 'target': target}


def launch_bytes(producer):
    return encode({'version': 1, 'releaseCommit': producer['commit']})


def host_config(producer, runtime, uid, public_key):
    """capture.json of the service: the fields and checks of the VM broker's capture.json (vm-capture-host.py)."""
    return {'version': 1, 'host': 'pds18-native', 'clientUid': uid, 'publicKey': public_key,
            'launchSha256': hashlib.sha256(launch_bytes(producer)).hexdigest(), 'producer': producer, 'runtime': runtime}


def installation(config, bundle, digest):
    """The coordinator's side of the same pin (go/coordinator/design_capture.go)."""
    return {'host': config['host'], 'baseBundle': {'path': str(bundle), 'sha256': digest},
            'producer': config['producer'], 'runtime': config['runtime'], 'launchSha256': config['launchSha256']}


def node_path():
    return re.search(r'^Environment=FLEET_DESIGN_NODE=(\S+)$', (HERE / SERVICE_UNIT).read_text(), re.M)[1]


def as_render(*args, timeout=60):
    return run('runuser', '-u', 'fleet-render', '--', 'env', '-i', 'PATH=/usr/bin:/bin', 'LANG=C.UTF-8',
               'FLEET_DESIGN_RENDERER_BACKEND=host', *args, timeout=timeout)


def host_runtime():
    return json.loads(as_render(node_path(), str(HERE / 'host-capture-identity.mjs')))


def sha256_file(path):
    with open(path, 'rb') as file:
        return hashlib.file_digest(file, 'sha256').hexdigest()


def client_account():
    return pwd.getpwnam(os.environ.get('FLEET_CAPTURE_CLIENT', 'fleet-agent'))


def public_key(paths):
    """The coordinator's Ed25519 public key: named by the operator, else the one the host or the VM broker already pins."""
    named = os.environ.get('FLEET_CAPTURE_PUBLIC_KEY')
    for path in (paths.config, paths.vm_config):
        if not named and path.exists():
            named = json.loads(path.read_text()).get('publicKey')
    if not re.fullmatch('[0-9a-f]{64}', named or ''):
        raise SystemExit('no capture public key: set FLEET_CAPTURE_PUBLIC_KEY to the 64 hex digits the coordinator signs with')
    return named


def tmpfiles_text(uid):
    return (f'd /run/fleet-design-capture 0710 root {GROUP} -\n'
            f'a+ /run/fleet-design-capture - - - - u:{uid}:--x\n'
            f'a+ /run/fleet-design-capture/broker.sock - - - - u:{uid}:rw-\n')


def desired(paths):
    """Every file the install writes, in writing order. The coordinator's installation is last: it starts signing for the host then."""
    producer = release_identity()
    client = client_account()
    config = host_config(producer, host_runtime(), client.pw_uid, public_key(paths))
    bundle = HERE / 'base.bundle'
    return {
        paths.launch: launch_bytes(producer),
        paths.config: encode(config),
        paths.tmpfiles: tmpfiles_text(client.pw_uid).encode(),
        paths.units / SOCKET_UNIT: (HERE / SOCKET_UNIT).read_bytes(),
        paths.units / SERVICE_UNIT: (HERE / SERVICE_UNIT).read_bytes(),
        paths.installation: encode(installation(config, bundle, sha256_file(bundle))),
    }


# Preconditions.

def busy(unit):
    """A capture is running when the unit's cgroup holds more than its one service process."""
    group = show(unit, 'ControlGroup')
    if not group:
        return False
    try:
        return len(Path('/sys/fs/cgroup' + group, 'cgroup.procs').read_text().split()) > 1
    except FileNotFoundError:
        return False


def problems(paths):
    found = []
    def need(ok, text):
        if not ok:
            found.append(text)
    need(os.getuid() == 0, 'run as root')
    need(re.fullmatch(r'/opt/fleet-design-verifier/releases/v[0-9.]+', str(RELEASE)), f'{RELEASE} is not an installed verified release')
    need(paths.current.exists() and paths.current.resolve() == RELEASE, f'{paths.current} is not this release: run its install.sh first')
    for path in (RELEASE, HERE, *HERE.iterdir()):
        info = path.lstat()
        need(info.st_uid == 0 and (stat.S_ISLNK(info.st_mode) or not info.st_mode & 0o022), f'{path} is not root-owned and read-only')
    for name in ('base.bundle', 'host-payload.json', 'host-capture-identity.mjs'):
        need((HERE / name).is_file(), f'the release lacks {name}')
    try:
        pwd.getpwnam('fleet-render')
    except KeyError:
        found.append('the user fleet-render is absent: run install-host-renderer.sh first')
    need(not run('getent', 'group', GROUP, check=False) == '', f'the group {GROUP} is absent')
    need(os.access(node_path(), os.X_OK), 'the pinned Node is absent')
    fences = list(Path('/var/lib/fleet-design-capture').glob('run.fence.*'))
    need(not fences, f'a cleanup fence needs review: {", ".join(map(str, fences))}')
    return found


def refuse(found):
    if found:
        raise SystemExit('refused:\n' + '\n'.join('  - ' + text for text in found))


def is_qualified(paths, producer):
    try:
        return json.loads(paths.qualified.read_text()).get('releaseCommit') == producer['commit']
    except (OSError, ValueError):
        return False


def check(paths):
    refuse(problems(paths))
    print(run('systemd-analyze', 'verify', '--man=no', str(HERE / SERVICE_UNIT), check=False) or 'systemd-analyze verify: no finding')
    for path, data in desired(paths).items():
        old = path.read_bytes() if path.exists() else None
        print(f'{"same   " if old == data else "create " if old is None else "change "} {path}')
        if old not in (None, data):
            print('\n'.join(difflib.unified_diff(old.decode().splitlines(), data.decode().splitlines(), 'installed', 'release', lineterm='')))
    print(f'{"remove " if paths.dropin.exists() else "absent "} {paths.dropin}')
    for unit in (VM_SOCKET, VM_SERVICE, REPIN_TIMER, REPIN_SERVICE, SOCKET_UNIT, SERVICE_UNIT):
        print(f'unit    {unit}: {show(unit, "ActiveState")}, {show(unit, "UnitFileState") or "not installed"}{", capture running" if busy(unit) else ""}')
    print('qualified for this release: ' + ('yes' if is_qualified(paths, release_identity()) else 'no, run qualify before install'))


# Backup and rollback.

def backup(paths, files):
    folder = paths.backups / time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())
    folder.mkdir(parents=True, mode=0o700)
    saved = {}
    for i, path in enumerate(files):
        saved[str(path)] = None
        if path.exists():
            shutil.copy2(path, folder / f'{i}-{path.name}')
            saved[str(path)] = f'{i}-{path.name}'
    units = {unit: {'active': show(unit, 'ActiveState') == 'active', 'enabled': show(unit, 'UnitFileState') == 'enabled'}
             for unit in (VM_SOCKET, VM_SERVICE, REPIN_TIMER, SOCKET_UNIT)}
    (folder / 'state.json').write_bytes(encode({'files': saved, 'units': units, 'current': str(paths.current.resolve())}))
    return folder


def rollback(paths, folder=None):
    if folder is None and paths.pending.exists():
        folder = paths.backups / paths.pending.read_text().strip()
    folder = Path(folder) if folder else max((p for p in paths.backups.glob('*') if (p / 'state.json').is_file()), default=None)
    if folder is None:
        raise SystemExit('no backup to restore')
    state = json.loads((folder / 'state.json').read_text())
    if busy(SERVICE_UNIT):
        raise SystemExit('a capture is running on the host service: retry when it ends')
    for name in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):  # a restore runs to its end, also when the terminal goes away
        signal.signal(name, signal.SIG_IGN)
    # The coordinator's pin goes first: from here on it signs for the restored path only.
    for name in sorted(state['files'], key=lambda name: name != str(paths.installation)):
        path, saved = Path(name), state['files'][name]
        if saved:
            write(path, (folder / saved).read_bytes(), stat.S_IMODE((folder / saved).stat().st_mode))
        else:
            path.unlink(missing_ok=True)
        if path == paths.installation:
            run('systemctl', 'disable', '--now', SOCKET_UNIT, check=False)
            run('systemctl', 'stop', SOCKET_UNIT, SERVICE_UNIT, check=False)
    run('systemctl', 'daemon-reload')
    units = state['units']
    # A unit that failed, or that was restarted too often, must not refuse the restore.
    run('systemctl', 'reset-failed', *units, check=False)
    for unit in (SOCKET_UNIT, VM_SOCKET, REPIN_TIMER):
        if units[unit]['enabled']:
            run('systemctl', 'enable', unit)
    if units[VM_SOCKET]['active']:
        # The broker takes its listeners at start: stop it, start the capture socket, then start it with both.
        run('systemctl', 'stop', VM_SERVICE)
        run('systemctl', 'start', VM_SOCKET)
    for unit in (VM_SERVICE, SOCKET_UNIT, REPIN_TIMER):
        if units[unit]['active']:
            run('systemctl', 'start', unit)
    paths.pending.unlink(missing_ok=True)
    print(f'restored {folder}; capture socket: {VM_SOCKET if units[VM_SOCKET]["active"] else SOCKET_UNIT if units[SOCKET_UNIT]["active"] else "none"}')
    if units[SOCKET_UNIT]['active']:
        pinned = json.loads(paths.launch.read_text())['releaseCommit']
        if pinned != release_identity(paths.current.resolve())['commit']:
            print(f'the restored pin names release commit {pinned}, not the installed one: every capture is refused until install.sh of that release runs')


@contextlib.contextmanager
def locked(path, wait, message):
    path.parent.mkdir(parents=True, exist_ok=True)
    # flock needs only a readable descriptor, so nobody but root may open the file.
    with open(os.open(path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600), 'r+') as file:
        os.fchmod(file.fileno(), 0o600)
        for left in range(wait, -1, -1):
            try:
                fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if not left:
                    raise SystemExit(message)
                time.sleep(1)
        yield


def install(paths):
    refuse(problems(paths))
    if paths.pending.exists():
        raise SystemExit('refused: an earlier install did not end; run rollback first')
    producer = release_identity()
    if not is_qualified(paths, producer):
        raise SystemExit('refused: qualify has not passed for this release')
    for unit in (VM_SERVICE, SERVICE_UNIT):
        if busy(unit):
            raise SystemExit(f'refused: a capture is running in {unit}; retry when it ends')
    files = desired(paths)
    folder = backup(paths, [*files, paths.dropin, paths.retired, paths.repin_blocked])
    print(f'backup {folder}')
    write(paths.pending, folder.name.encode())
    os.sync()  # the backup must outlive a power loss during the cutover
    try:
        cutover(paths, files, producer)
    except BaseException as error:
        with contextlib.suppress(OSError):  # the terminal may be gone
            print(f'install failed ({error}); restoring {folder}', file=sys.stderr)
        rollback(paths, folder)
        raise
    paths.pending.unlink()
    print('host capture installed; run verify')


def cutover(paths, files, producer):
    # Retire the VM re-pin: the marker stops every later start (repin.sh, its unit's condition, install.sh), the stop ends a run in
    # progress, and the lock proves that no manual run is left. Only then is `current` compared: a stopped run may have moved it.
    write(paths.retired, (producer['commit'] + '\n').encode())
    if show(REPIN_TIMER, 'LoadState') == 'loaded':
        run('systemctl', 'disable', '--now', REPIN_TIMER)
    if show(REPIN_SERVICE, 'LoadState') == 'loaded':
        run('systemctl', 'stop', REPIN_SERVICE)
    with locked(paths.repin_lock, 30, 'a manual re-pin still runs'):
        if paths.current.resolve() != RELEASE:
            raise SystemExit(f'{paths.current} moved to {paths.current.resolve()}: run install.sh of this release again')
        for path, data in files.items():
            if path != paths.installation:
                write(path, data)
        paths.dropin.unlink(missing_ok=True)
        paths.repin_blocked.unlink(missing_ok=True)  # only a re-pin would clear this record and its Problem
        run('systemctl', 'daemon-reload')
        run('systemctl', 'reset-failed', VM_SOCKET, VM_SERVICE, SOCKET_UNIT, SERVICE_UNIT, check=False)
        # The VM socket owns the same path. Its broker still holds the old listener, so an active broker restarts without it.
        if show(VM_SOCKET, 'LoadState') == 'loaded':
            run('systemctl', 'disable', '--now', VM_SOCKET)
            run('systemctl', 'try-restart', VM_SERVICE)
        # Socket and service stop together: RemoveOnStop unlinks the path and systemd refuses to start a socket whose service runs.
        run('systemctl', 'stop', SOCKET_UNIT, SERVICE_UNIT)
        run('systemctl', 'enable', SOCKET_UNIT)
        run('systemctl', 'start', SOCKET_UNIT)
        connects(client_account())
        write(paths.installation, files[paths.installation])


# The wire client of go/executor/design_capture_broker.go, for the checks only.

def exchange(path, wire, account, timeout=700):
    """Connects as the executor account, so its ACL and the service's peer check are both used, and reads the whole reply."""
    client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    client.settimeout(timeout)
    groups = os.getgroups()
    os.setgroups([])
    os.setegid(account.pw_gid)
    os.seteuid(account.pw_uid)
    try:
        client.connect(str(path))
    finally:
        os.seteuid(0)
        os.setegid(0)
        os.setgroups(groups)
    with client:
        hello = client.recv(4, socket.MSG_WAITALL)
        if hello != b'FDCA':
            raise SystemExit(f'the capture service answered {hello!r}, not FDCA')
        reply = bytearray()
        try:
            client.sendall(wire)
            while part := client.recv(1 << 20):
                reply += part
                if len(reply) > REPLY_MAX:
                    raise SystemExit('FAIL: the capture reply is larger than the protocol allows')
        except (BrokenPipeError, ConnectionResetError):
            pass
        return bytes(reply)


class Signer:
    """A throwaway Ed25519 key in `folder`; the permit it signs has the form of contract.DesignCaptureJobRequest.PermitMessage."""

    def __init__(self, capture, folder):
        self.capture, self.folder = capture, folder
        self.key = folder / (uuid.uuid4().hex + '.der')
        run('openssl', 'genpkey', '-algorithm', 'ed25519', '-outform', 'DER', '-out', str(self.key))
        self.key.chmod(0o600)
        self.public = subprocess.run(['openssl', 'pkey', '-inform', 'DER', '-in', str(self.key), '-pubout', '-outform', 'DER'],
                                     env=ENV, check=True, stdout=subprocess.PIPE).stdout[-32:].hex()

    def wire(self, config, request, files, signed=None):
        capture, raw = self.capture, self.capture.encode(request)
        signed_raw = raw if signed is None else self.capture.encode(signed)
        expires, digest = int(time.time()) + capture.PERMIT_SECONDS - 5, capture.installation_digest(config)
        message = self.folder / 'message'
        message.write_bytes(b'fleet:design-capture-permit:v2\n' + capture.encode({
            'job': request['job'], 'host': capture.HOST, 'requestSha256': hashlib.sha256(signed_raw).hexdigest(),
            'installationSha256': digest, 'expiresAt': expires}))
        signature = subprocess.run(['openssl', 'pkeyutl', '-sign', '-rawin', '-keyform', 'DER', '-inkey', str(self.key), '-in', str(message)],
                                   env=ENV, check=True, stdout=subprocess.PIPE).stdout.hex()
        permit = capture.encode({'expiresAt': expires, 'installationSha256': digest, 'signature': signature})
        return b'FDC1' + b''.join(capture.FRAME.pack(len(part)) + part for part in (permit, raw, *files))


def request_for(capture, commit, files):
    execution = str(uuid.uuid4())
    digests = [hashlib.sha256(data).hexdigest() for data in files]
    return {'project': 'fleet', 'task': str(uuid.uuid4()), 'session': str(uuid.uuid4()), 'execution': execution, 'version': 1,
            'job': capture.job_id(execution), 'nonce': os.urandom(32).hex(), 'base': commit,
            'baseSha256': digests[0], 'overlaySha256': digests[1], 'fixtureSha256': digests[2]}


def connects(account):
    path = Path('/run/fleet-design-capture/broker.sock')
    info = path.stat()
    if (info.st_uid, stat.S_IMODE(info.st_mode)) != (0, 0o660) or show(SOCKET_UNIT, 'ActiveState') != 'active':
        raise SystemExit('the capture socket is not the root-owned host socket')
    exchange(path, b'none', account, 30)
    return path


def verify(paths):
    refuse(problems(paths))
    # A service with a wrong pin refuses everything, a forged permit too, so the pin is compared first.
    stale = [str(path) for path, data in desired(paths).items() if not path.exists() or path.read_bytes() != data]
    if stale:
        raise SystemExit('FAIL: not what this release installs, run qualify and install: ' + ', '.join(stale))
    account = client_account()
    path, capture, config = connects(account), load('vm-capture'), json.loads(paths.config.read_text())
    files = (b'forged', b'{}\n', b'{}\n')
    with tempfile.TemporaryDirectory(prefix='fleet-capture-verify.', dir='/run') as folder:
        wire = Signer(capture, Path(folder)).wire(config, request_for(capture, config['producer']['commit'], files), files)
        if exchange(path, wire, account, 30) != b'':
            raise SystemExit('FAIL: the live service answered a forged permit')
    print('installed pin is this release; forged permit refused by the live service')
    print(f'{SERVICE_UNIT}: {show(SERVICE_UNIT, "ActiveState")}, MemoryPeak {show(SERVICE_UNIT, "MemoryPeak")} of {show(SERVICE_UNIT, "MemoryMax")}')


# Acceptance.

def qualify_units(folder, account):
    """The release's own units with only the socket, state directory, configuration and names changed."""
    def replaced(text, pairs):
        for old, new in pairs:
            if text.count(old) != 1:
                raise SystemExit(f'the release unit does not hold {old!r} once')
            text = text.replace(old, new)
        return text
    sock = replaced((HERE / SOCKET_UNIT).read_text(), (
        ('ConditionPathExists=/etc/fleet-design-capture/capture.json\n', ''), (f'Conflicts={VM_SOCKET}\n', ''),
        ('ListenStream=/run/fleet-design-capture/broker.sock', f'ListenStream={folder}/broker.sock'),
        (f'SocketGroup={GROUP}', f'SocketGroup={account.pw_gid}'), ('DirectoryMode=0710', 'DirectoryMode=0755'),
        ('ExecStartPost=/usr/bin/systemd-tmpfiles --create /etc/tmpfiles.d/fleet-design-host-capture.conf\n', ''),
        (f'Service={SERVICE_UNIT}', f'Service={QUALIFY}.service')))
    service = replaced((HERE / SERVICE_UNIT).read_text(), (
        ('RequiresMountsFor=/var/lib/fleet-design-capture ', f'RequiresMountsFor=/var/lib/{QUALIFY} '),
        ('StateDirectory=fleet-design-capture\n', f'StateDirectory={QUALIFY}\nEnvironment=FLEET_DESIGN_CAPTURE_ETC={folder} FLEET_DESIGN_CAPTURE_SOCKET={folder}/broker.sock\n')))
    return {f'{QUALIFY}.socket': sock, f'{QUALIFY}.service': service}


class BrowserWatch(threading.Thread):
    """Reads /proc for the Chromium processes of the unit while a capture runs: command line, seccomp, PID namespace depth and
    AppArmor label. None of these needs ptrace access, which the job's profile refuses even to root."""

    def __init__(self, group):
        super().__init__(daemon=True)
        self.group, self.seen, self.done = group, {}, threading.Event()

    def run(self):
        while not self.done.wait(0.05):
            with contextlib.suppress(OSError):
                for pid in Path('/sys/fs/cgroup' + self.group(), 'cgroup.procs').read_text().split():
                    with contextlib.suppress(OSError, ValueError, KeyError):  # the process ended between two reads
                        proc = Path('/proc') / pid
                        # Chromium joins the arguments of its child processes with spaces, so both separators split.
                        args = proc.joinpath('cmdline').read_bytes().decode('utf-8', 'replace').replace('\0', ' ').split()
                        if not args or not args[0].endswith('/chrome-headless-shell'):
                            continue
                        kind = next((a[7:] for a in args if a.startswith('--type=')), 'browser')
                        status = dict(l.split(':', 1) for l in proc.joinpath('status').read_text().splitlines())
                        self.seen[pid, kind] = ('--no-sandbox' in args, status['Seccomp'].strip(), len(status['NSpid'].split()),
                                                proc.joinpath('attr/current').read_text().strip('\0\n'))

    def verdict(self):
        """Every process without --no-sandbox; every renderer under a seccomp filter, in a namespace below the browser's and under the profile."""
        browsers = [state[2] for (_, kind), state in self.seen.items() if kind == 'browser']
        renderers = [state for (_, kind), state in self.seen.items() if kind == 'renderer']
        if not browsers or not renderers:
            return 'no Chromium browser and renderer process was seen'
        if any(state[0] for state in self.seen.values()):
            return 'a Chromium process ran with --no-sandbox'
        if any(seccomp != '2' or depth <= max(browsers) or not label.endswith('fleet-design-sandbox (enforce)') for _, seccomp, depth, label in renderers):
            return 'a renderer ran without its seccomp filter, its own namespace or the AppArmor profile'
        return None


def members(reply, capture):
    magic, receipt_size, archive_size = capture.REPLY.unpack_from(reply)
    archive = reply[capture.REPLY.size + receipt_size:]
    if len(archive) != archive_size:
        raise SystemExit('FAIL: the capture reply is truncated')
    with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
        if any(not item.isreg() or item.issparse() for item in tar.getmembers()):
            raise SystemExit('FAIL: the capture archive holds something else than plain files')
        return {item.name: hashlib.sha256(tar.extractfile(item).read()).hexdigest() for item in tar.getmembers()}


def probe():
    return json.loads(run('systemd-run', '--quiet', '--wait', '--pipe', '--collect', '-p', 'User=fleet-render', '-p', 'NoNewPrivileges=yes',
                          '-p', 'RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK', '-p', 'MemoryMax=2G',
                          '-E', 'FLEET_DESIGN_RENDERER_BACKEND=host', node_path(), str(HERE / 'renderer-probe.mjs'), timeout=180) or 'null')


def qualify(paths):
    refuse(problems(paths))
    paths.qualified.unlink(missing_ok=True)  # a failed run leaves no earlier pass
    capture, account, producer = load('vm-capture'), client_account(), release_identity()
    capture_host = load('vm-capture-host')
    print('probe ' + json.dumps(probe()))
    folder = Path(tempfile.mkdtemp(prefix='fleet-capture-qualify.', dir='/run'))
    units = Path('/run/systemd/system')
    keys = folder / 'keys'
    try:
        folder.chmod(0o755)
        keys.mkdir(mode=0o700)
        signer, forger = Signer(capture, keys), Signer(capture, keys)
        config = host_config(producer, host_runtime(), account.pw_uid, signer.public)
        write(folder / 'launch.json', launch_bytes(producer))
        write(folder / 'capture.json', encode(config))
        for name, text in qualify_units(folder, account).items():
            write(units / name, text.encode())
        run('systemctl', 'daemon-reload')
        run('systemctl', 'start', f'{QUALIFY}.socket')
        note = base64.b64encode(b'Invented file of the host capture qualification.\n').decode()
        overlay = encode({'version': 1, 'base': producer['commit'], 'files': [{'path': 'docs/design-system/host-capture-qualify.md', 'bytes': note}]}) + b'\n'
        fixture = as_render(node_path(), str(HERE / 'designer.mjs'), 'fixture').encode() + b'\n'
        files = ((HERE / 'base.bundle').read_bytes(), overlay, fixture)
        broker = type('Checks', (), {'capture': capture})
        path = folder / 'broker.sock'
        watch = BrowserWatch(lambda: show(f'{QUALIFY}.service', 'ControlGroup'))
        watch.start()

        def signed_capture(name):
            request = request_for(capture, producer['commit'], files)
            wire, started = signer.wire(config, request, files), time.monotonic()
            reply = exchange(path, wire, account)
            if reply[:4] != b'FDR1':
                raise SystemExit(f'FAIL: capture {name} returned {reply[:4]!r}: ' + reply[capture.REPLY.size:].decode('utf-8', 'replace')[-4000:])
            capture_host.accepted_result(broker, reply, request, hashlib.sha256(capture.encode(request)).hexdigest(), config)
            print(f'capture {name}: {len(reply)} bytes in {time.monotonic() - started:.0f} s, receipt matches the request, release and runtime')
            return wire, request, members(reply, capture)

        def refused(name, wire, who=account):
            if exchange(path, wire, who, 60) != b'':
                raise SystemExit(f'FAIL: {name} was answered')
            print(f'{name}: refused')

        wire, request, first = signed_capture('A')
        refused('replayed permit', wire)
        fresh = request_for(capture, producer['commit'], files)
        refused('forged permit, another key', forger.wire(config, fresh, files))
        refused('forged permit, signed for another request', signer.wire(config, fresh, files, signed=request))
        refused('valid permit from another account', signer.wire(config, fresh, files), pwd.getpwnam('root'))
        _, _, second = signed_capture('B')
        # handoff.json names the execution, which differs by design; every other member must be the same bytes.
        first.pop('handoff.json'), second.pop('handoff.json')
        images = sorted(name for name in first if name.endswith('.png'))
        if first != second or not images:
            raise SystemExit('FAIL: the two captures differ in ' + ', '.join(sorted(n for n in first.keys() | second.keys() if first.get(n) != second.get(n))))
        print(f'captures A and B: {len(first)} members byte-identical, {len(images)} of them PNG originals')
        watch.done.set()
        watch.join()
        if verdict := watch.verdict():
            raise SystemExit(f'FAIL: {verdict}: {sorted(set((kind, *state) for (_, kind), state in watch.seen.items()))}')
        print(f'Chromium sandbox on: {len(watch.seen)} processes seen, none with --no-sandbox, every renderer under seccomp in its own namespace, labels {sorted({state[3] for state in watch.seen.values()})}')
        peak = int(show(f'{QUALIFY}.service', 'MemoryPeak'))
        events = Path('/sys/fs/cgroup' + show(f'{QUALIFY}.service', 'ControlGroup'), 'memory.events').read_text()
        if peak > MEMORY_MAX or re.search(r'^oom_kill [1-9]', events, re.M):
            raise SystemExit(f'FAIL: peak memory {peak}, {events.split()}')
        print(f'peak memory {peak} bytes ({peak / (1 << 20):.0f} MiB, page cache included), limit {MEMORY_MAX}, no OOM kill')
    except BaseException:
        print(run('journalctl', '-u', f'{QUALIFY}.service', '-n', '20', '-o', 'cat', '--no-pager', check=False), file=sys.stderr)
        raise
    finally:
        run('systemctl', 'stop', f'{QUALIFY}.socket', f'{QUALIFY}.service', check=False)
        for name in (f'{QUALIFY}.socket', f'{QUALIFY}.service'):
            (units / name).unlink(missing_ok=True)
        run('systemctl', 'daemon-reload', check=False)
        run('systemctl', 'reset-failed', f'{QUALIFY}.socket', f'{QUALIFY}.service', check=False)
        shutil.rmtree(folder, ignore_errors=True)
        shutil.rmtree(f'/var/lib/{QUALIFY}', ignore_errors=True)
    write(paths.qualified, encode({'releaseCommit': producer['commit'], 'at': int(time.time()), 'memoryPeak': peak}))
    print(f'PASS: host capture qualified for {producer["version"]}')


def main(args):
    paths = Paths()
    commands = {'check': check, 'qualify': qualify, 'install': install, 'verify': verify, 'rollback': rollback}
    if not args or args[0] not in commands or len(args) > (2 if args[0] == 'rollback' else 1):
        raise SystemExit(__doc__)
    os.umask(0o022)
    if args[0] in ('check', 'verify'):
        return commands[args[0]](paths)
    if os.getuid() != 0:
        raise SystemExit('run as root')
    for name in (signal.SIGHUP, signal.SIGTERM):  # a lost terminal must reach the cleanup and the restore
        signal.signal(name, lambda number, _frame: sys.exit(f'stopped by signal {number}'))
    with locked(paths.lock, 0, 'another host-capture-admin.py runs'):
        commands[args[0]](paths, *args[1:])


if __name__ == '__main__':
    main(sys.argv[1:])
