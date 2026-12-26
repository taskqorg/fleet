# mcpserve

## Overview

The one MCP tools server over Fleet operations ([Fleet standard](../../docs/designs/fleet-standard.md) S8). The coordinator's `/api/tools`, `/api/project-tools` and `/api/hosts/agent-tools` serve through `Server`; the executor's stdio servers (delegation, design rules, project forge, connection, code) through `Stdio`.

## Interfaces and boundaries

- `Server{Name, Tools, AgentBound, Call}.Handle(body)`: answers one JSON-RPC request. `initialize` names the server; `tools/list` publishes `Tools`, each with the `description` and `inputSchema` of its `contract.Operations` entry (the host-agent request schema when `AgentBound` is set and the contract declares one); `tools/call` hands the name and arguments to `Call` and wraps its reply as one JSON text content. Any other method returns `ErrUnknownMethod`.
- `Stdio{Name, Version, Instructions, Tools, Call, Concurrent, Closed}.Serve(in, out)`: a newline JSON-RPC stream with the caller's own tools. A line that is not JSON answers -32700 (id null), a request without an id is a notification, `ping` answers `{}`, a `Call` error answers -32602 with its message, any other method -32601. With `Concurrent`, `tools/call` requests run side by side and the end of input waits for them; `Closed` runs first.
- `Initialize(requested, name, version, instructions)`: the one initialize result; the protocol version is the client's requested one when it is in `Versions`, else `ProtocolVersion`.
- `Parse(body)`: the JSON-RPC request, for a caller that binds a call before handling it.
- `List(names, agentBound)`, `Result(id, out)`: the `tools/list` entries and the `tools/call` result, for a caller that answers outside `Handle`.

## Invariants

- For `Server`, tool descriptions and input schemas come from `contracts/ops-*.schema.json`. The shared `List` function appends the accepted view values to `db_explain` using the operation metadata. A server chooses which operations it publishes and accepts, never how they are described.
- `Call` decides which names it accepts and returns its own error; `Handle` adds no authorization of its own.

## Side Effects

- None; `Call` runs the operation.

## Verification

```sh
go build ./mcpserve
```
