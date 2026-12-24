"""Requirement: Fleet-only browser access. Risk: the pass in argv, output or a retained file."""
import json
import os
from pathlib import Path
import subprocess
import tempfile

helper = Path(__file__).with_name('agent-browser-open.sh').resolve()
with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    executor = root / 'fleet-executor'
    executor.write_text('''#!/usr/bin/env python3
import json,os,sys
assert sys.argv[1:5]==['site-pass','fleet','web','--out']
with os.fdopen(os.open(sys.argv[5],os.O_WRONLY|os.O_CREAT,0o600),'w') as f:
 json.dump({'cookies':[{'name':'CF_Authorization','value':'invented-secret','domain':'fleet.ufobe.com','path':'/','expires':1,'httpOnly':True,'secure':True,'sameSite':'Lax'}],'origins':[]},f)
''')
    executor.chmod(0o700)
    fake = root / 'orca'
    fake.write_text('''#!/usr/bin/env python3
import json,os,sys,shlex,stat
from pathlib import Path
args=sys.argv[1:]
assert 'invented-secret' not in str(args)
assert args[-3:]==['--environment','local','--json']
result={}
if args[0]=='tab':result={'browserPageId':'invented-page'}
command=shlex.split(args[args.index('--command')+1]) if args[0]=='exec' else []
if command[:1]==['cookies']:
 assert command[:3]==['cookies','set','--curl'] and command[4:]==['--url','https://fleet.ufobe.com/']
 path=Path(command[3]);assert stat.S_IMODE(path.stat().st_mode)==0o600
 assert json.loads(path.read_text())==[{'name':'CF_Authorization','value':'invented-secret','path':'/','httpOnly':True,'secure':True}]
 Path(os.environ['HOME'],'temporary-path').write_text(str(path))
elif command:
 assert command==['open','https://fleet.ufobe.com']
if args[0]=='eval':
 assert not Path(Path(os.environ['HOME'],'temporary-path').read_text()).exists()
 result={'result':'true'}
print(json.dumps({'ok':True,'result':result}))
''')
    fake.chmod(0o700)
    result = subprocess.run(['bash', str(helper)], env={**os.environ, 'HOME': directory, 'ORCA_CLI_COMMAND': str(fake), 'FLEET_EXECUTOR': str(executor)}, capture_output=True, text=True)
    assert result.returncode == 0, result.stderr
    assert 'invented-secret' not in result.stdout + result.stderr
    assert 'browserPageId=invented-page' in result.stdout
print('ok: fixed origin, local host, pass-safe argv, 0600 file and deletion')
