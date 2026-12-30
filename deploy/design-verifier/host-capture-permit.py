#!/usr/bin/python3
"""Permit validation, spent-permit ledger and reply on the capture socket."""
import hashlib
import os
from pathlib import Path
import socket
import sqlite3
import stat
import struct
import subprocess
import tempfile
import time

PEERCRED = struct.Struct('3i')
MAX_PERMIT = 1024


def configuration(broker, path):
    schema = broker.capture
    fd = broker.trusted_file(path)
    try:
        raw = os.read(fd, 8193)
    finally:
        broker.close_input(fd)
    if len(raw) > 8192:
        raise ValueError('capture configuration too large')
    obj = schema.exact_json(raw)
    if (set(obj) != {'version', 'host', 'clientUid', 'publicKey', 'launchSha256', 'producer', 'runtime'} or
            type(obj['version']) is not int or obj['version'] != 1 or obj['host'] != schema.HOST or
            type(obj['clientUid']) is not int or not 0 < obj['clientUid'] < 2**31 or
            not all(schema.matches(obj[k], schema.HASH) for k in ('publicKey', 'launchSha256'))):
        raise ValueError('invalid capture installation')
    producer, runtime = obj['producer'], obj['runtime']
    if (type(producer) is not dict or type(runtime) is not dict or
            set(producer) != {'commit', 'version', 'target'} or not schema.matches(producer['commit'], schema.COMMIT) or
            producer['target'] != 'linux-amd64' or not valid_version(producer['version']) or
            set(runtime) != {'imageSha256', 'fontSha256', 'lockSha256', 'node', 'chromium', 'playwright'} or
            not all(schema.matches(runtime[k], schema.HASH) for k in ('imageSha256', 'fontSha256', 'lockSha256')) or
            not all(valid_version(runtime[k]) for k in ('node', 'chromium', 'playwright'))):
        raise ValueError('invalid capture release and runtime binding')
    return obj


def valid_version(value):
    return isinstance(value, str) and value.isascii() and 0 < len(value) < 100


def verify_permit(broker, root, public_key, signature, message):
    # Ed25519's fixed SubjectPublicKeyInfo prefix followed by the 32-byte
    # operator-installed key. Only files holding public request data cross exec.
    key_der = bytes.fromhex('302a300506032b6570032100' + public_key)
    with tempfile.TemporaryFile(dir=root) as key, tempfile.TemporaryFile(dir=root) as sig, tempfile.TemporaryFile(dir=root) as data:
        for file, body in ((key, key_der), (sig, signature), (data, message)):
            file.write(body)
            file.seek(0)
        fds = tuple(file.fileno() for file in (key, sig, data))
        broker.run_checked(['/usr/bin/openssl', 'pkeyutl', '-verify', '-pubin', '-keyform', 'DER', '-rawin',
                            '-inkey', f'/proc/self/fd/{fds[0]}', '-sigfile', f'/proc/self/fd/{fds[1]}',
                            '-in', f'/proc/self/fd/{fds[2]}'], None, 5, pass_fds=fds)


def permit_ledger(root, *, read_only=False):
    ledger = Path(root) / 'capture-permits.sqlite3'
    try:
        info = ledger.lstat()
    except FileNotFoundError:
        if read_only:
            return None
        os.close(os.open(ledger, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600))
    else:
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_nlink != 1 or info.st_mode & 0o077:
            raise ValueError('unexpected capture ledger ownership or mode')
    if read_only:
        return sqlite3.connect(ledger.as_uri() + '?mode=ro', uri=True, timeout=1)
    conn = sqlite3.connect(ledger, timeout=1)
    conn.execute('PRAGMA foreign_keys = ON')
    return conn


def sync_ledger_dir(root):
    fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def spend_permit(root, job, expires, now):
    # A transaction persists both the consumed job and the clock high-water
    # mark on the existing bounded volume. Expired rows may be pruned without
    # making them replayable after a crash, restart or wall-clock rollback.
    conn = permit_ledger(root)
    try:
        conn.execute('PRAGMA synchronous = FULL')
        conn.execute('BEGIN IMMEDIATE')
        conn.execute('CREATE TABLE IF NOT EXISTS clock (id INTEGER PRIMARY KEY CHECK (id = 1), seconds INTEGER NOT NULL)')
        conn.execute('CREATE TABLE IF NOT EXISTS spent (job TEXT PRIMARY KEY, expires INTEGER NOT NULL)')
        conn.execute('INSERT INTO clock VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET seconds = max(seconds, excluded.seconds)', (now,))
        effective_now, = conn.execute('SELECT seconds FROM clock WHERE id = 1').fetchone()
        if expires <= effective_now:
            raise ValueError('capture permit is stale')
        conn.execute('DELETE FROM spent WHERE expires <= ?', (effective_now,))
        row = conn.execute('INSERT INTO spent VALUES (?, ?) ON CONFLICT(job) DO NOTHING', (job, expires))
        if row.rowcount != 1:
            raise ValueError('capture permit has already been spent')
        conn.commit()
        sync_ledger_dir(root)
    except sqlite3.Error as error:
        raise ValueError('capture permit ledger unavailable') from error
    finally:
        conn.close()


def record_cleanup(root, job, request_hash):
    conn = permit_ledger(root)
    try:
        conn.execute('PRAGMA synchronous = FULL')
        with conn:
            conn.execute('''CREATE TABLE IF NOT EXISTS cleaned (
                job TEXT NOT NULL REFERENCES spent(job) ON DELETE CASCADE,
                request_sha256 TEXT NOT NULL, cleaned_at INTEGER NOT NULL,
                PRIMARY KEY (job, request_sha256))''')
            conn.execute('INSERT INTO cleaned VALUES (?, ?, ?) ON CONFLICT DO NOTHING',
                         (job, request_hash, time.time_ns()))
    finally:
        conn.close()


def cleanup_confirmed(root, job, request_hash):
    conn = permit_ledger(root, read_only=True)
    if conn is None:
        return False
    try:
        exists = conn.execute("SELECT 1 FROM sqlite_master WHERE type='table' AND name='cleaned'").fetchone()
        return exists is not None and conn.execute(
            'SELECT 1 FROM cleaned WHERE job = ? AND request_sha256 = ?', (job, request_hash)).fetchone() is not None
    finally:
        conn.close()


def expired_and_idle(broker, root, expires):
    now = int(time.time())
    if expires <= 0 or expires > now or any(Path(root).glob('run.fence.*')):
        return False
    broker.require_no_job_processes()
    conn = permit_ledger(root)
    try:
        conn.execute('PRAGMA synchronous = FULL')
        with conn:
            conn.execute('CREATE TABLE IF NOT EXISTS clock (id INTEGER PRIMARY KEY CHECK (id = 1), seconds INTEGER NOT NULL)')
            conn.execute('INSERT INTO clock VALUES (1, ?) ON CONFLICT(id) DO UPDATE SET seconds = max(seconds, excluded.seconds)', (now,))
        sync_ledger_dir(root)
    finally:
        conn.close()
    return True


def redeem_permit(broker, client, root, config, deadline):
    schema = broker.capture
    def read(size):
        return broker.recv_exact(client, size, deadline)
    permit_raw = read(schema.frame_size(read, MAX_PERMIT))
    request_raw = read(schema.frame_size(read, schema.FILES[0][1]))
    request = schema.request_of(request_raw)
    if request['base'] != config['producer']['commit']:
        raise ValueError('unapproved capture source release')
    expires, signature, message = schema.permit_of(permit_raw, request, request_raw, schema.installation_digest(config), int(time.time()))
    verify_permit(broker, root, config['publicKey'], signature, message)
    now = int(time.time())
    if now >= expires:
        raise ValueError('capture authorization expired')
    spend_permit(root, request['job'], expires, now)
    return request, request_raw, expires


def receive_payload(broker, client, request, request_raw, payload):
    schema = broker.capture
    deadline = time.monotonic() + 30
    def read(size):
        return broker.recv_exact(client, size, deadline)
    request_frame = schema.FRAME.pack(len(request_raw)) + request_raw
    payload.write(request_frame)
    digest = hashlib.sha256(request_frame)
    for _, maximum, key in schema.FILES[1:]:
        left = schema.frame_size(read, maximum)
        prefix = schema.FRAME.pack(left)
        payload.write(prefix)
        digest.update(prefix)
        file_digest = hashlib.sha256()
        while left:
            part = read(min(left, schema.CHUNK))
            payload.write(part)
            digest.update(part)
            file_digest.update(part)
            left -= len(part)
        if file_digest.hexdigest() != request[key]:
            raise ValueError('capture input digest differs')
    broker.client_alive(client)
    payload.seek(0)
    return digest.digest()


def accepted_result(broker, result, request, request_hash, config):
    schema = broker.capture
    if len(result) < schema.REPLY.size:
        raise ValueError('short capture output')
    magic, receipt_size, archive_size = schema.REPLY.unpack_from(result)
    if (magic != b'FDR1' or not 0 < receipt_size <= schema.RECEIPT_MAX or
            not 0 < archive_size <= schema.ARCHIVE_MAX or len(result) != schema.REPLY.size + receipt_size + archive_size):
        raise ValueError('invalid capture output framing')
    boundary = schema.REPLY.size + receipt_size
    receipt = schema.exact_json(result[schema.REPLY.size:boundary])
    archive = receipt.get('capture')
    source = receipt.get('source')
    if (type(source) is not dict or set(source) != {'sha256', 'baseTree', 'tree', 'patchSha256', 'archiveSha256'} or
            not all(schema.matches(source[key], schema.HASH) for key in ('sha256', 'patchSha256', 'archiveSha256')) or
            not all(schema.matches(source[key], schema.COMMIT) for key in ('baseTree', 'tree'))):
        raise ValueError('capture source receipt is incomplete')
    if (set(receipt) != {'version', 'request', 'requestSha256', 'producer', 'runtime', 'source', 'capture'} or
            type(receipt['version']) is not int or receipt['version'] != 1 or receipt['request'] != request or
            receipt['requestSha256'] != request_hash or receipt['producer'] != config['producer'] or
            receipt['runtime'] != config['runtime'] or archive != {
                'name': 'capture.tar', 'bytes': archive_size, 'sha256': hashlib.sha256(memoryview(result)[boundary:]).hexdigest(),
            }):
        raise ValueError('capture output differs from the admitted request, release or archive')


def serve_capture(broker, client, root, *, runner, manifest_loader, config_loader):
    config = config_loader(broker)
    _, uid, _ = PEERCRED.unpack(client.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, PEERCRED.size))
    if uid != config['clientUid']:
        raise ValueError('unapproved capture client user')
    schema = broker.capture
    deadline = time.monotonic() + 5
    preamble = broker.recv_exact(client, 4, deadline)
    if preamble in (b'FDQ1', b'FDQ2'):
        job = broker.recv_exact(client, 36, deadline).decode('ascii')
        digest = broker.recv_exact(client, 64, deadline).decode('ascii')
        if not schema.matches(job, schema.UUID) or not schema.matches(digest, schema.HASH):
            raise ValueError('invalid capture cleanup identity')
        expires = int.from_bytes(broker.recv_exact(client, 8, deadline), 'big') if preamble == b'FDQ2' else 0
        try:
            confirmed = cleanup_confirmed(root, job, digest) or expired_and_idle(broker, root, expires)
        except sqlite3.Error as error:
            raise ValueError('capture cleanup evidence unavailable') from error
        response = b'FDCY' if confirmed else b'FDCU'
        broker.send_all(client, response, deadline)
        return
    if preamble != b'FDC1':
        raise ValueError('wrong capture protocol')
    with broker.attempt(root) as handles:
        payload = tempfile.TemporaryFile(dir=root)
        handles.append(payload)
        request, request_raw, expires = redeem_permit(broker, client, root, config, deadline)
        request_hash = hashlib.sha256(request_raw).hexdigest()
        input_error = None
        try:
            payload_hash = receive_payload(broker, client, request, request_raw, payload)
            manifest_loader(client, expected_identity=bytes.fromhex(config['launchSha256']), expected_commit=config['producer']['commit'])
            broker.client_alive(client)
            if time.time() >= expires:
                raise ValueError('capture permit expired before launch')
        except (OSError, ValueError, EOFError, subprocess.SubprocessError) as error:
            input_error = error
        else:
            phase, diagnostic = 0, b''
            try:
                status, result = runner(client, schema.OPERATION, os.urandom(32), payload_hash, payload, root)
            except (OSError, ValueError, EOFError, RuntimeError, subprocess.SubprocessError):
                # CleanupUnconfirmed still escapes to the broker's fence handler.
                phase = schema.FAIL_TRANSPORT
            else:
                if status == schema.TOOLCHAIN_STATUS:
                    phase = schema.FAIL_TOOLCHAIN
                elif status != 0:
                    phase, diagnostic = schema.FAIL_DESIGNER, result[:schema.DIAGNOSTIC_MAX]
                else:
                    try:
                        accepted_result(broker, result, request, request_hash, config)
                    except ValueError:
                        phase = schema.FAIL_RESULT
    try:
        record_cleanup(root, request['job'], request_hash)
    except sqlite3.Error as error:
        raise ValueError('capture cleanup receipt unavailable') from error
    if input_error is not None:
        raise input_error
    broker.client_alive(client)
    if time.time() >= expires:
        raise ValueError('capture permit expired before return')
    broker.send_all(client, schema.REPLY.pack(b'FDE1', phase, len(diagnostic)) + diagnostic if phase else result, time.monotonic() + 15)
