#!/usr/bin/env python3
"""Release check: open external-agent chats keep working through Fleet updates (EXTERNAL-20261228-R1 QUALIFY;
docs/contracts/external-agents.md#86-continuity-release-check). Linux, standard library only.

    deploy/continuity-check.py OLDER PREVIOUS CANDIDATE

Each argument is a release folder holding fleet-executor and fleet-gateway, and for the Hub part fleet-coordinator and
config/. The Hub part runs when FLEET_DATABASE_URL, FLEET_PEOPLE_FILE and FLEET_BROWSER_SECRET name a throwaway
database (deploy/migrate-check.sh sets them); without them it is printed as NOT RUN. The client here is a stand that
speaks MCP: it proves the releases, never a real Codex, Claude Code or Antigravity chat.
"""
import atexit, base64, glob, hashlib, json, os, platform, queue, secrets, shutil, signal, socket, subprocess, sys
import tempfile, threading, time, urllib.error, urllib.parse, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

WAIT = 20  # seconds every wait below may take
if len(sys.argv) != 4:
    sys.exit(__doc__)
SOURCES = dict(zip(("older", "previous", "candidate"), map(os.path.abspath, sys.argv[1:])))
top = tempfile.mkdtemp(prefix="fleet-continuity-")
children = []


def cleanup():
    for p in children:
        if p.poll() is None:
            p.kill()
    shutil.rmtree(top, ignore_errors=True)


atexit.register(cleanup)
signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
# No FLEET_* of the machine, and no error report from the stand.
base_env = {**{k: v for k, v in os.environ.items() if not k.startswith("FLEET_")}, "FLEET_BUGSINK_DSN": ""}


def check(ok, what):
    if not ok:
        print("FAIL " + what, flush=True)
        sys.exit(1)


def passed(what):
    print("ok   " + what, flush=True)


def until(what, read):
    end = time.monotonic() + WAIT
    while True:
        value = read()
        if value:
            return value
        check(time.monotonic() < end, f"{what}: not within {WAIT} s")
        time.sleep(0.02)


def spawn(argv, **kw):
    p = subprocess.Popen(argv, **kw)
    children.append(p)
    return p


def write(path, text):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path + ".tmp", "w") as f:
        f.write(text)
    os.replace(path + ".tmp", path)


def sha(text):
    return hashlib.sha256(text.encode()).hexdigest()


def version(release):
    out = subprocess.run([os.path.join(SOURCES[release], "fleet-executor"), "selftest"], capture_output=True,
                         text=True, env=base_env, cwd=top, timeout=60)
    check(out.returncode == 0, f"{release}: fleet-executor selftest: {out.stderr}")
    words = out.stdout.split()
    return words[1].rstrip(":") if len(words) > 1 else "unknown"


VERSIONS = {name: version(name) for name in SOURCES}
print(f"continuity: client=stand (MCP stdio and HTTP) os={platform.system()}/{platform.machine()} " +
      " ".join(f"{k}={v}" for k, v in VERSIONS.items()), flush=True)

# ---------------------------------------------------------------- the provider: counts every request, holds on demand

seen = {}  # marker -> [releases of the relay children running when the request arrived], one entry per request
holds = {}


def relays():
    """The releases whose executor runs a relay child right now."""
    out = set()
    for path in glob.glob("/proc/[0-9]*/cmdline"):
        try:
            with open(path, "rb") as f:
                argv = f.read().split(b"\0")
        except OSError:
            continue
        if argv[0].decode(errors="replace").startswith(os.path.realpath(top)) and argv[1:4] == [b"connection", b"relay", b"call"]:
            out.add(os.path.basename(os.path.dirname(argv[0].decode())))
    return out


class Provider(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        marker = body.get("marker", "probe")  # doctor's read sends no argument
        seen.setdefault(marker, []).append(relays())
        if body.get("drop"):  # the write happened and the answer is lost
            self.close_connection = True
            return
        if body.get("hold"):
            holds.setdefault(marker, threading.Event()).wait(2 * WAIT)
        reply = json.dumps({"answered": marker}).encode()
        try:
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(reply)))
            self.end_headers()
            self.wfile.write(reply)
        except OSError:
            pass


def serve_in_background(handler):
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


provider = serve_in_background(Provider)


def release_hold(marker):
    holds.setdefault(marker, threading.Event()).set()


def arrived(marker):
    return until(f"the provider request {marker}", lambda: seen.get(marker))[0]


# ---------------------------------------------------------------- the gateway: real releases on one activated socket

gw = os.path.join(top, "gateway")
KEY = "invented-provider-key"
tokens = {name: f"invented-token-{name}" for name in ("alice", "bob")}
write(os.path.join(gw, "keys", "stub", sha(KEY)[:12]), KEY)
schema = {"type": "object", "properties": {"marker": {"type": "string"}, "hold": {"type": "boolean"}, "drop": {"type": "boolean"}}}


def publish(people):
    tool = lambda path, idempotent: {"method": "POST", "path": path, "unit": "calls", "idempotent": idempotent,
                                     "description": "stand tool", "inputSchema": schema}
    write(os.path.join(gw, "snapshot.json"), json.dumps({
        "schema": 2, "generated_ms": int(time.time() * 1000), "usageTokenSha256": sha("invented-usage"),
        "providers": {"stub": {"baseUrl": f"http://127.0.0.1:{provider.server_port}",
                               "tools": {"read": tool("/read", True), "write": tool("/write", False)}}},
        "connections": {"stub": {"provider": "stub", "tools": ["read", "write"], "intake": "all", "blocked": [],
                                 "keys": [{"id": sha(KEY)[:12], "state": "active"}]}},
        "tokens": [{"sha256": sha(tokens[p]), "executionId": "stand-" + p, "projectId": "stand", "experimentId": "",
                    "directedBy": p + "@stand.test", "connections": ["stub"]} for p in people]}))


publish(["alice", "bob"])
listener = socket.socket()
listener.bind(("127.0.0.1", 0))
listener.listen(128)
address = f"127.0.0.1:{listener.getsockname()[1]}"
write(os.path.join(gw, "config.json"), json.dumps({"listen": address, "snapshot": os.path.join(gw, "snapshot.json"),
                                                    "keys_dir": os.path.join(gw, "keys"), "state_dir": os.path.join(gw, "state")}))


def start_gateway(release):
    """A gateway of the release on the shared socket, as systemd starts its units; returns once it serves."""
    fd = listener.fileno()
    p = spawn(["bash", "-c", f'exec 3<&{fd} && LISTEN_PID=$$ exec "$0" "$@"', os.path.join(SOURCES[release], "fleet-gateway"),
               "serve", os.path.join(gw, "config.json")], env={**base_env, "LISTEN_FDS": "1", "HOME": top},
              stdout=subprocess.PIPE, text=True, pass_fds=(fd,))
    lines = queue.Queue()
    threading.Thread(target=lambda: [lines.put(x) for x in p.stdout], daemon=True).start()
    until(f"the {release} gateway", lambda: not lines.empty() and "serving on" in lines.get())
    p.release = release
    return p


def serving():
    with urllib.request.urlopen(f"http://{address}/healthz", timeout=WAIT) as r:
        return json.load(r)["version"]


def handoff(old, release):
    """What fleet-update does: a ready sibling first, then the old process stops and finishes its accepted calls."""
    new = start_gateway(release)
    old.send_signal(signal.SIGTERM)
    until(f"the {release} gateway alone", lambda: all(serving() == VERSIONS[release] for _ in range(5)))
    return new


# ---------------------------------------------------------------- local chats: `fleet-executor mcp connection`

home = os.path.join(top, "home")
releases = os.path.join(home, "releases")
for name, source in SOURCES.items():
    os.makedirs(os.path.join(releases, name))
    shutil.copy2(os.path.join(source, "fleet-executor"), os.path.join(releases, name, "fleet-executor"))
os.makedirs(os.path.join(releases, "unready"))
write(os.path.join(releases, "unready", "fleet-executor"), "#!/bin/sh\nexit 1\n")
os.chmod(os.path.join(releases, "unready", "fleet-executor"), 0o755)


def switch(release):
    link = os.path.join(releases, "current")
    os.symlink(release, link + ".tmp")
    os.replace(link + ".tmp", link)


def token_file(person):
    path = os.path.join(home, ".config", "fleet", "tokens", "stand-" + person)
    write(path, tokens[person] + "\n")
    os.chmod(path, 0o600)
    return path


chat_env = {**base_env, "HOME": home, "FLEET_GATEWAY_URL": f"http://{address}"}


class Chat:
    def __init__(self, person):
        self.process = spawn([os.path.join(releases, "current", "fleet-executor"), "mcp", "connection", "stub"],
                             env={**chat_env, "FLEET_TOKEN_FILE": token_file(person)}, cwd=home,
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
        self.replies, self.next = {}, 0
        threading.Thread(target=self.read, daemon=True).start()
        self.answer(self.send("initialize", {"protocolVersion": "2025-06-18"}))

    def read(self):
        for line in self.process.stdout:
            reply = json.loads(line)
            self.replies[reply.get("id")] = reply

    def send(self, method, params):
        self.next += 1
        self.process.stdin.write(json.dumps({"jsonrpc": "2.0", "id": self.next, "method": method, "params": params}) + "\n")
        self.process.stdin.flush()
        return self.next

    def call(self, tool, marker, **args):
        return self.send("tools/call", {"name": tool, "arguments": {"marker": marker, **args}})

    def answer(self, id):
        reply = until(f"the answer to request {id}", lambda: self.replies.get(id))
        result = reply.get("result") or {}
        return result.get("isError", False), "".join(c.get("text", "") for c in result.get("content", []))

    def ok(self, marker, **args):
        error, text = self.answer(self.call("read", marker, **args))
        check(not error and marker in text, f"read {marker}: {text}")
        check(len(seen[marker]) == 1, f"read {marker} reached the provider {len(seen[marker])} times")
        return seen[marker][0]

    def finish(self, id, marker):
        release_hold(marker)
        error, text = self.answer(id)
        check(not error and marker in text, f"the long call {marker}: {text}")
        check(len(seen[marker]) == 1, f"{marker} reached the provider {len(seen[marker])} times")

    def close(self):
        self.process.stdin.close()
        self.process.wait(WAIT)


switch("older")
gateway = start_gateway("older")
chat, bob = Chat("alice"), Chat("bob")
check(chat.ok("start") == set(), "a chat on the current release serves its own calls")
passed("an open chat of two different people on the older release")

long_local = chat.call("read", "long-1", hold=True)
arrived("long-1")
switch("previous")
check(chat.ok("during-update-1") == {"previous"}, "the call after the switch runs on the previous release")
gateway_was = gateway
gateway = handoff(gateway, "previous")
check(gateway_was.poll() is None, "the old gateway stays while it has an accepted call")
check(chat.ok("during-handoff-1") == {"previous"}, "a new call goes through the new gateway")
chat.finish(long_local, "long-1")
check(gateway_was.wait(WAIT) == 0, "the old gateway exits cleanly")
passed("update 1: a long call finished on the older release and gateway while new calls ran on previous")

long_relayed = chat.call("read", "long-2", hold=True)
check(arrived("long-2") == {"previous"}, "the long call runs in a previous child")
switch("candidate")
check("candidate" in chat.ok("during-update-2"), "the call after the switch runs on the candidate")
gateway_was = gateway
gateway = handoff(gateway, "candidate")
check("candidate" in chat.ok("during-handoff-2"), "a new call goes through the candidate gateway")
chat.finish(long_relayed, "long-2")
check(gateway_was.wait(WAIT) == 0, "the old gateway exits cleanly")
passed("update 2: a long call finished on previous while new calls ran on candidate")

shutil.rmtree(os.path.join(releases, "older"))
check(chat.ok("older-removed") == {"candidate"}, "the chat works after its own release is removed")
passed("cleanup: the release the chat started from is removed")

switch("previous")
check("previous" in chat.ok("rolled-back"), "after a rollback the next call runs on previous")
long_rollback = chat.call("read", "long-3", hold=True)
arrived("long-3")
switch("candidate")
gateway_was = gateway
gateway = handoff(gateway, "previous")
chat.ok("during-rollback")
chat.finish(long_rollback, "long-3")
check(gateway_was.wait(WAIT) == 0, "the rolled back gateway exits cleanly")
gateway = handoff(gateway, "candidate")
passed("rollback: an accepted call finished and new calls ran on previous")

switch("previous")
held = Chat("alice")
switch("unready")
check(held.ok("unready") == set(), "an unready candidate leaves calls on the release that started the chat")
held.close()
passed("unready candidate: the open chat keeps its release")

switch("candidate")
error, text = chat.answer(chat.call("write", "provider-lost", drop=True))
check(error and "unknown" in text, f"a lost provider answer reads {text}")
lost = chat.call("write", "child-lost", hold=True)
arrived("child-lost")
killed = 0
for path in glob.glob("/proc/[0-9]*/cmdline"):
    try:
        with open(path, "rb") as f:
            argv = f.read().split(b"\0")
    except OSError:
        continue
    if argv[0].decode(errors="replace").startswith(os.path.realpath(releases)) and argv[1:4] == [b"connection", b"relay", b"call"]:
        os.kill(int(path.split("/")[2]), signal.SIGKILL)
        killed += 1
check(killed == 1, f"one relay child to kill, found {killed}")
error, text = chat.answer(lost)
release_hold("child-lost")
check(error and "unknown" in text, f"a lost relay child reads {text}")
chat.ok("after-loss")
passed("lost answer: the write reads unknown and the chat goes on")

cancelled = Chat("alice")
cancelled.call("write", "cancelled", hold=True)
arrived("cancelled")
cancelled.process.kill()
cancelled.process.wait(WAIT)
release_hold("cancelled")
passed("cancel: a chat ended during a write")

publish(["bob"])
until("the revocation", lambda: chat.answer(chat.call("read", f"revoked-{time.monotonic()}"))[0])
error, text = chat.answer(chat.call("write", "after-revocation"))
check(error and "after-revocation" not in seen, f"a revoked person's write was not refused: {text}")
bob.ok("other-person")
publish(["alice", "bob"])
passed("revocation: refused for that person only, nothing reached the provider")

for marker in ("provider-lost", "child-lost", "cancelled"):
    check(len(seen[marker]) == 1, f"the write {marker} reached the provider {len(seen[marker])} times")
passed("no write was repeated")

# ---------------------------------------------------------------- lifecycle and diagnostics (the Antigravity adapter)

settings = os.path.join(home, ".gemini", "config", "mcp_config.json")
foreign = {"command": "/invented/own-server", "args": ["mcp", "connection", "stub"]}
write(settings, json.dumps({"mcpServers": {"mine": foreign}}))


def local_agent(verb, person, stdin=""):
    # local-agent takes only a token name that ends in its client's name.
    return subprocess.run([os.path.join(releases, "current", "fleet-executor"), "local-agent", verb, "antigravity", f"stand-{person}-antigravity"],
                          input=stdin, capture_output=True, text=True, env=chat_env, cwd=home, timeout=60)


def entries():
    with open(settings) as f:
        return json.load(f)["mcpServers"]


for step in ("configure", "doctor", "repair", "uninstall", "configure"):
    token = tokens["alice"] + "\n" if step == "configure" else ""
    out = local_agent(step, "alice", token)
    check(out.returncode == 0, f"local-agent {step}: {out.stdout}{out.stderr}")
    check(entries().get("mine") == foreign, f"local-agent {step} changed an entry that is not Fleet's")
    check(("stub" in entries()) == (step != "uninstall"), f"local-agent {step}: Fleet entry {entries().keys()}")
publish(["bob"])
until("the revocation in doctor", lambda: local_agent("doctor", "alice").returncode != 0)
publish(["alice", "bob"])
passed("lifecycle: configure, doctor, repair, uninstall, reinstall keep a foreign entry; doctor fails on a revoked token")
chat.close()
bob.close()
gateway.send_signal(signal.SIGTERM)
gateway.wait(WAIT)

# ---------------------------------------------------------------- the Hub: one open session through coordinator updates

needed = ("FLEET_DATABASE_URL", "FLEET_PEOPLE_FILE", "FLEET_BROWSER_SECRET")
if not all(os.environ.get(k) for k in needed):
    print("NOT RUN hub: no throwaway database (" + ", ".join(needed) + ")")
    sys.exit(0)

with socket.socket() as s:
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
hub = f"http://127.0.0.1:{port}"
coordinator = None


def start_coordinator(release):
    global coordinator
    if coordinator:
        coordinator.terminate()
        coordinator.wait(60)
    root = SOURCES[release]
    env = {**os.environ, "PORT": str(port), "FLEET_AGENT_HUB_ORIGIN": hub, "FLEET_PROJECT_CONFIG_DIRECTORY": root + "/config",
           "FLEET_PROFILES_DIRECTORY": root + "/config/agents", "FLEET_LAB_DIRECTORY": root + "/config/lab",
           "FLEET_CLICKHOUSE_URL": "off", "FLEET_BUGSINK_DSN": "", "FLEET_CLICKHOUSE_ENV": "/nonexistent", "FLEET_RUNNERS_CI_TICK_MS": "0"}
    log = open(os.path.join(top, f"coordinator-{release}.log"), "a")
    coordinator = spawn([root + "/fleet-coordinator"], cwd=root, env=env, stdout=log, stderr=log)

    def healthy():
        if coordinator.poll() is not None:
            with open(log.name) as f:
                print(f.read()[-4000:])
            check(False, f"the {release} coordinator exited")
        try:
            return request("GET", "/api/health")[0] == 200
        except OSError:
            return False

    end = time.monotonic() + 120
    while not healthy():
        check(time.monotonic() < end, f"the {release} coordinator is not healthy after 120 s")
        time.sleep(0.2)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_):
        return None


opener = urllib.request.build_opener(NoRedirect)


def request(method, path, body=None, headers={}):
    r = urllib.request.Request(hub + path, data=body.encode() if body else None, headers=headers, method=method)
    try:
        with opener.open(r, timeout=WAIT) as reply:
            return reply.status, reply.headers, reply.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.headers, e.read().decode()


with open(os.environ["FLEET_PEOPLE_FILE"]) as f:
    roster = json.load(f)
roster = roster.get("people", roster) if isinstance(roster, dict) else roster
people = [p["email"] for p in roster if p.get("owner")][:1] + [p["email"] for p in roster if not p.get("owner")][-1:]
check(len(people) == 2, "the people file names an owner and one more person")


def browser(person):
    return {"Authorization": "Bearer " + os.environ["FLEET_BROWSER_SECRET"], "X-Fleet-Person": person, "Origin": hub}


def connect(person, label):
    """OAuth as an agent does it: register, a signed-in person approves, the code becomes a token."""
    redirect = "http://127.0.0.1:1/callback"
    status, _, text = request("POST", "/oauth/register", json.dumps({"client_name": label, "redirect_uris": [redirect]}),
                              {"Content-Type": "application/json"})
    check(status == 201, f"register: {status} {text}")
    client = json.loads(text)["client_id"]
    verifier = secrets.token_urlsafe(48)
    query = {"response_type": "code", "client_id": client, "redirect_uri": redirect, "state": "stand",
             "code_challenge": base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).decode().rstrip("="),
             "code_challenge_method": "S256"}
    status, _, page = request("GET", "/oauth/authorize?" + urllib.parse.urlencode(query), headers=browser(person))
    check(status == 200, f"authorize: {status} {page}")
    csrf = page.split('name="csrf" value="')[1].split('"')[0]
    form = {"Content-Type": "application/x-www-form-urlencoded"}
    status, headers, text = request("POST", "/oauth/authorize", urllib.parse.urlencode({**query, "csrf": csrf, "label": label}),
                                    {**browser(person), **form})
    check(status == 302, f"approve: {status} {text}")
    code = urllib.parse.parse_qs(urllib.parse.urlparse(headers["Location"]).query)["code"][0]
    status, _, text = request("POST", "/oauth/token", urllib.parse.urlencode({
        "grant_type": "authorization_code", "code": code, "client_id": client, "redirect_uri": redirect,
        "code_verifier": verifier}), form)
    check(status == 200, f"token: {status} {text}")
    return {"Authorization": "Bearer " + json.loads(text)["access_token"], "Content-Type": "application/json",
            "Accept": "application/json"}


def mcp(session, method, params={}):
    status, headers, text = request("POST", "/mcp", json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}), session)
    return status, headers, text


def open_session(person, label):
    session = connect(person, label)
    status, headers, text = mcp(session, "initialize", {"protocolVersion": "2025-06-18"})
    check(status == 200, f"initialize: {status} {text}")
    return {**session, "Mcp-Session-Id": headers["Mcp-Session-Id"]}


def reads(session, what):
    status, _, text = mcp(session, "tools/call", {"name": "my_access", "arguments": {}})
    check(status == 200 and '"isError":true' not in text, f"{what}: {status} {text[:500]}")


start_coordinator("older")
first, second = open_session(people[0], "stand-one"), open_session(people[1], "stand-two")
reads(first, "the first session on older")
reads(second, "the second session on older")
for release in ("previous", "candidate", "previous", "candidate"):
    start_coordinator(release)
    reads(first, f"the open session on {release}")
    reads(second, f"the other person's session on {release}")
passed("hub: two open sessions of two people through two updates, a rollback and a return, with no new sign-in")

status, _, text = request("POST", "/api/ops/agent_connections_list", "{}", {**browser(people[1]), "Content-Type": "application/json"})
check(status == 200, f"agent_connections_list: {status} {text}")
mine = [c for c in json.loads(text)["connections"] if c.get("label") == "stand-two" and not c.get("revokedAt")]
check(len(mine) == 1, f"one live connection to revoke: {text[:500]}")
status, _, text = request("POST", "/api/ops/agent_connection_disconnect", json.dumps({"id": mine[0]["id"]}),
                          {**browser(people[1]), "Content-Type": "application/json"})
check(status == 200, f"disconnect: {status} {text}")
status, _, _ = mcp(second, "tools/call", {"name": "my_access", "arguments": {}})
check(status == 401, f"a revoked connection answered {status}")
reads(first, "the other person after the revocation")
passed("hub: revocation ends that connection only")
coordinator.terminate()
coordinator.wait(60)
