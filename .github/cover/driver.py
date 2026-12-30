#!/usr/bin/env python3
"""A harness stand-in. Start the real MCP command from the worker's Codex settings."""
import json
import os
import subprocess
import sys
import threading

def serve_harness():
    for line in os.fdopen(sys.stdin.fileno(), "rb", buffering=0, closefd=False):
        req = json.loads(line)
        if "id" in req:
            print(json.dumps({"id": req["id"], "result": {
                "userAgent": "cover-fixture",
                "thread": {"id": "cover-thread"},
                "turn": {"id": "cover-turn"},
            }}), flush=True)

def code():
    threading.Thread(target=serve_harness, daemon=True).start()
    prefix = "mcp_servers.code."
    opts = {}
    for arg in sys.argv:
        if arg.startswith(prefix):
            key, value = arg[len(prefix):].split("=", 1)
            if key in ("command", "args", "env_vars"):
                opts[key] = json.loads(value)
    keep = ["HOME", "PATH", "USER", "LOGNAME", "SHELL"]
    env = {k: os.environ[k] for k in keep + opts["env_vars"] if k in os.environ}
    print("MCP env keys:", sorted(env), file=sys.stderr, flush=True)
    with subprocess.Popen([opts["command"], *opts["args"]], stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, text=True, env=env) as proc:
        def send(frame):
            proc.stdin.write(json.dumps({"jsonrpc": "2.0", **frame}) + "\n")
            proc.stdin.flush()
        def receive():
            raw = proc.stdout.readline()
            print(raw, file=sys.stderr, end="", flush=True)
            return json.loads(raw)
        send({"id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05",
              "capabilities": {}, "clientInfo": {"name": "cover-fixture", "version": "1"}}})
        receive()
        send({"method": "notifications/initialized"})
        send({"id": 2, "method": "tools/call", "params": {"name": "code", "arguments": {
             "source": os.environ["COVER_SOURCE"], "detachAfterSeconds": 40}}})
        result = receive()
        with open(os.environ["COVER_RESULT"], "w") as out:
            json.dump(result, out)
        proc.stdin.close()

if __name__ == "__main__":
    code()
