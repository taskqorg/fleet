"""Check only retained observations from this guest. An absent fact fails."""
from datetime import datetime
import json
import os
from pathlib import Path
import re

evidence = Path(os.environ["FIXTURE_EVIDENCE"])
host_id = "review-admission-linux"


def read(name):
    return json.loads((evidence / name).read_text())


def lines(name):
    return [json.loads(line) for line in (evidence / name).read_text().splitlines()]


def ns(utc):
    return int(datetime.fromisoformat(utc).timestamp() * 10**9)


events = lines("coordinator.ndjson")
host = lines("host.ndjson")
# Older traces emitted a null first row for the optional capacity diagnostic.
# Every other row must be an object. None can stand in for required evidence.
if host and host[0] is None:
    host = host[1:]
assert all(isinstance(row, dict) for row in host), "invalid host evidence row"
launches = {}
settlements = {}
for run in ("bot-first", "review", "bot-resume"):
    history = [event for event in events if event["entry"]["Execution"] == run]
    grants = [event for event in history if event["entry"]["State"] == "granted"]
    assert len(grants) == 1, (run, grants)
    grant, settled = grants[0]["entry"], history[-1]["entry"]
    assert settled["State"] == "settled" and settled["Released"][host_id]
    assert settled["OriginLaunchRecorded"]
    assert {entry["entry"]["ID"] for entry in history} == {grant["ID"]}
    assert {entry["entry"]["Generation"] for entry in history} == {1}
    scope_rows = [r for r in host if r.get("id") == grant["ID"] and r.get("pid", 0) > 0]
    assert {r["round"] for r in scope_rows} == {grant["Round"]}
    assert len({(r["pid"], r["birth"], r["scope"]) for r in scope_rows}) == 1
    final = scope_rows[-1]
    assert final["state"] == "released" and final["birth"]
    assert final["scopeAbsent"] or "populated 0" in final["cgroupEvents"]
    assert final["intent"]["Valid"] and final["changed"]["Valid"]
    # changed_at is written only after local cleanup proof, before host report.
    assert final["intent"]["Int64"] >= ns(grant["ChangedAt"]) // 10**6 - 1
    assert final["changed"]["Int64"] <= ns(settled["ReleaseAt"][host_id]) // 10**6
    launches[run] = final
    settlements[run] = history[-1]["seq"]

review = read("review.reply.json")
assert review["head"] == os.environ["FIXTURE_HEAD"]
assert review["status"] == "ran" and review["exitCode"] == 0
assert "private-PG-ok" in review["output"] and "admitted-go" in review["output"]
review_net = re.search(r"review copy pid=\d+ net=(net:\[\d+\])", review["output"])
assert review_net and review_net[1] != (evidence / "network-namespace").read_text().strip()
locked = next(r for r in host if r.get("legacyLock") == "held")
unlocked = next(r for r in host if r.get("legacyLock") == "releasing")


def members(row):
    scope = row["scope"].removeprefix("/sys/fs/cgroup")
    return {p["comm"] for p in row.get("processes", {}).values() if p["cgroup"] == "0::" + scope}


during_lock = [
    r for r in host
    if r.get("scope") == launches["review"]["scope"] and r.get("state") == "start-intent"
    and locked["at"] <= r["at"] < unlocked["at"] and r.get("sameLauncher")
    and r.get("memoryMax") == str(4 << 30)
    and {"bwrap", "postgres", "go", "fleet-go-toolex"} <= members(r)
    and "compile" not in members(r)
]
assert during_lock, "review PG and Go wrapper not observed under the held legacy lock"

before_release = next(r for r in host if r.get("continuation") == "busy")
assert not before_release["scratch"] and before_release["at"] < unlocked["at"]
resumed = [e for e in events if e["entry"]["Execution"] == "bot-resume"]
busy = [e for e in resumed if e["entry"]["Reason"] == "busy"
        and (e["entry"]["Responses"] or {}).get(host_id, {}).get("Result") == "busy"]
assert busy and busy[0]["seq"] < settlements["review"]
busy_entry = busy[0]["entry"]
reading = busy_entry["Responses"][host_id]
assert reading["Remaining"] < busy_entry["Hosts"][host_id]["Bytes"] <= reading["Free"]
assert settlements["review"] < next(e["seq"] for e in resumed if e["entry"]["State"] == "granted")
busy_rows = [
    r for r in host if r.get("id") == busy_entry["ID"] and r.get("round") == busy_entry["Round"]
    and r.get("generation") == busy_entry["Generation"]
]
assert busy_rows and all(r["pid"] == 0 for r in busy_rows)

first, continuation = read("bot-first.peer.json"), read("bot-resume.peer.json")
assert first["method"] == "thread/start" and continuation["method"] == "thread/resume"
assert first["thread"] == continuation["thread"] and first["pid"] != continuation["pid"]
for run, expected in (("bot-first", {"go"}), ("bot-resume", {"go", "postgres"})):
    ready, test_pid = (evidence / (run + ".go-ready")).read_text().split()
    assert any(r.get("scope") == launches[run]["scope"] and r.get("round") == launches[run]["round"]
               and r.get("state") == "start-intent" and r.get("phase") == run
               and r.get("sameLauncher") and expected <= members(r)
               and r.get("processes", {}).get(test_pid, {}).get("cgroup") == "0::" + r["scope"].removeprefix("/sys/fs/cgroup")
               and ns(r["at"]) >= int(ready) - 1000 for r in host), run
assert "admitted-go" in (evidence / "bot-first.work.log").read_text()
assert "private-PG-ok" in (evidence / "bot-resume.work.log").read_text()
assert "admitted-go" in (evidence / "bot-resume.work.log").read_text()
stop = next(r for r in host if r.get("command", {}).get("id") == "stop-bot-resume")
assert any(r.get("scope") == launches["bot-resume"]["scope"] and r["at"] < stop["at"]
           and {"postgres", "sleep"} <= members(r) and r.get("sameLauncher") for r in host)
assert launches["bot-resume"]["closing"]["Valid"]
assert launches["bot-resume"]["closing"]["Int64"] >= ns(stop["at"]) // 10**6 - 1
receipts = [r["body"] for r in host if "status" in r.get("body", {}) and "commandId" in r["body"]]
for command, status in [("start-bot-first", "completed"), ("start-review", "completed"), ("input-bot-resume", "stopped")]:
    assert any(r["commandId"] == command and r["status"] == status for r in receipts), command
print(json.dumps({"decision": "passed", "head": review["head"],
                  "tickets": {run: {k: r[k] for k in ("id", "generation", "round", "pid", "scope")}
                              for run, r in launches.items()}}, sort_keys=True))
