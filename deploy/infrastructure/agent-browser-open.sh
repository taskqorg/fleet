#!/usr/bin/env bash
# Open the production Fleet origin in Orca with Fleet's site pass (docs/designs/fleet-project-access.md#site-passes); the
# pass never enters argv or output.
set -euo pipefail
[[ $# == 0 ]] || { echo 'Usage: deploy/infrastructure/agent-browser-open.sh' >&2; exit 2; }
python3 - <<'PY'
import json, os, shlex, signal, subprocess, tempfile

cli = os.environ.get('ORCA_CLI_COMMAND', 'orca')
def interrupted(*_):
    raise SystemExit('Browser setup interrupted.')

for sig in (signal.SIGTERM, signal.SIGHUP):
    signal.signal(sig, interrupted)

def call(*args):
    result = subprocess.run([cli, *args, '--environment', 'local', '--json'], capture_output=True, text=True)
    try:
        data = json.loads(result.stdout)
    except ValueError:
        raise SystemExit('Orca returned no valid response; check that Orca is running.')
    if result.returncode or not data.get('ok'):
        raise SystemExit('Orca browser command failed; check that Orca is running.')
    return data['result']

fleet = os.environ.get('FLEET_EXECUTOR') or os.path.expanduser('~/releases/current/fleet-executor')
with tempfile.TemporaryDirectory(prefix='fleet-browser-') as private:  # 0700, removed with the pass
    path = os.path.join(private, 'pass.json')
    if subprocess.run([fleet, 'site-pass', 'fleet', 'web', '--out', path], stdout=subprocess.DEVNULL).returncode:
        raise SystemExit('Fleet gave no pass; the line above says why and what to do.')
    with open(path) as stream:
        cookies = json.load(stream)['cookies']
    with open(path, 'w') as stream:
        json.dump([{k: c[k] for k in ('name', 'value', 'path', 'httpOnly', 'secure')} for c in cookies], stream)
    page = call('tab', 'create', '--url', 'about:blank')['browserPageId']
    # --url without a domain keeps the cookie on this one host.
    call('exec', '--page', page, '--command', 'cookies set --curl ' + shlex.quote(path) + ' --url https://fleet.ufobe.com/')
call('exec', '--page', page, '--command', 'open https://fleet.ufobe.com')
probe = "(async()=>{let r=await fetch('/api/ops/me',{method:'POST',headers:{'Content-Type':'application/json'},body:'{}'});return r.ok&&(await r.json()).email==='site-agents'})()"
result = call('eval', '--page', page, '--expression', probe)
if result.get('result') not in ('true', True):
    raise SystemExit('Fleet identity preflight failed; close this tab and run this helper again.')
print('Fleet opened directly as site-agents; browserPageId=' + page)
print('Use --page ' + page + ' on subsequent Orca commands; close the tab when finished.')
PY
