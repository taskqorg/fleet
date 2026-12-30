# Fleet code mode

Code mode gives an agent one tool that runs JavaScript. Inside that code, every Fleet tool, every granted connection and the agent's own file and shell tools are functions. The agent chains, loops over, filters and parallelizes calls in code, and only the value the code returns enters its context. The tool is an executor MCP server, so it works the same way in every harness Fleet runs: `codex`, `claude`, `antigravity` and `acp`.

## Purpose

- **Less context, fewer turns.** With separate tools, each call result passes through the model's context, and the model rereads it on every later turn. In code, intermediate results stay in variables.
- **Whole turns in one call.** A turn's reads, searches, commands, edits and tool calls run in one script. The agent pays one round trip instead of one per step, and the native tools it no longer needs are hidden.
- **Orchestration in code.** A coordinator starts workers, waits for them, compares their results and returns a short summary. Its context holds the summary, not every worker's transcript.
- **One mechanism for every harness.** Claude Code has its own Code Mode (`CLAUDE_CODE_EXPERIMENTAL_CODE_MODE`). Claude Code 2.1.319 refuses it outside the interactive terminal ("for now it only works in the interactive terminal"), and Fleet runs Claude headless, so Fleet cannot use it. The other harnesses have no equivalent.

Background: Cloudflare's "Code Mode" article and server-side `search` and `execute` tools; Claude Code's client-side `REPL` and `poll` tools, where every native tool (`Read`, `Write`, `Edit`, `Glob`, `Grep`, a shell) is a function in the script and the direct tools are hidden; recursive language models (RLM), where the REPL persists, starts sub-agents and holds large inputs as variables.

Measured before the host functions existed ([#642](https://github.com/taskqorg/fleet/issues/642)): Claude research runs with `only` cost 24–40% less; Claude worker runs, which also read and write files and run commands, cost 4–52% more. Their traces alternate `code` and native `Bash`, because the runtime could neither write files nor run commands.

## Terms

- **Code server:** `fleet-executor mcp code`, the MCP server that serves the `code` and `poll` tools for one execution.
- **Runtime:** the Node process that the code server starts for the execution. It keeps its global state between `code` calls.
- **Bridge function:** a function in the runtime that sends one tool call to the code server and returns its result.
- **Host functions:** `read`, `glob`, `grep`, `write`, `edit` and `sh`: the agent's file and shell tools inside the runtime.

## Profile setting

An agent profile selects code mode with `codeMode` ([profile schema](../../contracts/profile.schema.json)):

| Value | Effect |
|---|---|
| absent | No code server. |
| `add` | The code server is added. The `fleet` server and the connection servers stay, so the agent can call each tool directly or through code. |
| `only` | The code server replaces the `fleet` server and the connection servers, and the native tools that host functions cover are hidden where the harness allows it ([hidden native tools](#hidden-native-tools)). Fleet tools and connections are reachable only through `code`. |

The setting needs at least one bridged source: Fleet tools (`fleetTools`, on by default) or a granted connection. `ParseProfile` refuses `codeMode` with `fleetTools: false` and no connections. When access filtering leaves no connection at launch, the launch fails with `codeMode needs Fleet tools or a connection`. A named MCP grant and a connection cannot use the name `code`.

The executor passes the code server's spec in a 0600 file beside the run file (`runs/<execution>.code.json`), not in argv, because Fleet operations and connection schemas can outgrow one argument. The file is removed with the run file.

### Hidden native tools

With `only`, the harness offers no native tool that a host function covers:

| Harness | Hidden | Stays |
|---|---|---|
| `claude` | `Bash`, `Write`, `Edit`, `Glob` and `Grep` leave `--tools` and `--allowedTools`. | `Read`, the only way to see an attached image or PDF; `Task`, `TaskStop`, `Skill`, web tools. |
| `codex` | The shell: `--disable shell_tool --disable unified_exec` (checked with Codex 0.167). | `apply_patch`: Codex has no switch for it. |
| `antigravity`, `acp` | Nothing: the ACP launch has no tool switch. | Every native tool. |

With `add`, every native tool stays.

## Tools

### `code`

Input: `{source: string, detachAfterSeconds?: number}`.

- `source` is the body of an async function. It may use `await`, `return` and `Promise.all`.
- Without an explicit `return`, the last expression statement is the result. The runtime returns the shortest tail of the source, after a newline or `;`, that compiles as one expression after a prefix that compiles on its own. A bare `return` across a line break keeps JavaScript's usual behavior. A line that starts with a binary operator or a dot continues the line before it, so it is never split off; `!` alone starts a new one. A `;` inside a trailing line comment is no split point, a trailing function or class declaration is never the result, so it stays hoisted, and a trailing assignment (`state.x = ...`) is not either, so a value kept for later calls stays out of the reply. A last line that starts with `(`, `[` or a template is the result, unlike plain JavaScript, which would call or index the line before it: `({a, b})` on the last line returns the object.
- The runtime keeps one global object for the whole execution. `state` is a persistent object for values that later calls read, for example `state.issues = await ...`. Variables declared with `let`, `const` or `var` live only inside one call.
- `print(...values)` and `console.log` append a line to the call's output; `process.stdout.write` appends its text as is.
- The runtime does not cut the output or the value. The agent controls their size in its code.

The tool description follows Claude Code's own rules: few, full scripts; batch all operations of a step into one call; `Promise.all` for parallel work; the last expression is the result; `fleet.$tools()` only to look up a name or schema. Its example reads several files, greps, calls a connection and returns a compact object. It names only the host functions this execution has.

When a connection lists both `server_logs` and `server_state`, the compact listing includes the provider's guidance for the log `service` argument. Call `server_state({})` on that connection and copy an exact returned service ID into `server_logs`.

#### Reply

The reply is MCP text parts, so the agent reads the value itself, not an escaped JSON string:

1. The printed output, when there is any.
2. For a finished job, the value: a nonempty string as is, the empty string as `""`, any other value as compact JSON, and `null` for none.
3. A part that starts with `[code] ` and a JSON object, only when it carries something: `status` and `jobId` while the job runs; `status: "failed"` and `error: {message, stack}` for a failed job; `newRuntime: true`; `calls` when a bridged call did not end `ok` or the job failed. A successful final reply omits a batch of all-successful calls. A running reply includes completed call outcomes so a later failure has no hidden effects. Running and failed job replies also carry metadata as MCP `structuredContent`. A completed job delivers its value and any metadata as text parts so a client that prefers `structuredContent` still sees its value. Programmatic clients can identify completed-job metadata under `_meta["fleet/code"]`.

A failed job replies `isError: true`. Replies that are not a job's result (the `poll` listing, `reset`, an unknown `jobId`, a missing `source`) are one `[code] ` part.

`detachAfterSeconds` defaults to 25. When the code is still running at that time, `code` replies with `status: "running"` and the output so far. The code keeps running. The executor's MCP filter forwards one request at a time, so a second call waits for the first reply; with the 25 s default, two calls in a row still answer within Codex's default MCP tool timeout of 60 seconds; a third parallel call can miss it. A value above 50 counts as 50: a longer reply wait would lose the reply in Codex and hold every later call, `poll` reset included. The value is a reply time, not a limit on how long the code runs.

### `poll`

Input: `{jobId: string, waitSeconds?: number}`.

- Replies with the job's final result, in the [`code` reply](#reply) shape, once the job ends.
- Replies `status: "running"` with the text printed so far when `waitSeconds` (default 25, at most 50; 0 answers at once) pass first.
- Each reply for a job carries only the output and `calls` added since that job's previous reply.
- A final result is returned once. The code server then drops the job, so it keeps no delivered output or value, and a later `poll` of that `jobId` answers `unknown jobId`. An undelivered job keeps its output until it is polled or the execution ends.
- `poll` without `jobId` lists the unfinished and undelivered jobs with their status.
- `poll {reset: true}` stops the runtime, for code that never yields (`while (true) {}`), and kills running `sh` commands. Every running job fails with `runtime-exited` once its bridged calls in flight end, and `state` is lost.

## Bridge functions

- `fleet.<tool>(args)` calls each tool of the `fleet` server for this execution: `session_start`, `session_fork`, `message_send`, `ask`, `execution_status`, `artifact_save`, the project operations, the director's operations and the others ([tool list](../../go/executor/mcp-tools.json)). The code server runs the same handler as the `fleet` server, with the same context and journal.
- `conn["<connection>"].<tool>(args)` calls a granted connection's tool through the gateway with this run's token ([call methods](fleet-connections.md#5-call-methods)). The bridge offers the same tools as the direct connection server: names of letters, digits and `_`.
- With `only`, the code server's MCP `instructions` carry each granted connection's instructions, which the removed connection servers gave. With `add` the direct servers still give them, so they are not repeated.
- `fleet.$tools()` and `conn["<connection>"].$tools()` return the names, descriptions and input schemas. The agent looks up a tool there instead of loading every schema into its context.
- A bridge function returns the tool's result, parsed from JSON when the result is JSON. A tool error rejects the promise with `FleetCallError {tool, outcome, code, output}`.
- Calls may run in parallel. The code server serves each bridge call on its own goroutine.
- `fleet` and `conn` hold one function per granted name, sent by the code server when the runtime starts. A name that is not granted, a typo or a probe by a built-in (`await` reads `then`, `JSON.stringify` reads `toJSON`) is `undefined` and sends no call. The code server refuses ungranted names as well.

## Host functions

The runtime offers the agent's own file and shell tools as functions, with exactly the authority those tools have in this execution, never more. A function the execution lacks is `undefined`. Relative paths start at the worktree.

| Function | Result | Runs in |
|---|---|---|
| `read(path)` | The file's text. | The runtime, within its read roots. |
| `glob(pattern, {path})` | Matching paths, for example `glob("**/*.go")`. | The runtime. |
| `grep(pattern, {path, glob, ignoreCase})` | `[{file, line, text}]` for each matching line. `pattern` is a regular expression or its source. | The runtime. |
| `write(path, text)` | `{path, bytes}`. Missing directories are created. | The code server, inside the worktree. |
| `edit(path, old, new, {all})` | `{path, replaced}`. `old` must occur once, or `all: true` replaces every occurrence. | The code server, inside the worktree. |
| `` sh`cmd` `` or `sh(cmd, {cwd, timeoutMs, args})` | `{code, stdout, stderr}`, with `.text()`, `.json()` and `.lines()` over `stdout`. `signal` is set when a signal ended the command, `timedOut: true` when `timeoutMs` passed. | The code server, in the shell sandbox. |

- `glob` and `grep` walk the tree asynchronously without following symlinks and skip `.git` and `node_modules`; they do not read `.gitignore`. An explicit starting path can itself be a symlink within the read roots. A `grep` glob without a slash matches file names at any depth, as ripgrep's; globs match dot files too. An unreadable directory is skipped. `grep` reads no further in a file with a NUL byte in its first 8 KiB. Returned paths are relative to the worktree when they are inside it.
- `` sh`...` `` accepts a literal command. Pass dynamic values as an array of strings in `args` and reference them in the command as quoted positional parameters such as `"$1"`. A non-zero exit does not throw: the script reads `code`.
- `sh` runs `bash -c` (`/bin/sh` without bash) in the worktree, or in `cwd`, with stdin from `/dev/null` and the code server's environment without `FLEET_RUN_TOKEN`, `FLEET_GATEWAY_URL`, `FLEET_CF_ACCESS_FILE` and `FLEET_MCP_*`, plus `FLEET_INPUT_DIR`, `FLEET_OUTPUT_DIR`, `USER` and `LOGNAME` as the harness has them. The approved execution Git settings reach the shell. It has no default timeout. A guardian kills the shell group if the code server loses its lifetime pipe. `poll {reset: true}` and the end of the code server kill running commands, and a reset or dead runtime starts no new one. When `waitid` observes exit before reap, the server kills the process group while the leader still reserves its id. If that observation is unavailable, it manages the leader only.
- `sh` returns captured stdout and stderr to the script. An output pipe that stays open for a second after the command exits is closed. Only what the script returns or prints reaches the reply.
- `write` and `edit` run one at a time, so parallel edits of one file all land. They follow symlinks inside the worktree, as the native `Write` tool does, then walk the path one directory handle at a time with Go's `os.Root`, check the publication path from the worktree again before rename, refuse a component that became a symlink meanwhile, and compare each directory and the file with the worktree's `.git` by file identity. The new contents go to a temporary file renamed over the name: no reader sees a half-written file, a failed write keeps the old contents and the mode, and a hard link keeps its contents. A path outside the worktree, through a symlink out of it, or at or under any `.git` (a nested repository's too, in any case, through a symlink or a concurrent rename) fails with `FleetCallError` `code: "outside-worktree"`. `edit` fails with `not-found` when `old` does not occur and with `not-unique` when it occurs more than once without `all`.
- `sh`, `write` and `edit` are bridged calls: they belong to their job like any other call, and `calls` names them `sh`, `write` and `edit`. `read`, `glob` and `grep` send no call.

### Authority per harness

The host functions mirror what the harness's own tools may do in this execution. An explicit empty Codex tool grant leaves the runtime with only the Fleet operations and connections that the profile grants.

| Harness | `read`, `glob`, `grep` | `write`, `edit` | `sh` |
|---|---|---|---|
| `codex` | Read roots. | Yes. | Sandboxed. Writes: the worktree, the profile's writable roots (with `gitNetwork`, the checkout's Git directories) and the temporary directories. Network only with `gitNetwork`, read-only starts included. With `settings.sandbox: false`, a writable start runs `sh` without a sandbox, as Codex runs. |
| `claude` | With `Read`, `Grep`, `Glob` or `Bash` in `tools`. | `write` with `Write`, `edit` with `Edit`. | With `Bash`, without a sandbox, because Fleet runs Claude's own `Bash` without one (`--permission-mode dontAsk`). |
| `antigravity`, `acp` | Read roots. | Unavailable. | Unavailable. |

#### Trusted install paths

What runs as the executor user outside every agent sandbox must not be writable from one: a sandboxed shell that created a release folder and repointed `current` (or edited the unit) would run its own binary unsandboxed at the next restart or update. One function, `installSetNow` (`go/executor/install_paths.go`), names these paths per host, canonical (symlinks resolved). Every launch surface that can write consumes that list and refuses them; none derives it again or matches a path by its spelling:

| Host | Trusted paths (all under the executor user's home unless noted) |
|---|---|
| owner-mac | `~/releases` (release folders, `current`, `previous`, the updater, payload caches), the releases folder the running binary came from, `~/Library/LaunchAgents` (`com.ufobe.fleet-executor` and `fleet-update` plists), `~/.config/fleet` (`executor.env`, host secret), `<data dir>/update` (`update.json`, `update-state.json`, lock), `<data dir>/shell-guard` (Claude's shell prefix and profile) |
| Linux, WSL | `~/releases`, `~/.config/systemd/user` (units, drop-ins, `fleet-update.path`), `~/.config/fleet`, `<data dir>/update`, `<data dir>/shell-guard` |
| pds18 | The same for `fleet`. The executor's `/opt/fleet-agent/releases` and the updater's `/opt/fleet/update` are root-owned, so `fleet-agent` cannot write them at all. |

| Surface | Denial |
|---|---|
| Code Mode `sh` sandbox and the Claude `sh` profile, macOS | `(deny file-write* (subpath <path>))` after every allow, and a literal deny on each folder above (renaming `~/.config` moves the unit folder away). `EPERM`. |
| Claude native `Bash` | The same profile through `CLAUDE_CODE_SHELL_PREFIX`; the prefix and its profile live in `<data dir>/shell-guard`, so a guarded command cannot rewrite them. On Linux the prefix runs `executor shell-guard`, which on every command reads the set the executor wrote beside the prefix, re-checks it and runs the command under `bwrap --dev-bind / / --ro-bind <path> <path>` over each path (`EROFS`); the root is a device bind, since a plain `--bind` mounts `nodev` and every `/dev/null` redirect fails with `Permission denied`, and no guard rule names `/`, `/dev`, `/proc`, `/sys` or `/tmp`; each folder above a path is bound over itself, so renaming it fails (`EBUSY`). Every Linux guard starts `bwrap` from one fixed path in the system folders (`/usr/bin`, `/bin`, `/usr/local/bin`), which the executor's user cannot write; without a working one the Linux prefix and `sh` refuse the command: no shell runs unguarded. The worker writes the prefix again for a Code Mode run, to bind the spec read-only too; on Linux only the run's MCP server launches leave the guard (below). |
| Claude `Edit` and `Write` | `Edit(//<path>)` and `Edit(//<path>/**)` deny rules, in any case on macOS. |
| Codex | On macOS the permission profile sets each path to `read`, also for full access. On Linux workspace-write already writes only the worktree and its writable roots; the launch is refused when a writable Git root lies in or over an install path, and the sandboxed `sh` binds the paths read-only after its write roots. With `settings.sandbox: false` on Linux the owner chose no sandbox. |
| Antigravity, `acp` | On Linux the worker runs the agent process itself under the same `bwrap --dev-bind / /` plus read-only binds as the Claude shell guard, in front of its own executable, so its terminal sandbox, an unsandboxed command it judges safe (`auto`) and its built-in tools cannot write the paths (`EROFS`); the capability probe launches it the same way. It fails closed: an empty set, a path that became a link or vanished, or no `bwrap` at its fixed path refuses the launch. Antigravity starts through [its own copy of `bwrap`](#antigravitys-own-bwrap) where the host has one. **macOS: not guarded** (a seatbelt profile cannot nest inside Antigravity's own sandbox): a known gap, and the macOS Antigravity terminal sandbox's own write limit is the only protection. |

- The updater is not an agent surface: it runs from its own unit outside every sandbox, so it still installs releases, repoints `current` and writes the state.
- The executor takes the set once at start (one snapshot), creates the missing install folders, and writes it into the worker spec and the Code Mode spec. The detached worker has an empty environment and the code server runs with the harness's `HOME`, so each only takes the set from its spec. `Alias` of the set names a path as written that was reached through a symlink.
- The Linux guard fails closed. A path reached through a symlink (a link is no mount point, a shell could swap it), a folder that is absent and cannot be made, or one that is not there at bind time refuses the launch: the native Bash prefix prints the refusal and exits, `sh` returns it. The check runs at every shell launch (native Bash prefix, Claude `sh`, sandboxed `sh`) and also refuses a path that became a link, or vanished, after the snapshot; the launch never recreates one (only the executor does, at start and when it writes a prefix or spec). Without a working `bwrap` the same holds. A host whose data folder or `~/.config` is a link sets `FLEET_DATA_DIR` to the real folder and drops the link ([deploy README](../../deploy/README.md)). The sandboxed `sh` leaves out a path under its hidden data folder, so its files stay unreadable.
- <a id="antigravitys-own-bwrap"></a>**Antigravity's own `bwrap` (Linux).** Ubuntu's AppArmor denies every capability to what `/usr/bin/bwrap` starts, so Antigravity cannot build its terminal sandbox inside the guard. An administrator can install a copy at `/usr/local/lib/tight/antigravity-bwrap` with an AppArmor profile of its own; on pds18 the `tight` repository owns both (owner, 2026-12-29, an exception for Antigravity). The worker and the capability probe start Antigravity through that copy, with the same binds, only when it is a regular file of root with mode 0750 that the executor's user can read and not replace, and has the same bytes as the system's `bwrap`. Without such a copy, or when an update of `bubblewrap` has made it differ, Antigravity starts through the system's `bwrap` as every other guard does. A copy that is used and does not start refuses the launch. There is no setting.
- An empty set (a `{}` spec or set file, a home that cannot be resolved) guards nothing, so every surface refuses the launch: the worker and Code Mode spec readers and writers, the Claude prefix and settings, Codex, `sh` and the Linux guard.
- Claude's native Edit and Write: the deny rules name each canonical path. A link that a shell makes in the worktree to an install folder does not reach it: Claude Code applies a deny rule when the requested path or the file it resolves to matches, and refuses a write into a symlinked folder ([Claude Code permissions, Symlinks](https://code.claude.com/docs/en/permissions#symlinks)).
- Code Mode `write` and `edit` refuse a path inside an install folder, also when that folder's canonical place lies in the worktree (`trusted-path`); the check compares file identity (`os.SameFile` on each folder on the way), not spelling, so letter case and Unicode forms on macOS cannot name a trusted folder unseen.
- Tests: a sandboxed shell that tries to create a release, repoint `current`, move a release or the folder above it, edit the unit (macOS: the plist) and the env file, and write the update state and `shell-guard` gets `EPERM` (macOS `sandbox-exec`), `EROFS` or `EBUSY` (Linux `bwrap`) on every attempt, checked on its own destination, while the worktree stays writable, and the updater's own writes in the same stand-in tree succeed. Further tests: the worker and Code Mode spec boundary with an empty environment through the production writers and readers, every Linux shell launch including the native prefix (a path that became a link or vanished refuses the command; no `bwrap` refuses), and a symlinked data folder and a symlinked ancestor (canonical list; the Linux guard refuses).

#### Private folders on macOS

A macOS host denies the owner's private folders to every harness launch surface, so a read fails with `EPERM` and macOS shows no TCC dialog for the executor. One list feeds all surfaces (`privateFolders` in `go/executor/private_folders.go`): the executor user's `~/Desktop`, `~/Documents`, `~/Downloads`, `~/Pictures` (Photos libraries included), `~/Music`, `~/Movies`, `~/Library/Photos`, `~/Library/Mobile Documents`, `~/Library/Application Support/AddressBook`, `~/Library/Messages`, and `/Volumes` (network volumes and external disks). Other platforms have no list.

| Harness | Native tools | Code Mode runtime and `sh` |
|---|---|---|
| `claude` | `--settings` permission deny rules `Read(...)` and `Edit(...)` per folder, which cover Grep, Glob and Write: the folder itself and everything in it (`//<path>` and `//<path>/**`), in its own case and in any case (each letter a class such as `[dD]`, since the macOS file system ignores case), at its path and at its `/System/Volumes/Data` firmlink path. Native `Bash` runs through `CLAUDE_CODE_SHELL_PREFIX`, a script that runs the command with `bash -c` under `sandbox-exec -f <profile>` (a profile that allows everything but the folders). On macOS one more line leaves the sandbox, project-browser's launch (below). Besides it, this run's Code Mode server launch runs as it is, because that server starts its own sandboxes: exactly the `mcp stdio` wrapper launch Fleet wrote around it, in the quoting Claude Code uses, with `FLEET_MCP_OWNER_PID` set so that the wrapper connects only to the run's worker (by peer PID; the owner socket lies where shells can write). The direct form (Fleet's executable, `mcp code` and the exact spec path, each word bare, quoted or backslash-escaped) passes too. Any other line, another spec path included, runs in the sandbox. The profile, the `sh` profile and `Edit` rules refuse writes, renames and unlinks on Fleet's executable and the spec and on every folder above each (the release folder, its parents, any link on the way, as written and resolved), and the spec is read-only, so the exception never runs a binary or a server the agent configured. Without Code Mode there is no Code Mode exception. | The runtime profile and the `sh` wrapper each carry the same deny. |
| `codex` | The `codex app-server` thread config (the enforcing surface for runs) carries `sandbox_mode`, `default_permissions="fleet-private"` and that profile. The profile restates what the mode grants (read of everything, write of the working directory, the writable roots and the temporary directories for workspace-write, write of everything for full access, network only when `gitNetwork` or full access) and sets each private folder to `none`. The legacy `sandbox` and `sandboxPolicy` selectors are not sent, since they outrank the profile. | The runtime profile and the `sh` seatbelt profile end with the deny, so no later allow reopens a folder. |
| `antigravity`, `acp` | Fleet denies the ACP client file and terminal operations it serves. The agent's own built-in tools run in its process, which Fleet does not wrap (Code Mode would nest), and get no folder deny: a known gap. | Unavailable. |

- **project-browser's launch (macOS).** Claude applies the prefix to stdio MCP servers too, and Chromium's own sandbox cannot start inside `sandbox-exec`. So the prefix matches one more line exactly: the `mcp stdio` launch Fleet wrote for this run, in the quoting Claude Code uses. Outside the sandbox it must take nothing a run can write:
  - The script runs Fleet's own words, never the caller's, through `env -i`. `PATH` keeps only folders in the trusted install paths, then `/usr/bin:/bin`.
  - `HOME`, `TMPDIR`, the working folder and the wrapper's private `bin-` and `mcp-home-` folders are under `<data dir>/shell-guard`, which no shell or Edit tool can write. Each launch removes them.
  - The MCP owner socket lies in a temporary folder that shells can write, so the wrapper and every process under it that trusts an answer connect only to the run's worker, by peer PID; the Node adapter asks for its production-generation check through the Go binary.
  - The exception exists only when Fleet's executable, Node, the Playwright module and Chromium are all in the trusted install paths, both as written and as resolved. Otherwise, or when the prefix cannot be written, the run does not start (`browser-prefix-unbound`). Readiness binds its prefix with the same function.
  - The browser keeps its [origin fence](../contracts/managed-browser.md). Its pictures go to `<data dir>/shell-guard/captures/<execution>`, which the run reads and `artifact_save` takes but no run can write; run cleanup removes it.
- **MCP servers (Linux).** Claude applies the prefix to stdio MCP servers too, and inside `bwrap` Ubuntu's AppArmor refuses Chromium the user namespace of its own sandbox. The prefix therefore runs outside the guard exactly the `mcp stdio` launches Fleet wrote for this run, compared as whole commands, with `FLEET_MCP_OWNER_PID` set. Every other command stays guarded. Unlike the macOS browser launch, these keep the run's environment and working folder, so a server can load what the run may write outside the install paths.
- A profile refuses each folder with `(deny file-read* file-write* (subpath ...))` as its last rules. Under `(deny default)` a `(deny file* ...)` rule leaves an earlier `(allow file-read*)` in force, so the operations are named.
- Each launch surface has exactly one `sandbox-exec`: the harness process is never wrapped, so the runtime and `sh` profiles never nest in another one.
- A home path in a Claude rule escapes every gitignore metacharacter: `\ [ ] * ? ! #`, and a leading or trailing space.
- Known limits of Claude's rules: they are text rules over the path Claude resolves, so a link into a folder from elsewhere or another alias of it (an iCloud or `CloudStorage` path, a mounted copy) is not covered, and Grep or Glob from a parent such as `~` relies on Claude filtering denied results. Character classes rely on Claude's gitignore matcher; the own-case rules hold either way. Bash and `sh` are refused by the OS sandbox, which compares the resolved path.
- Tests cover the generated Claude rules, the shell prefix routing (only the exact spec and browser launch unwrapped) and, on macOS against a stand-in home, EPERM from each OS surface and an executable and spec that no wrapped command can rewrite, move or replace. The Codex test runs the installed Codex's seatbelt (`codex sandbox`) with the same config keys; the `codex app-server` thread config on `thread/start`, `thread/resume` and `thread/fork` needs an authenticated model turn and is left to the live check.
- Not verified here: the Claude shell prefix, the Codex app-server thread config and Antigravity on a macOS owner host. Evidence to collect there: an owner-mac run that reads `~/Documents` gets `EPERM`, and `log show --predicate 'subsystem == "com.apple.TCC"'` lists no prompt for the executor.

A read-only start (`readOnly`, [conversations](fleet-conversations.md)) narrows the grants: Codex gets only the read functions and sandboxed `sh` with no writes or network. Claude keeps `read`, `glob` and `grep` within its read roots. Antigravity and other ACP agents use the same read functions in both modes, consistent with Fleet's denial of ACP client file and terminal operations. Antigravity may request one-time permission for the execution's injected Code Mode MCP tools during its active turn.

The shell sandbox reads files as Codex's sandbox does and reaches no host Unix socket:

- macOS: `sandbox-exec` with a deny-default profile, as Codex's seatbelt policy. It allows processes, file reads, writes under the write roots and to `/dev/null`, `/dev/zero`, `/dev/tty*` and `/dev/fd/*`, signals inside the same sandbox, and only the Mach services ordinary commands need: user and group lookup, notifications, logging, `sysmond`, `dirhelper` and `securityd`. No other service is reachable, so no launchd job (`launchctl submit`) or app runs outside the sandbox for a command. The executor's data directory (run files, MCP sockets) is unreadable, except the read and write roots, a harness `HOME` inside it and the worktree's Git directories. The executor finds those when it prepares the launch, from the checkout it made; what `.git` files say later grants nothing, since the sandboxed commands can rewrite them. With network it adds IP traffic, the DNS socket (`/private/var/run/mDNSResponder`) and the DNS, network configuration and certificate services; no other Unix socket.
- Linux: `bwrap --ro-bind / /` with its own `/dev` and `/proc`; empty tmpfs over `/run`, `/var/run`, `XDG_RUNTIME_DIR` and the executor's data directory; a seccomp filter blocks Unix socket creation across all paths and blocks io_uring; the read roots, the worktree's Git directories and the write roots bound back from paths pinned at preparation; the private harness home stays readable; `--unshare-pid --unshare-ipc --die-with-parent --new-session`; and `--unshare-net` without network. With network, a resolver file under `/run` is bound back read-only.
- A write root's `.git` stays read-only unless another write root lies inside it, as in Codex. On macOS the rule matches `.git` in any case, since the file system ignores case.
- The temporary directories are `TMPDIR` and, on macOS, `/private/tmp`. On Linux `/tmp` is a private directory of the code server created under the execution's inherited `TMPDIR`, and shell commands see `TMPDIR=/tmp`. The directory is shared by the execution's commands and removed with the code server. A read-only start gets an empty read-only `/tmp`.

## Authority

Code mode adds no authority. The code server bridges only the tools that the execution already has.

- The runtime runs with Node's permission model: `node --permission`. It reads the worktree and the execution input directory. It writes nothing, starts no child process, and loads no native addon or worker. `write`, `edit` and `sh` are bridged to the code server, which checks each one against the execution's grant ([host functions](#host-functions)).
- A Claude profile whose `tools` list has none of `Read`, `Grep`, `Glob` or `Bash` gets no file reads in the runtime, and the `code` tool description says so.
- The runtime environment has no run token, gateway URL or Access file. The code server keeps them, as the connection servers do ([per-run tokens](fleet-connections.md#4-per-run-tokens)). `sh` commands get the code server's environment without them, and the sandboxed shell cannot read the run files in the executor's data directory.
- The runtime has no network. Bridged calls go through the code server, so the runtime needs none, and a harness without network (Codex without `gitNetwork`) gets none through code. Node 22's permission model has no network rule, so the runtime runs inside an OS sandbox. Its stdin and its protocol pipe (fd 3) to the code server still work.
  - macOS: `sandbox-exec` with `(deny network*)`, which also refuses Unix sockets, plus `(deny file-write*)` except `/dev/null`, `(deny signal)` except to itself, `(deny process-exec)` except Node itself and `(deny process-fork)`. File contents are readable only in the read roots, the system's and Homebrew's libraries and the Node binary itself, for every module of Node. The executor resolves the read roots once, at launch; every runtime of the execution uses those folders. A runtime without read roots starts in `/`, not in the worktree, where Node's `getcwd` would be refused at start. Mach services stay reachable.
  - Linux: `bwrap --unshare-net --unshare-ipc --unshare-pid`. The sandbox sees only the system directories, the Node binary itself and the read roots, all read-only, with its own `/tmp`, `/proc` and `/dev`. A Node installed under the home directory therefore exposes no other file of it. Host Unix sockets outside the read roots are unreachable; a socket file inside a read root stays reachable, as it is for the harness's own tools there. Other processes are invisible to signals.
- The OS sandbox, not only Node's permission model, refuses reads outside the read roots, writes and signals: Node documents its model as a seat belt against mistakes, not a boundary against hostile code.
- File reads follow a symlink inside the read roots when its target is inside a read root too. That adds no authority: the same files are readable through the harness's own read tools, and the run file is readable by the same OS user anyway ([threat model](fleet-connections.md#4-per-run-tokens)).
- The host needs a Node with `--permission` (22.13 or later in 22, 23.5 or later in 23, any later major) and a sandbox that starts. The executor runs the sandbox to check it, with a 30 s bound. It keeps a ready result while its files exist and a failure for one minute; after that a launch starts a new probe in the background and still gets the old failure, so a host made ready later works from the next launch, without an executor restart. Without them, the launch fails with `code-mode-unready: <reason>`, for example on Linux without user namespaces. Hosts without such a sandbox, such as Windows, cannot use code mode.
- Not built: Node on PDS18, which has none today; `bwrap --unshare-net` works there for the `fleet-agent` user.
- Not built: code mode readiness as a host capability for placement. Today a host that is not ready fails the launch with `code-mode-unready` instead of being skipped.

## Unknown outcomes

Bridge calls follow the existing rule: an uncertain effect stays unknown and is never repeated automatically.

- A Fleet mutation without an answer rejects with `FleetCallError` with `outcome: "unknown"`, `code: "pending"` and `output: {status: "pending", requestKey, instruction}`. With a receipt key, use `fleet.agent_tool_result({requestKey})` within the same command and execution, including in another Code Mode job in that turn. A settled refusal reports `outcome: "error"`. After the turn ends, follow [native outcome recovery](fleet-pm-agent.md#non-functional-requirements) and read the affected resource's state. The bridge never retries the mutation.
- `telemetry_trace` and `telemetry_findings` use the same pending receipt shape and identify the operation as a telemetry read in `output.instruction`.
- A bridged call started before the code returns is part of its job, awaited or not: the final reply waits for it and lists its outcome in `calls`. So is a call chained off one of them (`fleet.a().then(fleet.b)`): a call counts as in flight until the runtime has run the callbacks of its reply.
- A bridged call made after the code returned and its calls ended (a timer) is refused with `code: "job-ended"` and never sent: its effect would reach no reply.
- Arguments that do not serialize (a `BigInt`, a cycle) reject with `code: "bad-arguments"`.
- A connection call with outcome `unknown` rejects with `FleetCallError` with `outcome: "unknown"`.
- A journal failure on a Fleet call rejects with `outcome: "unknown"` and `code: "journal-error"`: the request may already be journaled and sent. A stored reply that does not decode is such a failure.
- An unawaited rejection or a throw inside a timer is not fatal: the runtime, its other jobs and `state` survive. The text goes into the output of the job that made the failed call while that job runs, and is dropped after; the call's outcome is always in `calls`.
- The runtime's own code is one closure: user code sees only `fleet`, `conn`, `state`, `print`, `require`, `FleetCallError` and the granted host functions, so ordinary code cannot reuse call ids by mistake. All jobs of one runtime are one agent's code in one trust domain: code that writes to the protocol pipe (fd 3) or stdin can disturb only its own jobs, never another execution or the bridged calls' authority. A protocol line that no longer decodes is reported in every running job's output.
- The runtime talks to the code server over its own pipe (fd 3). A raw write to fd 1 cannot corrupt that protocol; it is dropped, not added to a job's output.
- A reply from a call that started a runtime carries `newRuntime: true`: its `state` is empty. That is the first call of each code server, so a resumed session in a new execution sees that earlier `state` is gone, and the first call after a crash or reset.
- When the runtime process dies, every running job ends with `runtime-exited`, with `stderrTail`, the last 4 KiB of the runtime's stderr (for example a sandbox that cannot start), and `state` is lost. A job with bridged calls still in flight ends when they do, with their outcomes in `calls`, so no effect goes unreported. The next `code` call starts a new runtime.
- When the harness closes the code server, the runtime stops, every job ends at once, and calls still in flight end with the process. A journal write is one SQLite transaction, so it is recorded or not, and the agent sees no reply, as for any lost reply.

## Observability

- Each `code` and `poll` call is a harness tool call. It appears in the transcript blocks and tool metrics like any MCP tool ([harness blocks](../../go/executor/harness_blocks.go)).
- Each bridged Fleet call is a journal request, and each connection call is a gateway `CallLine` and a `tool_run` row, the same as a direct call.
- The `code` and `poll` replies carry `calls: [{tool, ms, outcome}]` for the job's bridged calls when one of them did not end `ok` or the job failed. A connection call shows as `<connection>.<tool>`.
- The launch's observed harness record carries `codeMode` and `codeTools`. With `only`, its MCP list has no removed server: Codex's `fleetMcpTools` is empty.
- Not built: one span per `code` call with child spans per bridged call.

## Coordination through code

A coordinator is an ordinary role ([orchestration](../orchestration.md)): a profile with `codeMode`, Fleet tools and instructions. No new entity or agent type exists for it. For multi-agent Swarm runs across homogeneous or mixed harnesses, [Fleet Swarm](fleet-swarm.md) pairs this `codeMode` orchestration loop with configurable decomposition strategies, durable board channels, and visual Swarm reporting.

Example (invented) of one `code` call by a coordinator:

```js
const tries = await Promise.all([1, 2, 3].map(i =>
  fleet.session_start({ requestId: `speed-${i}`, role: "worker",
    text: `Try speed-up approach ${i}; report the benchmark number.` })))
state.tries = tries
return tries
```

A later call reads each child with `fleet.execution_status({sessionId})`, compares the numbers and returns only the best one. The completion wake still queues each finished child's turn as the coordinator's next message ([test results](../test-results-T1-T16.md)).

Not built: a large prompt or conversation history as a runtime variable (RLM style). Large inputs reach the runtime today as files in the input directory or as artifacts.

## Measurement

The Lab compares variants on the same examples ([Lab](fleet-lab.md)):

1. One profile per harness without `codeMode`, with `add`, and with `only`.
2. Examples that chain several tool calls: a connection search with filtering, and a coordinator task with several workers.
3. Compared per run: input and cached tokens, cost, turn count, wall time and evaluator score.

Not built: the Lab examples and variants for this comparison.

Each harness (`codex`, `claude`, `antigravity`, `acp`) is qualified separately — a Claude result does not qualify Codex or Antigravity. Cross-harness Swarm strategies ([Fleet Swarm](fleet-swarm.md#5-synergy-with-universal-code-mode-and-lab-evaluation)) likewise qualify `codeMode` alongside coordinator algorithms and harness pairings on quality, latency, token/cost efficiency and progress observability.

## Verification

Run from `go/`:

```sh
go test ./executor -run CodeMode
```

The tests start a real code server with a real Node runtime, a fake gateway and an empty journal. They check the reply parts and the last expression as the result; `sh` in the worktree, refused writes outside its write roots and no network without `gitNetwork`; `write` and `edit` inside and outside the worktree; no `sh`, `write` or `edit` for a Claude profile without `Bash`, `Write` or `Edit`; the hidden native tools for `only`; persistent `state`, parallel bridged calls, ungranted calls, detach and `poll`, a tool error as `FleetCallError`, reads inside a read root and refused reads outside it, blocked writes, commands, signals to another process and network (`fetch` and the internal `_http_client` reach no server), a timer throw that keeps `state`, a 70 MB value, `poll` reset of a spinning job, a result returned once, probes that send no call, a restarted runtime, a journal error as `unknown`, and the launch servers for `add` and `only`. The runtime tests skip when the host has no such Node or no sandbox that starts. CI's go-test job installs `bubblewrap`, lifts Ubuntu 24.04's user-namespace restriction and sets `FLEET_REQUIRE_CODE_MODE`, so there a missing sandbox fails the tests instead of skipping them.

## Root-owned install paths

The [sandbox deny on the trusted install paths](#trusted-install-paths) keeps the agent's sandboxed tools from rewriting the executor's release, unit and env file, but only while the sandbox holds. This section moves that protection to the OS: the agent user cannot write the install at all. Status: design approved (option: dedicated `fleet-agent` user on every host); only the PDS18 release root and the Linux system unit file exist.

### Rule

- The executor runs as an unprivileged service user (`fleet-agent` on every host). Everything that decides what the executor runs is owned by `root` and not writable by that user: the release root, its `current` and `previous` links, the unit (or plist) and the env file the unit reads.
- The service user keeps only its own state: data directory, host secret, worktrees and `~/.config/fleet` secrets. These are its credentials and scratch, not code it executes.
- The updater that installs a release runs as `root` (a system unit, a LaunchDaemon). It verifies checksum and provenance itself and takes nothing executable from the service user's directories. The executor's `update.json` and target hint are data: root reads the version it names and fetches the asset itself ([self-update](fleet-self-update.md#31-layout), PDS18 `/opt/fleet/update`).
- The service user may ask for an update (it already does, by polling and writing the target) but cannot choose bytes, paths or the unit.

### Layout per host

| | `pds18-native` | `windows` (WSL distro) | `owner-mac` |
|---|---|---|---|
| Service user | `fleet-agent` (exists) | new `fleet-agent` in the distro, not the owner login | new standard user `fleet-agent` |
| Release root, `current`, `previous` | `/opt/fleet-agent/releases`, `root:root` 0755 (built) | `/opt/fleet-agent/releases`, `root:root` | `/usr/local/fleet/releases`, `root:wheel` |
| Unit | system unit `/etc/systemd/system/fleet-executor.service` with `User=fleet-agent`, plus the PDS18 drop-in folded in; the user unit is removed | same system unit (WSL needs `systemd=true`) | LaunchDaemon `/Library/LaunchDaemons/com.ufobe.fleet-executor.plist` with `UserName=fleet-agent` |
| Env file | `/etc/fleet/executor.env`, `root:fleet-agent` 0640 (read by the unit as root, `EnvironmentFile=`) | same | `/usr/local/etc/fleet/executor.env`, `root:fleet-agent` 0640, read by root before `exec` as the user |
| Updater | root `fleet-update` unit and timer (built for PDS18) | same root unit and timer in the distro | LaunchDaemon `com.ufobe.fleet-update`, root |
| Host secret, data dir | stay under the user's home | same | same |

- A user unit cannot be the protected unit: the user manager reads `~/.config/systemd/user` before `/etc/systemd/user`, and the user owns that tree, so it could shadow the unit or add a drop-in. A system unit with `User=` has no such path. The same holds for a LaunchAgent in the user's `Library`, hence a LaunchDaemon.
- Worker scopes stay as built: the executor starts them with `systemd-run --user` in the service user's own manager (linger on), under `fleetwork.slice` ([worker scope](../../go/executor/worker_scope.go)). `fleetwork.slice` and its limits move to `/etc/systemd/user/` (root-owned). A user could still shadow the slice file; that changes resource limits, not what runs, and is left open.
- The agent user must not hold `sudo`, membership of `docker`, or write access to the root-owned trees through a group. The owner's own login (`alexk` in WSL, the owner on the Mac) is not the service user, so owner sessions keep their rights.

### Updater without a privileged agent path

1. Root `fleet-update` runs from `/opt/fleet/update/fleet-update`, copied from a verified root-owned stage ([self-update](fleet-self-update.md#33-restarts)).
2. It reads the target from the coordinator over the host secret, downloads, verifies, selftests, unpacks into the root-owned releases root, moves `current`, and restarts with `systemctl restart fleet-executor` (system manager) or `launchctl kickstart -k system/com.ufobe.fleet-executor`.
3. The drain handshake with the executor uses its existing local listener; the service user's answer can delay an activation but not change what is installed. Health, rollback and refusal states are unchanged.
4. Static units and the env file change only by an owner-run, root-run install step from a release's `deploy/` ([README](../../deploy/README.md)); the updater never rewrites them.

### Migration, one host at a time

Order: `pds18-native` (release root already root-owned), then `windows`, then `owner-mac`. Each step is owner-approved after this design.

1. Create `fleet-agent` if missing; move the data dir and host secret to its home (hosts that run as the owner login today need `chown` and a project-root change, since the env's project roots and native accounts are named for that user).
2. Install the root release root, system unit or LaunchDaemon, root `fleet-update` and env file. Stop the old executor first (it holds `executor.lock`). Link `previous` to the old release.
3. Start the new unit; check the host reports `version` and `update.state: ok`.
4. Remove the old user unit or LaunchAgent, user `fleet-update` timer and the user-owned release root.

### Acceptance check, per host

Run as the service user with no sandbox (`sudo -u fleet-agent -H sh -c '…'` or `su`), each must fail `EACCES`/`EPERM`:

- create a directory in the release root, replace a file in a release, `ln -sfn x <root>/current`;
- write or replace the unit file, add a drop-in, `systemctl --user` shadow unit named `fleet-executor.service` (the system unit still wins and runs; the shadow is inert);
- write or replace the env file.

Then: the root updater installs a newer release, the executor restarts on it and reports `running` = that version with `pollOk: true`, and the service user's own data files are untouched.

### Rollback

- Release rollback is unchanged: `previous` link, or `deploy/install-release.sh --rollback` run as root.
- Layout rollback, per host: stop the system unit, `chown -R` the data dir back if it moved, restore the saved user unit or LaunchAgent and the user release root from the migration backup, `daemon-reload`, start. The migration keeps the old user unit and release root until step 4 and records their paths.

### Open for the owner

- WSL and Mac executors may run as the owner's login today. A dedicated `fleet-agent` user changes the project-root paths and the macOS private-folder deny keys on that user's home. If the owner prefers to keep the Mac executor under the owner login, root-owning the install still works but the agent can then act as the owner, so the protection is weaker; say so before choosing.
- A LaunchDaemon has no GUI session. Anything the Mac executor does that needs a GUI login session (a managed browser, keychain items) must be checked on the new user before cutover.
- Not built: the generic root `executor` mode of `fleet-update`, the system unit and daemon files under `deploy/`, and the per-host migration scripts. They follow approval.
