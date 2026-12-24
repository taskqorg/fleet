#!/usr/bin/python3 -I
"""fleet-commands: the server commands agents run through Fleet.

docs/designs/fleet-project-access.md#server-commands. fleet-gateway logs in as the user fleetcmd with a key of its own;
sshd starts only this program for that key, and the program knows only the commands in COMMANDS. The command name is
SSH_ORIGINAL_COMMAND, its arguments are one JSON object on standard input, the answer is one JSON object. Nothing from
a caller ever reaches a shell, and no argument is a path.

It runs as fleetcmd, whose only standing right is reading the journal (group systemd-journal). Restart and release
work only on the services a person named with --change at the installation: a system unit through one exact sudo rule,
a user's unit as that user. No command installs or changes this program: a person installs a new version by hand.

  fleet-commands install <public key> <address the gateway comes from>[,<address>] [--change <service>...]
  fleet-commands uninstall
  fleet-commands --self-test
"""
import calendar
import datetime
import ipaddress
import json
import os
import pwd
import re
import shutil
import signal
import stat
import subprocess
import sys
import syslog
import tempfile
import time

VERSION = 2
SELF = "/usr/local/sbin/fleet-commands"
USER = "fleetcmd"
HOME = "/var/lib/fleet-commands"
SUDOERS = "/etc/sudoers.d/fleet-commands"
CHANGE = "/etc/fleet-commands.json"  # the services a person lets Fleet restart and release
RELEASE = "/usr/local/sbin/tight-release"
RELEASE_SETTINGS = "/etc/tight-release"
WAIT_SECONDS = 45  # then the job goes on without the caller, whose own limit is longer
DOCKER_PS = ["/usr/bin/docker", "ps", "--all", "--no-trunc", "--format", "json"]
ENV = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C.UTF-8", "TZ": "UTC"}

# A system unit is named by itself (caddy, lead-assistant@demo); a user unit after its user (cyprusbz/cyprusbz-web).
SERVICE = re.compile(r"(?:([a-z_][a-z0-9_-]{0,31})/)?([A-Za-z0-9][A-Za-z0-9@_.-]{0,127})")
KEY = re.compile(r"[A-Za-z0-9+/]{60,80}={0,2}")
MAX_LINES, DEFAULT_LINES = 500, 100
MAX_LINE = 2000
MAX_BYTES = 40_000  # the outside agent hub carries at most 64 KiB
SCAN_SECONDS = 20
MASK = "[masked]"
COLOUR = re.compile(r"\x1b\[[0-9;]*m")


class Refused(Exception):
    def __init__(self, code, reason):
        super().__init__(reason)
        self.code = code


# --- masking -----------------------------------------------------------------------------------------------------------

# Best effort: these patterns catch the usual shapes, and a program must not log secrets in the first place.
_WORD = (r"(?:[\w.-]*(?:passw(?:or)?d|passwd|pwd|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|"
         r"signing[_-]?key|credentials?|signature|cookie|authorization|dsn)|(?:[\w.-]*[_.-])?pass)")
_NAME = r"(?i)((?<![\w.-])" + _WORD + r"\\?[\"']?\s*(?:=>|[:=])\s*)"
MASKS = [
    (re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|\Z)", re.S), MASK),
    (re.compile(r"([a-z][a-z0-9+.-]*://)[^\s/@\"']+@", re.I), r"\1" + MASK + "@"),
    # A quoted value, escaped quotes in it included; then one inside a quoted text (JSON in JSON).
    (re.compile(_NAME + r"([\"'])(?:\\.|(?!\2)[^\\])*(?:\2|\\?\Z)", re.S), r"\1\2" + MASK + r"\2"),
    (re.compile(_NAME + r"(\\[\"'])(?:\\{3}.|(?!\2).)*(?:\2|\Z)", re.S), r"\1\2" + MASK + r"\2"),
    # A header without quotes: the rest of the line, whatever the scheme.
    (re.compile(r"(?i)((?:cookie|authorization)\s*[:=]\s*)(?![\"'\\])[^\r\n]+"), r"\1" + MASK),
    (re.compile(r"(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}"), r"\1 " + MASK),
    # A URL parameter ends at &; any other value without quotes at the next space.
    (re.compile(r"(?i)([?&](?:" + _WORD + r"|code|key|sig)=)[^&\s\"'\\]+"), r"\1" + MASK),
    (re.compile(_NAME.replace(r"(?<![\w.-])", r"(?<![\w.?&-])") + r"(?!\\?[\"'])\S+"), r"\1" + MASK),
    (re.compile(r"(?i)(\w*sess(?:ion)?[_-]?id=)[^&;\s\"'\\]+"), r"\1" + MASK),
    (re.compile(r"(?i)((?<!\S)--?" + _WORD + r"\s+)(?:\"(?:\\.|[^\"\\])*\"|'[^']*'|\S+)"), r"\1" + MASK),
    (re.compile(r"((?:/|[?&][\w.-]+=)(?<!releases/)(?<!commit/))[0-9a-f]{32,}(?![0-9A-Za-z])"), r"\1" + MASK),
    (re.compile(r"\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]*)?"), MASK),
    (re.compile(r"\b(?:sk|pk|rk|ghp|gho|ghu|ghs|ghr|github_pat|glpat|glrt|xox[a-z]|tvly|hf|ya29|AIza|AKIA|ASIA|whsec)[-_.]?[A-Za-z0-9_-]{12,}"), MASK),
]
# One line of a key or certificate that a program logged line by line.
_BASE64_LINE = re.compile(r"\s*[A-Za-z0-9+/]{48,76}={0,2}\s*")
_LONG = re.compile(r"[A-Za-z0-9_+=-]{32,}")


def _long(m):
    s = m.group(0)
    mixed = re.search(r"[a-z]", s) and re.search(r"[A-Z]", s) and re.search(r"[0-9]", s)
    return MASK if mixed else s  # a commit, a digest and a UUID are lower case and stay readable


def masked(text):
    if _BASE64_LINE.fullmatch(text) and re.search(r"[A-Z]", text):
        return MASK
    for pattern, to in MASKS:
        text = pattern.sub(to, text)
    return _LONG.sub(_long, text)


# --- arguments ---------------------------------------------------------------------------------------------------------

def service_name(value):
    m = SERVICE.fullmatch(value) if isinstance(value, str) else None
    if not m or ".." in value or m.group(2).endswith(".service"):
        raise Refused("bad-request", "service is a unit name without .service: caddy for a system unit, "
                                     "cyprusbz/cyprusbz-web for a unit of the user cyprusbz")
    return m.group(1), m.group(2)


def instant(value, default, what):
    if value in (None, ""):
        return default
    try:
        t = datetime.datetime.fromisoformat(value)
    except (TypeError, ValueError):
        raise Refused("bad-request", what + " is a time such as 2026-12-24T13:00:00Z") from None
    if t.tzinfo is None:
        t = t.replace(tzinfo=datetime.timezone.utc)
    return int(t.timestamp())


def iso(seconds):
    return datetime.datetime.fromtimestamp(seconds, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def output(argv):
    try:
        r = subprocess.run(argv, env=ENV, stdin=subprocess.DEVNULL, capture_output=True, text=True, errors="replace",
                           timeout=SCAN_SECONDS, check=False)
    except (OSError, subprocess.TimeoutExpired) as e:
        raise Refused("server-command-failed", f"{os.path.basename(argv[0])} did not answer: {type(e).__name__}") from None
    if r.returncode != 0:
        raise Refused("server-command-failed", f"{os.path.basename(argv[0])}: {masked(r.stderr.strip())[:300]}")
    return r.stdout


# --- services ----------------------------------------------------------------------------------------------------------

def uid_of(user):
    try:
        return pwd.getpwnam(user).pw_uid
    except KeyError:
        raise Refused("service-unknown", f"this server has no user {user}") from None


def journal_match(user, name):
    unit = name + ".service"
    if user:  # the unit's own output, then its user manager's lines about it; _UID cannot be forged by another user
        uid = f"_UID={uid_of(user)}"
        return [uid, "_SYSTEMD_USER_UNIT=" + unit, "+", uid, "USER_UNIT=" + unit]
    return ["_SYSTEMD_UNIT=" + unit, "+", "_PID=1", "UNIT=" + unit]


def manager_lines(user, name, count):
    """What systemd said about the unit last: started, stopped, failed with result ..."""
    unit = name + ".service"
    match = [f"_UID={uid_of(user)}", "USER_UNIT=" + unit] if user else ["_PID=1", "UNIT=" + unit]
    out = output(["journalctl", "--quiet", "--no-pager", "--all", "--output=json", "--output-fields=MESSAGE", f"--lines={count}", *match])
    return [{"at": e["at"], "text": e["text"]} for e in map(entry, out.splitlines())]


def user_units(uid):
    """The running units of one user: name -> cgroup folder. The kernel shows them without any right."""
    root, found = f"/sys/fs/cgroup/user.slice/user-{uid}.slice/user@{uid}.service", {}
    for folder, names, _ in os.walk(root):
        for n in list(names):
            if n.endswith(".service"):
                found[n[:-len(".service")]] = os.path.join(folder, n)
                names.remove(n)
    return found


def cgroup_start(folder):
    """When the unit's oldest process started."""
    ticks, boot, first = os.sysconf("SC_CLK_TCK"), 0, None
    with open("/proc/stat", encoding="ascii") as f:
        for line in f:
            if line.startswith("btime "):
                boot = int(line.split()[1])
    for sub, _, _ in os.walk(folder):
        try:
            with open(os.path.join(sub, "cgroup.procs"), encoding="ascii") as f:
                pids = f.read().split()
        except OSError:
            continue
        for pid in pids:
            try:
                with open(f"/proc/{pid}/stat", encoding="utf-8", errors="replace") as f:
                    started = boot + int(f.read().rpartition(")")[2].split()[19]) / ticks
            except (OSError, ValueError, IndexError):
                continue
            first = started if first is None else min(first, started)
    return first


def number(path):
    try:
        with open(path, encoding="ascii") as f:
            return int(f.read())
    except (OSError, ValueError):
        return None


def user_service(user, name, units=None):
    units = user_units(uid_of(user)) if units is None else units
    folder = units.get(name)
    if folder is None:
        last = manager_lines(user, name, 1)
        return {"service": f"{user}/{name}", "state": "not running" if last else "unknown",
                **({"since": last[0]["at"], "lastEvent": last[0]["text"]} if last else {})}
    started = cgroup_start(folder)
    out = {"service": f"{user}/{name}", "state": "running" if started else "active"}
    if started:
        out["since"] = iso(started)
    memory = number(os.path.join(folder, "memory.current"))
    if memory is not None:
        out["memoryMiB"] = memory >> 20
    return out


def stamp(value):
    return iso(int(value[1:])) if re.fullmatch(r"@[1-9][0-9]*", value or "") else None


def system_services(names):
    if not names:
        return []
    shown = output(["systemctl", "show", "--timestamp=unix", "--property=Id,LoadState,ActiveState,SubState,Result,NRestarts,MemoryCurrent,"
                    "ActiveEnterTimestamp,InactiveEnterTimestamp,ExecMainStatus", "--", *[n + ".service" for n in names]])
    out = []
    for name, block in zip(names, shown.strip().split("\n\n")):
        p = dict(line.partition("=")[::2] for line in block.splitlines())
        if p.get("LoadState") == "not-found":
            out.append({"service": name, "state": "unknown"})
            continue
        state = p.get("ActiveState", "unknown")
        row = {"service": name, "state": "running" if p.get("SubState") == "running" else "not running" if state == "inactive" else state}
        since = stamp(p.get("ActiveEnterTimestamp") if state == "active" else p.get("InactiveEnterTimestamp"))
        if since:
            row["since"] = since
        if p.get("Result") not in (None, "", "success"):
            row["result"] = f"{p['Result']} (exit status {p.get('ExecMainStatus', '?')})"
        if p.get("NRestarts", "0") not in ("", "0"):
            row["restarts"] = int(p["NRestarts"])
        if p.get("MemoryCurrent", "").isdigit():
            row["memoryMiB"] = int(p["MemoryCurrent"]) >> 20
        out.append(row)
    return out


def every_service():
    """Every running or failed system service, and every running service of a user."""
    units = json.loads(output(["systemctl", "list-units", "--type=service", "--state=running,failed,activating,reloading", "--output=json"]))
    names = [u["unit"][:-len(".service")] for u in units if not u["unit"].startswith("user@")]
    out = system_services(names)
    for p in sorted(pwd.getpwall(), key=lambda p: p.pw_name):
        running = user_units(p.pw_uid) if p.pw_uid else {}
        out += [user_service(p.pw_name, n, running) for n in sorted(running)]
    return out


def containers():
    """Docker's list needs root, so sudo allows this one exact command. Podman containers are services of their user."""
    if not os.path.exists(DOCKER_PS[0]):
        return None
    out = []
    for line in output(["sudo", "-n", *DOCKER_PS]).splitlines():
        c = json.loads(line)
        out.append({"container": c.get("Names"), "image": c.get("Image"), "state": c.get("State"), "status": c.get("Status")})
    return out


def release(user, name):
    """The release a service runs: its own release link or the user's, else the folder of the program it started."""
    if user:
        short = name.removeprefix(user + "-")
        for link in (f"/srv/{user}/current-{short}", f"/srv/{user}/current"):
            try:
                return {"release": os.path.basename(os.readlink(link).rstrip("/")), "releasedAt": iso(os.lstat(link).st_mtime)}
            except OSError:
                continue
    unit = name + ".service"
    match = [f"_UID={uid_of(user)}", "_SYSTEMD_USER_UNIT=" + unit] if user else ["_SYSTEMD_UNIT=" + unit]
    line = output(["journalctl", "--quiet", "--no-pager", "--output=json", "--output-fields=_EXE", "--lines=1", *match]).strip()
    m = re.search(r"/releases/([A-Za-z0-9._-]+)/", json.loads(line).get("_EXE") or "") if line else None
    return {"release": m.group(1)} if m else {}


def granted(args):
    """The services the gateway's grant names. ["*"] is the whole host."""
    names = args.get("services")
    if not isinstance(names, list) or not names or len(names) > 100:
        raise Refused("bad-request", "services is missing")
    return None if names == ["*"] else [service_name(n) for n in names]


def states(names):
    system = iter(system_services([n for u, n in names if not u]))
    return [user_service(u, n) if u else next(system) for u, n in names]


# --- commands ----------------------------------------------------------------------------------------------------------

def server_state(args):
    if args.get("service"):
        user, name = service_name(args["service"])
        row = states([(user, name)])[0]
        if row["state"] == "unknown":
            raise Refused("service-unknown", f"this server has no service {args['service']}; server_state without a service lists them")
        return {**row, **release(user, name), "events": manager_lines(user, name, 5)}
    names = granted(args)
    if names is not None:
        return {"services": states(names)}
    out = {"services": every_service(), "note": "Stopped services of a user are not listed; ask for one by name."}
    try:
        found = containers()
        if found is not None:
            out["containers"] = found
    except Refused as e:  # the services are still an answer
        out["note"] += f" The container list failed: {e}."
    return out


def entry(line):
    e = json.loads(line)
    text = e.get("MESSAGE")
    if isinstance(text, list):
        text = bytes(b for b in text if isinstance(b, int) and 0 <= b < 256).decode("utf-8", "replace")
    text = masked(COLOUR.sub("", text) if isinstance(text, str) else "")
    return {"at": iso(int(e["__REALTIME_TIMESTAMP"]) // 1_000_000), "priority": int(e.get("PRIORITY") or 6),
            "text": text if len(text) <= MAX_LINE else text[:MAX_LINE] + " [cut]"}


def server_logs(args):
    user, name = service_name(args.get("service"))
    now = int(time.time())
    until = instant(args.get("until"), now, "until")
    since = instant(args.get("since"), until - 3600, "since")
    if since >= until:
        raise Refused("bad-request", "since must be before until")
    want = args.get("lines") or DEFAULT_LINES
    if not isinstance(want, int) or not 1 <= want <= MAX_LINES:
        raise Refused("bad-request", f"lines is 1 to {MAX_LINES}")
    needle = args.get("filter") or ""
    if not isinstance(needle, str) or len(needle) > 200:
        raise Refused("bad-request", "filter is a text of at most 200 characters")
    argv = ["timeout", str(SCAN_SECONDS), "journalctl", "--quiet", "--no-pager", "--all", "--reverse", "--output=json",
            "--output-fields=MESSAGE,PRIORITY", f"--since=@{since}", f"--until=@{until}", *journal_match(user, name)]
    lines, size, stopped = [], 0, None
    with subprocess.Popen(argv, env=ENV, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          text=True, errors="replace") as p:
        for raw in p.stdout:
            e = entry(raw)
            # The filter reads the masked text, so guessing with it cannot find a masked value.
            if needle.lower() not in e["text"].lower():
                continue
            size += len(json.dumps(e))
            if len(lines) == want or size > MAX_BYTES:
                stopped = "lines" if len(lines) == want else "size"
                p.terminate()  # timeout passes it on to journalctl
                break
            lines.append(e)
    if stopped is None and p.returncode == 124:
        stopped = "time"
    elif stopped is None and p.returncode != 0:
        raise Refused("server-command-failed", f"journalctl ended with status {p.returncode}")
    if not lines and states([(user, name)])[0]["state"] == "unknown":
        raise Refused("service-unknown", f"this server has no service {args['service']}; server_state lists them")
    out = {"service": args["service"], "since": iso(since), "until": iso(until), "lines": lines[::-1]}
    if stopped:
        out["truncated"] = stopped
        out["note"] = ("These are the newest matching lines; older ones exist. " if stopped != "time" else
                       f"Reading stopped after {SCAN_SECONDS} seconds; older lines were not searched. ") + \
            "Set until to the first line's time, or narrow the window or filter."
    elif not lines:
        out["note"] = "No matching line in this window. The journal keeps only recent days; the default window is one hour."
    return out


def server_host(_):
    disks, seen = [], set()
    with open("/proc/mounts", encoding="utf-8", errors="replace") as f:
        for line in f:
            device, mount, kind = line.split()[:3]
            if not device.startswith("/dev/") or device in seen or kind == "squashfs":
                continue
            try:
                s = os.statvfs(mount)
            except OSError:
                continue
            seen.add(device)
            total, free = s.f_blocks * s.f_frsize, s.f_bavail * s.f_frsize
            disks.append({"mount": mount, "totalGiB": round(total / 2**30, 1), "freeGiB": round(free / 2**30, 1),
                          "usedPercent": round(100 - 100 * free / total) if total else 0})
    with open("/proc/meminfo", encoding="ascii") as f:
        m = {k: int(v.split()[0]) for k, v in (line.split(":", 1) for line in f)}
    with open("/proc/uptime", encoding="ascii") as f:
        up = float(f.read().split()[0])
    return {"at": iso(time.time()), "bootedAt": iso(time.time() - up), "cpus": os.cpu_count(), "load": list(os.getloadavg()),
            "memory": {k: m[n] >> 10 for k, n in (("totalMiB", "MemTotal"), ("availableMiB", "MemAvailable"),
                                                  ("swapTotalMiB", "SwapTotal"), ("swapFreeMiB", "SwapFree"))}, "disks": disks}


def server_timers(args):
    names = granted(args)
    timers = json.loads(output(["systemctl", "list-timers", "--all", "--output=json"]))
    wanted = None if names is None else {n for u, n in names if not u}
    rows = [t for t in timers if (t.get("activates") or "").endswith(".service") and (wanted is None or t["activates"][:-len(".service")] in wanted)]
    last = system_services([t["activates"][:-len(".service")] for t in rows])
    out = [{"timer": t["unit"], "next": iso(t["next"] // 1_000_000) if t.get("next") else None,
            "last": iso(t["last"] // 1_000_000) if t.get("last") else None, "serviceState": s} for t, s in zip(rows, last)]
    if names is None:
        return {"timers": out, "note": "Timers of a user's own services are not listed; server_state of the service shows its last runs."}
    for u, n in names:
        if u and (events := manager_lines(u, n, 2)):
            out.append({"service": f"{u}/{n}", "events": events})
    return {"timers": out, "note": "For a user's service the last events are shown; Fleet cannot read its next run."}


def changeable():
    try:
        with open(CHANGE, encoding="ascii") as f:
            return json.load(f)["services"]
    except FileNotFoundError:
        return []


def change_target(args):
    user, name = service_name(args.get("service"))
    if args["service"] not in changeable():
        raise Refused("not-granted", f"this server does not let Fleet change {args['service']}; a person adds it as root with "
                                     "fleet-commands install ... --change")
    return user, name


def release_argv(user, args):
    action, sha = args.get("action"), args.get("release") or ""
    if not user or not os.path.exists(f"{RELEASE_SETTINGS}/{user}.json"):
        raise Refused("bad-request", f"{args.get('service')} has no release command on this server")
    if action not in ("status", "rollback", "activate") or (action == "activate") != bool(re.fullmatch(r"[0-9a-f]{40}", sha)):
        raise Refused("bad-request", "action is status, rollback, or activate with release, the 40-digit commit of a release "
                                     "that status lists")
    return [RELEASE, action, *([sha] if sha else [])]


def job(argv, env):
    """Runs argv apart from the caller's connection: a lost connection does not cut a release in half."""
    with tempfile.TemporaryFile() as log:
        p = subprocess.Popen(argv, env=env, cwd="/", stdin=subprocess.DEVNULL, stdout=log, stderr=subprocess.STDOUT, start_new_session=True)
        try:
            code = p.wait(WAIT_SECONDS)
        except subprocess.TimeoutExpired:
            code = None
        log.seek(0)
        text = COLOUR.sub("", log.read(1 << 20).decode("utf-8", "replace"))
    out = {"state": "running" if code is None else "done" if code == 0 else "failed", "output": [masked(l)[:MAX_LINE] for l in text.splitlines()[-40:]]}
    if code is None:
        out["note"] = f"Still running after {WAIT_SECONDS} seconds and goes on by itself. Do not repeat it; read server_state of the service."
    elif code:
        out["exitStatus"] = code
    return out


def as_service():
    """The part that runs as the service's user, started by sudo from change()."""
    user = pwd.getpwuid(os.getuid())
    args = json.loads(sys.stdin.buffer.read(65536))
    owner, name = change_target(args)
    if user.pw_uid == 0 or owner != user.pw_name:
        raise Refused("bad-request", "the service belongs to another user")
    env = {**ENV, "HOME": user.pw_dir, "USER": user.pw_name, "LOGNAME": user.pw_name, "XDG_RUNTIME_DIR": f"/run/user/{user.pw_uid}",
           "DBUS_SESSION_BUS_ADDRESS": f"unix:path=/run/user/{user.pw_uid}/bus"}
    if "action" in args:
        return job(release_argv(owner, args), env)
    return job(["systemctl", "--user", "restart", "--", name + ".service"], env)


def change(args):
    user, name = change_target(args)
    if "action" in args:  # a release where there is no release user is refused here, before anything runs
        release_argv(user, args)
    if user:
        try:
            r = subprocess.run(["sudo", "-n", "-u", user, SELF, "as-service"], env=ENV, input=json.dumps(args), capture_output=True, text=True,
                               errors="replace", timeout=WAIT_SECONDS + 15, check=False, cwd="/")
            out = json.loads(r.stdout)
        except (OSError, ValueError, subprocess.TimeoutExpired):
            raise Refused("server-change-unconfirmed", "the change gave no answer; read server_state of the service before you repeat it") from None
        if "error" in out:
            raise Refused(out["error"], out["reason"])
    else:
        out = job(["sudo", "-n", "/usr/bin/systemctl", "restart", name + ".service"], ENV)
    if args.get("action") != "status" and out["state"] != "running":
        time.sleep(3)  # a program that dies at its start shows it by then
    try:
        out["now"] = {**states([(user, name)])[0], **release(user, name)}
    except Refused as e:  # the change itself is answered
        out["now"] = {"state": "not read: " + str(e)}
    return {"service": args["service"], **out}


def server_restart(args):
    return change({"service": args.get("service")})


def server_release(args):
    return change({"service": args.get("service"), "action": args.get("action"), "release": args.get("release")})


def version(_):
    return {"version": VERSION, "change": changeable()}


COMMANDS = {f.__name__: f for f in (version, server_state, server_logs, server_host, server_timers, server_restart, server_release)}


def serve():
    command = os.environ.get("SSH_ORIGINAL_COMMAND", "")
    raw = sys.stdin.buffer.read(65537)  # first: a refusal must not cut the caller's input
    try:
        if command not in COMMANDS:
            raise Refused("server-command-unknown", f"fleet-commands {VERSION} on this server does not know this command; "
                                                    "a person installs the current version as root")
        try:
            args = json.loads(raw or b"{}")
        except ValueError:
            args = None
        if len(raw) > 65536 or not isinstance(args, dict):
            raise Refused("bad-request", "the arguments are one JSON object")
        syslog.openlog("fleet-commands", syslog.LOG_PID, syslog.LOG_AUTHPRIV)
        syslog.syslog(json.dumps({"command": command, **{k: str(args[k])[:200] for k in ("service", "action", "release", "actor", "call") if args.get(k)}}))
        out = COMMANDS[command](args)
    except Refused as e:
        out = {"error": e.code, "reason": str(e)}
    json.dump(out, sys.stdout)
    print()


# --- installation, by a person as root -----------------------------------------------------------------------------------

def must(argv):
    subprocess.run(argv, env=ENV, check=True)


def write(path, text, mode):
    tmp = path + ".new"
    with open(tmp, "w", encoding="ascii") as f:
        f.write(text)
    os.chmod(tmp, mode)
    os.chown(tmp, 0, 0)
    os.replace(tmp, path)


def release_roots():
    return [f"/srv/{d}" for d in sorted(os.listdir("/srv")) if os.path.islink(f"/srv/{d}/current")] if os.path.isdir("/srv") else []


def sudo_rules(targets):
    """Exact commands only: Docker's list, the restart of each named system unit, and this program as each service user."""
    rules = [f"(root) NOPASSWD: {' '.join(DOCKER_PS)}"] if os.path.exists(DOCKER_PS[0]) else []
    rules += [f"(root) NOPASSWD: /usr/bin/systemctl restart {n}.service" for u, n in targets if not u]
    rules += [f"({u}) NOPASSWD: {SELF} as-service" for u in sorted({u for u, _ in targets if u})]
    return [f"{USER} ALL={r}\n" for r in rules]


USAGE = "usage: fleet-commands install <ed25519 public key body> <address the gateway comes from>[,<address>] [--change <service>...]"


def addresses(text):
    """Plain addresses only: a pattern or a network would open the key to other machines."""
    try:
        return [ipaddress.ip_address(a) for a in text.split(",")]
    except ValueError:
        return None


def install(key, address, change):
    if os.geteuid() != 0:
        sys.exit("install runs as root")
    if not KEY.fullmatch(key) or not addresses(address):
        sys.exit(USAGE)
    try:
        targets = [service_name(n) for n in change]
        lost = [n for n, s in zip(change, states(targets)) if s["state"] == "unknown"]
    except Refused as e:
        sys.exit(str(e))
    if lost or any(u in ("root", USER) for u, _ in targets):
        sys.exit("cannot let Fleet change: " + ", ".join(lost or change))
    s = os.lstat(SELF)
    if not stat.S_ISREG(s.st_mode) or s.st_uid != 0 or s.st_mode & 0o022:
        sys.exit(f"{SELF} must be a file of root that nobody else can write")
    try:
        pwd.getpwnam(USER)
    except KeyError:
        must(["useradd", "--system", "--user-group", "--no-create-home", "--home-dir", HOME, "--shell", "/bin/sh", USER])
    must(["usermod", "--groups", "systemd-journal", USER])
    # The key line belongs to root, so the user cannot widen it.
    for folder in (HOME, HOME + "/.ssh"):
        os.makedirs(folder, exist_ok=True)
        os.chown(folder, 0, 0)
        os.chmod(folder, 0o755)
    write(HOME + "/.ssh/authorized_keys", f'restrict,command="{SELF}",from="{address}" ssh-ed25519 {key} fleet-commands\n', 0o644)
    write(CHANGE, json.dumps({"services": change}) + "\n", 0o644)
    rules = sudo_rules(targets)
    if not rules and os.path.exists(SUDOERS):
        os.unlink(SUDOERS)
    if rules:
        check = SUDOERS.replace("sudoers.d/", "") + ".check"  # outside sudoers.d until visudo accepted it
        write(check, "".join(rules), 0o440)
        try:
            must(["visudo", "-cf", check])
            os.replace(check, SUDOERS)
        finally:
            if os.path.exists(check):
                os.unlink(check)
    for root in release_roots():  # passage only, to read where the release link points
        if shutil.which("setfacl"):
            must(["setfacl", "-m", f"u:{USER}:--x", root])
        else:
            print(f"warning: no setfacl; the release of the services in {root} stays unknown", file=sys.stderr)
    print(f"fleet-commands {VERSION} installed for {USER}; Fleet may change: {', '.join(change) or 'nothing'}")


def end_processes(uid):
    """Ends every process of the user: the gateway keeps its login open, and userdel refuses while one runs."""
    for _ in range(50):
        found = False
        for pid in filter(str.isdigit, os.listdir("/proc")):
            try:
                with open(f"/proc/{pid}/status", encoding="utf-8", errors="replace") as f:
                    status = f.read()
                if re.search(rf"^Uid:\t{uid}\t", status, re.M) and not re.search(r"^State:\tZ", status, re.M):
                    found = True
                    os.kill(int(pid), signal.SIGKILL)
            except OSError:
                continue
        if not found:
            return
        time.sleep(0.2)
    raise OSError("its processes do not end")


def drop_passage(root, uid):
    if not re.search(rf"^user:{uid}:", output(["getfacl", "-cpn", root]), re.M):
        return
    must(["setfacl", "-x", f"u:{uid}", root])
    if not re.search(r"^(?:default:|user:\d|group:\d)", output(["getfacl", "-cpn", root]), re.M):
        must(["setfacl", "-b", root])  # no entry is left, so no mask either


def remove(path):
    if os.path.isdir(path):
        shutil.rmtree(path)
    elif os.path.lexists(path):
        os.unlink(path)


def uninstall():
    """Each step runs even if another one failed. The program goes last and only when nothing is left, so that a person
    can run it again."""
    if os.geteuid() != 0:
        sys.exit("uninstall runs as root")
    left = []

    def step(what, fn, *args):
        try:
            fn(*args)
        except (OSError, subprocess.SubprocessError, Refused) as e:
            left.append(f"{what}: {e}")

    step(HOME, remove, HOME)  # the key first: no new login
    step(SUDOERS, remove, SUDOERS)
    step(CHANGE, remove, CHANGE)
    try:
        uid = pwd.getpwnam(USER).pw_uid
    except KeyError:
        uid = None
    if uid:
        step(f"processes of {USER}", end_processes, uid)
        if shutil.which("setfacl"):
            for folder in sorted(os.scandir("/srv"), key=lambda d: d.name) if os.path.isdir("/srv") else []:
                if folder.is_dir(follow_symlinks=False):  # with or without a release link now
                    step(f"access of {USER} ({uid}) to {folder.path}", drop_passage, folder.path, uid)
        if any(l.startswith("access of") for l in left):  # without the user its access could not be found again
            left.append(f"user {USER}: kept until its access is removed; it has no key any more")
        else:
            step(f"user {USER}", must, ["userdel", USER])
    if left:
        sys.exit("fleet-commands is not fully removed; run uninstall again. Left:\n" + "\n".join(left))
    os.unlink(SELF)
    print("fleet-commands removed")


def self_test():
    bad = []

    def check(what, got, want):
        if got != want:
            bad.append(f"{what}: {got!r}, want {want!r}")

    # Invented values.
    for line, want in {
        'login password="hunter2 x" ok': 'login password="[masked]" ok',
        'login password="a\\"b c" ok': 'login password="[masked]" ok',
        "DB_PASSWORD=a&b,c;d PORT=5432": "DB_PASSWORD=[masked] PORT=5432",
        "SMTP_PASS=abc pass=def bypass=1": "SMTP_PASS=[masked] pass=[masked] bypass=1",
        '{"accessToken":"abc","user":"u1"}': '{"accessToken":"[masked]","user":"u1"}',
        '{\\"refresh_token\\":\\"a\\\\\\"b\\",\\"n\\":1}': '{\\"refresh_token\\":\\"[masked]\\",\\"n\\":1}',
        "Authorization: Bearer abcdefgh12345678": "Authorization: [masked]",
        "Authorization: ApiKey abc": "Authorization: [masked]",
        '{"authorization":"token abc","n":1}': '{"authorization":"[masked]","n":1}',
        "Cookie: a=1; CF_Authorization=zzz": "Cookie: [masked]",
        "PHPSESSID=abc sessionid=def; x": "PHPSESSID=[masked] sessionid=[masked]; x",
        "postgres://app:pw@127.0.0.1/db": "postgres://[masked]@127.0.0.1/db",
        "GET /cb?token=abc&x=1&code=4/0Ab": "GET /cb?token=[masked]&x=1&code=[masked]",
        "run --password abc --db-token 'a b' -v": "run --password [masked] --db-token [masked] -v",
        "GET /reset/0123456789abcdef0123456789abcdef?h=0123456789abcdef0123456789abcdef": "GET /reset/[masked]?h=[masked]",
        "key ghp_abcdefghijklmnop1234 used": "key [masked] used",
        "blob Abcdefghijklmnop1234567890QRSTUVWX end": "blob [masked] end",
        "tokens: 1200, sessionId: s1": "tokens: 1200, sessionId: s1",
        "release 3b7cab0844ec25a512852dc1fb8235ef60db878b": "release 3b7cab0844ec25a512852dc1fb8235ef60db878b",
        "/srv/a/releases/3b7cab0844ec25a512852dc1fb8235ef60db878b/x": "/srv/a/releases/3b7cab0844ec25a512852dc1fb8235ef60db878b/x",
        "run 88fdbb35-2707-4669-ad80-222bfcaddd65 ok": "run 88fdbb35-2707-4669-ad80-222bfcaddd65 ok",
    }.items():
        check("mask", masked(line), want)
        check("mask twice", masked(masked(line)), want)
    check("key line", masked("AbCdEfGhIjKlMnOp/QrStUvWxYz0123456789+AbCdEfGhIjKl/MnOpQrStUv"), MASK)
    check("private key", masked("-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----"), MASK)
    for name, ok in {"caddy": True, "cyprusbz/cyprusbz-web": True, "lead-assistant@demo": True, "postgresql@18-main": True,
                     "../etc": False, "a/../b": False, "a b": False, "x;id": False, "-n": False, "a*": False, "caddy.service": False,
                     "Root/x": False, "": False, "a/b/c": False, "a\nb": False}.items():
        try:
            service_name(name)
            got = True
        except Refused:
            got = False
        check("service " + repr(name), got, ok)
    for text, ok in {"127.0.0.1": True, "155.103.4.2,2001:db8::1": True, "10.0.0.0/8": False, "*": False, "": False, '1.2.3.4" x': False}.items():
        check("address " + repr(text), bool(addresses(text)), ok)
    check("time", instant("2026-12-24T13:00:00Z", 0, "since"), calendar.timegm((2026, 12, 24, 13, 0, 0)))
    check("sudo rules", [r for r in sudo_rules([(None, "caddy"), ("app", "app-web"), ("app", "app-worker")]) if "docker" not in r],
          [f"{USER} ALL=(root) NOPASSWD: /usr/bin/systemctl restart caddy.service\n", f"{USER} ALL=(app) NOPASSWD: {SELF} as-service\n"])
    done = job([sys.executable, "-c", "print('token=abc'); raise SystemExit(3)"], ENV)
    check("job", done, {"state": "failed", "output": ["token=[masked]"], "exitStatus": 3})
    for action in ("status", "rollback", "activate", None):
        try:
            release_argv(None, {"service": "caddy", "action": action, "release": "0" * 40 if action == "activate" else None})
            bad.append(f"release {action} of a system unit was accepted")
        except Refused as e:
            check("release of a system unit", e.code, "bad-request")
    try:
        change({"service": "not-named-at-the-installation"})
        bad.append("a service nobody allowed was changed")
    except Refused as e:
        check("change", e.code, "not-granted")
    check("entry", entry(json.dumps({"MESSAGE": [104, 105], "__REALTIME_TIMESTAMP": "1000000"})),
          {"at": "1970-01-01T00:00:01Z", "priority": 6, "text": "hi"})
    print("\n".join(bad) or "self-test ok")
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    if sys.argv[1:] == ["--self-test"]:
        self_test()
    elif sys.argv[1:2] == ["install"]:
        if len(sys.argv) < 4 or len(sys.argv) > 4 and sys.argv[4] != "--change":
            sys.exit(USAGE)
        install(sys.argv[2], sys.argv[3], sys.argv[5:])
    elif sys.argv[1:] == ["uninstall"]:
        uninstall()
    elif sys.argv[1:] == ["as-service"]:
        try:
            answer = as_service()
        except Refused as e:
            answer = {"error": e.code, "reason": str(e)}
        print(json.dumps(answer))
    elif len(sys.argv) > 1 or "SSH_ORIGINAL_COMMAND" not in os.environ:
        sys.exit(__doc__)
    else:
        serve()
