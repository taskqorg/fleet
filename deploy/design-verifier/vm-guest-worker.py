#!/usr/bin/python3
"""Serve the root supervisor once from a static unprivileged guest unit."""
import os
from pathlib import Path
import pwd
import selectors
import signal
import socket
import re
import struct
import subprocess
import tempfile
import time

RELEASE = Path('/opt/fleet-design-verifier/current/deploy/design-verifier')
STATE = Path('/var/lib/fleet-design-capture-job/job')
REPLY = struct.Struct('>BQ')
LIMITS = {1: (1024, 25), 2: (24 << 20, 60), 3: (32 << 20, 65), 4: (1024, 10)}
QUALIFY = 6
LIMITS[QUALIFY] = (9, 25)
ENV = {'PATH': '/usr/bin:/bin', 'HOME': '/nonexistent', 'LANG': 'C.UTF-8', 'TMPDIR': '/tmp'}
CAPTURE_TOOLCHAIN_STATUS = 3  # Empty capture-only status in vm-capture.py.
TAIL_MAX = 64 << 10  # Output bytes kept; the one-line exit header comes on top of them.
DIAGNOSTIC_MAX = TAIL_MAX + 64  # Keep equal to DIAGNOSTIC_MAX in vm-capture.py.
REDACT_MARGIN = 4096  # Extra bytes read so a credential at the cutoff is whole when redacted.
# The shared credential shapes; go/contract embeds the same file for the executor's second pass.
SECRETS = [re.compile(line.encode()) for line in Path(__file__).with_name('secret-patterns.txt').read_text(encoding='utf-8').splitlines()
           if line.strip() and not line.startswith('#')]


def redact(data):
    """Replace every credential shape with [redacted], keeping each pattern's group 1 before it and group 2 after.
    A match in which the group named keep took part stays as it is."""
    def keep(match):
        if 'keep' in match.re.groupindex and match.group('keep') is not None:
            return match.group(0)
        groups = match.groups() + (None, None)
        return (groups[0] or b'') + b'[redacted]' + (groups[1] or b'')
    for pattern in SECRETS:
        data = pattern.sub(keep, data)
    return data


def diagnostic(output, code, timed_out):
    """Exit code plus the redacted last 64 KiB of the designer's combined output."""
    head = b'designer timed out\n' if timed_out else b'designer exit %d\n' % code
    size = output.seek(0, os.SEEK_END)
    output.seek(max(0, size - TAIL_MAX - REDACT_MARGIN))
    window = output.read(TAIL_MAX + REDACT_MARGIN)
    if size > len(window):
        # The window starts mid-line: drop that fragment so no credential is cut at its start.
        cut = window.find(b'\n', 0, REDACT_MARGIN)
        window = window[cut + 1:] if cut >= 0 else window
    tail = redact(window)[-TAIL_MAX:]
    text = tail.decode('utf-8', 'replace')
    text = ''.join(c for c in text if c in '\n\t' or c >= ' ' and c != '\x7f')
    return head + text.encode('utf-8')[-TAIL_MAX:]


def run_job(op, client):
    if op == 5:
        if client.recv(1):
            raise ValueError('capture accepts only its fixed staged input')
        deadline = time.monotonic() + 595
        try:
            for executable in ('/usr/bin/git', '/usr/bin/tar'):
                subprocess.run([executable, '--version'], check=True, stdin=subprocess.DEVNULL,
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=ENV, timeout=5)
        except (OSError, subprocess.SubprocessError):
            return CAPTURE_TOOLCHAIN_STATUS, b''
        args = ['/usr/bin/node', str(RELEASE / 'designer.mjs'), 'capture-job', '--job-input',
                str(STATE / 'input'), '--out', str(STATE / 'results' / 'output')]
        # Stdout and stderr share one file so their order survives; only its tail is kept.
        # ponytail: the file lives on the 256M job /tmp and is unbounded while the designer runs; a rolling-tail pipe reader if designer output ever grows large
        with tempfile.TemporaryFile() as output:
            timed_out = False
            try:
                result = subprocess.run(args, stdin=subprocess.DEVNULL, stdout=output, stderr=subprocess.STDOUT,
                                        env=ENV, timeout=deadline - time.monotonic())
                code = result.returncode
            except subprocess.TimeoutExpired:
                code, timed_out = None, True
            if code == 0:
                return 0, b''
            return 2, diagnostic(output, code, timed_out)
    if op not in LIMITS:
        raise ValueError('unknown protected worker operation')
    maximum, seconds = LIMITS[op]
    if op == QUALIFY and (client.recv(1) or (os.getuid(), os.getgid()) != (990, 990)):
        raise ValueError('qualification requires the fixed capture worker')
    args = ['/usr/bin/node', str(RELEASE / 'vm-guest-worker.mjs'), str(op)]
    with subprocess.Popen(args, stdin=client, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          env=ENV, start_new_session=True) as process:
        output = bytearray()
        deadline = time.monotonic() + seconds + 2
        try:
            with selectors.DefaultSelector() as selector:
                selector.register(process.stdout, selectors.EVENT_READ)
                while True:
                    left = deadline - time.monotonic()
                    if left <= 0 or not selector.select(left):
                        raise TimeoutError('worker watchdog')
                    part = os.read(process.stdout.fileno(), min(65536, maximum + 1 - len(output)))
                    if not part:
                        break
                    output.extend(part)
                    if len(output) > maximum:
                        raise ValueError('worker output limit')
            code = process.wait(timeout=max(0.01, deadline - time.monotonic()))
            if code == 42 and op == 2:
                return 1, b''
            return (0, bytes(output)) if code == 0 else (2, b'')
        finally:
            if process.poll() is None:
                os.killpg(process.pid, signal.SIGKILL)
                process.wait(timeout=5)


def serve(listener, runner=run_job):
    with listener.accept()[0] as client:
        _, uid, _ = struct.unpack('3i', client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        if uid != 0:
            raise ValueError('untrusted guest supervisor')
        client.settimeout(610)
        client.sendall(b'FVWK\x01\0\0\0')
        operation = client.recv(1)
        if len(operation) != 1:
            raise ValueError('missing fixed operation')
        # Passing the descriptor as stdin requires blocking I/O in Node.
        client.setblocking(True)
        try:
            status, output = runner(operation[0], client)
        except (OSError, EOFError, ValueError, subprocess.SubprocessError):
            status, output = 2, b''
        client.settimeout(5)
        client.sendall(REPLY.pack(status, len(output)))
        client.sendall(output)


def main():
    user = pwd.getpwnam('fleet-render-worker')
    if (os.getuid(), os.getgid()) != (user.pw_uid, user.pw_gid) or user.pw_uid == 0 or user.pw_gid == 0:
        raise ValueError('worker must start as its dedicated unprivileged account')
    if os.environ.get('LISTEN_PID') != str(os.getpid()) or os.environ.get('LISTEN_FDS') != '1':
        raise ValueError('missing fixed systemd socket')
    with socket.socket(fileno=3) as listener:
        if listener.family != socket.AF_UNIX or listener.getsockname() != '/run/fleet-design-vm-worker.sock':
            raise ValueError('wrong fixed guest socket')
        serve(listener)


if __name__ == '__main__':
    main()
