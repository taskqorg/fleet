"""Read the final kernel state of each scope witnessed by the journal observer."""
import errno
import json
import pathlib
import re
import sys

root = pathlib.Path(sys.argv[1])
meters = root / "meters.ndjson"
capacity = root / "capacity.json"
if not meters.is_file() or not capacity.is_file():
    print(json.dumps({"state": "unknown", "reason": "no scope observations"}))
    sys.exit(1)

slice_path = pathlib.Path(json.loads(capacity.read_text())["slice"])
assert slice_path.is_relative_to("/sys/fs/cgroup") and slice_path.name == "fleetwork.slice"
assert ".." not in slice_path.parts
launches = {
    row["scope"]
    for line in meters.read_text().splitlines()
    for row in json.loads(line)["reservations"]
    if row["pid"]
}

failed = False
for name in sorted(launches):
    assert re.fullmatch(r"fleet-run-[0-9a-f]{64}\.scope", name)
    scope = slice_path / name
    try:
        events = (scope / "cgroup.events").read_text()
        populated = dict(line.split() for line in events.splitlines())["populated"]
        print(json.dumps({"scope": name, "state": "observed", "events": events}))
        failed |= populated != "0"
    except OSError as error:
        # Missing cgroup.events is only proof if the directory is itself gone.
        missing = error.errno == errno.ENOENT and not scope.exists()
        print(json.dumps({"scope": name, "state": "absent" if missing else "unknown", "errno": error.errno}))
        failed |= not missing
sys.exit(int(failed))
