#!/usr/bin/env python3
"""Offline native peer. Fleet's worker and its MCP and command children are real."""
import json
import os
from pathlib import Path
import subprocess
import sys
import time

fixture = Path(__file__).resolve().parent
evidence = Path(sys.argv[0]).parent / "evidence"
if sys.argv[1:] == ["--version"]:
    print("offline-fixture/1")
    sys.exit(0)
assert sys.argv[1] == "app-server"
protocol = (evidence / f"native-{os.getpid()}.ndjson").open("w", buffering=1)
settings = {}
for flag, value in zip(sys.argv[2:], sys.argv[3:]):
    if flag == "-c" and value.startswith("mcp_servers.fleet.") and "=" in value:
        key, _, raw = value.partition("=")
        if key.rsplit(".", 1)[-1] in {"command", "args", "env_vars"}:
            settings[key.rsplit(".", 1)[-1]] = json.loads(raw)


def send(frame):
    protocol.write(json.dumps({"send": frame}) + "\n")
    print(json.dumps(frame), flush=True)


def review():
    env = {k: os.environ[k] for k in settings["env_vars"] if k in os.environ}
    assert "FLEET_HEAVY_CONTROL" in env
    shim = Path(env["FLEET_HEAVY_GO_DIR"])
    assert Path(env["PATH"].split(os.pathsep)[0]) == shim and (shim / "go").is_symlink()
    with (evidence / "review.mcp.ndjson").open("w", buffering=1) as trace:
        proc = subprocess.Popen(
            [settings["command"], *settings["args"]], env=env,
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True,
        )

        def request(method, params, request_id=None):
            packet = {"jsonrpc": "2.0", "method": method, "params": params}
            if request_id is not None:
                packet["id"] = request_id
            trace.write(json.dumps({"send": packet}) + "\n")
            proc.stdin.write(json.dumps(packet) + "\n")
            proc.stdin.flush()
            if request_id is None:
                return None
            while True:
                line = proc.stdout.readline()
                if not line:
                    raise RuntimeError("Fleet MCP closed before replying")
                frame = json.loads(line)
                trace.write(json.dumps({"receive": frame}) + "\n")
                if frame.get("id") == request_id:
                    return frame["result"]

        try:
            request("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                  "clientInfo": {"name": "offline-fixture", "version": "1"}}, 1)
            request("notifications/initialized", {})
            tools = request("tools/list", {}, 2)
            assert "review_run" in {tool["name"] for tool in tools["tools"]}
            result = request("tools/call", {"name": "review_run", "arguments": {
                "command": "bash tests/reviewer-admission/work.sh review",
            }}, 3)
            assert not result.get("isError")
            reply = json.loads(result["content"][0]["text"])
            (evidence / "review.reply.json").write_text(json.dumps(reply) + "\n")
            assert reply["status"] == "ran" and reply["exitCode"] == 0
        finally:
            proc.stdin.close()
            proc.wait(timeout=12)


def run(case):
    with (evidence / (case + ".peer.json")).open("w") as trace:
        json.dump({"pid": os.getpid(), "atNs": time.time_ns(), "case": case, "method": thread_method,
                   "thread": thread, "cgroup": Path("/proc/self/cgroup").read_text()}, trace)
    if case == "review":
        review()
        return
    assert os.environ.get("FLEET_HEAVY_CONTROL") and os.environ.get("FLEET_HEAVY_GO_DIR")
    command = ["bash", str(fixture / "work.sh"), case]
    if case == "bot-resume":
        command = [str(fixture.parent.parent / "scripts/check-scratch.sh"), "--pg", "--", *command]
    with (evidence / (case + ".work.log")).open("w") as trace:
        subprocess.run([*command, str(evidence)], check=True, stdout=trace, stderr=subprocess.STDOUT)


thread = None
thread_method = None
for line in sys.stdin:
    frame = json.loads(line)
    protocol.write(json.dumps({"receive": frame}) + "\n")
    method = frame["method"]
    request_id = frame.get("id")
    if method == "initialize":
        send({"id": request_id, "result": {"userAgent": "offline-fixture/1"}})
    elif method == "initialized":
        continue
    elif method in {"thread/start", "thread/resume"}:
        thread_method = method
        thread = frame["params"].get("threadId", "offline-native-" + str(os.getpid()))
        send({"id": request_id, "result": {"thread": {"id": thread}}})
    elif method == "turn/start":
        assert frame["params"]["threadId"] == thread
        case = frame["params"]["input"][0]["text"]
        assert (thread_method == "thread/resume") == (case == "bot-resume")
        turn = {"id": "fixture-turn"}
        send({"id": request_id, "result": {"turn": turn}})
        run(case)
        send({"method": "turn/completed", "params": {"threadId": thread, "turn": {**turn, "status": "completed"}}})
    else:
        raise RuntimeError(f"unexpected Fleet protocol method {method}")
