#!/usr/bin/python3
"""What leaves a finished designer run: its two checked output files, or the redacted tail of a failed run."""
import os
from pathlib import Path
import re
import stat

OUTPUT_FILES = ('receipt.json', 'capture.tar')
TAIL_MAX = 64 << 10  # Output bytes kept; the one-line exit header comes on top of them.
DIAGNOSTIC_MAX = TAIL_MAX + 64  # Keep equal to DIAGNOSTIC_MAX in host-capture-protocol.py.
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


def collect_output(schema, writable, worker_uid):
    if set(os.listdir(writable)) != {'output'}:
        raise ValueError('unexpected capture output directory')
    out_fd = os.open(writable / 'output', os.O_DIRECTORY | os.O_NOFOLLOW | os.O_RDONLY)
    try:
        if set(os.listdir(out_fd)) != set(OUTPUT_FILES):
            raise ValueError('unexpected capture output')
        receipt, archive = (read_output(out_fd, n, max_bytes, worker_uid) for n, max_bytes in
                            zip(OUTPUT_FILES, (schema.RECEIPT_MAX, schema.ARCHIVE_MAX)))
        return schema.REPLY.pack(b'FDR1', len(receipt), len(archive)) + receipt + archive
    finally:
        os.close(out_fd)


def read_output(directory, name, maximum, worker_uid):
    fd = os.open(name, os.O_NOFOLLOW | os.O_NONBLOCK | os.O_RDONLY, dir_fd=directory)
    with os.fdopen(fd, 'rb') as file:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1 or st.st_uid != worker_uid or not 0 < st.st_size <= maximum:
            raise ValueError('unsafe capture output')
        data = file.read(st.st_size + 1)
        if len(data) != st.st_size:
            raise ValueError('capture output length changed')
        return data
