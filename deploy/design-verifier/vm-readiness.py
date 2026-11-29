"""Fixed synthetic staging inside the capture-qualified golden."""
import os
from pathlib import Path
import shutil

STATE = Path('/var/lib/fleet-design-capture-job')


def stage(run_worker):
    if list(STATE.iterdir()):
        raise ValueError('qualification staging has leftovers')
    work = STATE / 'readiness'
    work.mkdir(mode=0o750)
    try:
        os.chown(STATE, 0, 990)
        STATE.chmod(0o750)
        os.chown(work, 0, 990)
        work.chmod(0o750)
        incoming = work / 'input'
        incoming.mkdir(mode=0o750)
        os.chown(incoming, 0, 990)
        incoming.chmod(0o750)
        fixture = incoming / 'fixture'
        fixture.write_bytes(b'fleet-renderer-readiness\n')
        os.chown(fixture, 0, 990)
        fixture.chmod(0o440)
        output = work / 'results'
        output.mkdir(mode=0o700)
        os.chown(output, 990, 990)
        result = run_worker()
    finally:
        shutil.rmtree(work)
    if list(STATE.iterdir()):
        raise ValueError('qualification staging cleanup is incomplete')
    return result
