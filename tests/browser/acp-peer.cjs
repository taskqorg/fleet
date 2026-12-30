// Offline ACP peer. The worker supplies the real MCP command in session/new.
const { spawn } = require('node:child_process')
const { once } = require('node:events')
const { createInterface } = require('node:readline/promises')
const [origin, marker, candidate, phase] = process.argv.slice(2)

async function run() {
  let binding
  for await (const line of createInterface({ input: process.stdin })) {
    const { id, method, params } = JSON.parse(line)
    let result
    if (method === 'initialize') {
      result = { protocolVersion: 1, agentCapabilities: {} }
    } else if (method === 'session/new') {
      const [server] = params.mcpServers
      if (params.mcpServers.length !== 1 || server?.name !== 'project-browser' ||
          server.command !== candidate || server.args[0] !== 'mcp' || server.args[1] !== 'stdio') {
        throw Error('expected the worker-bound managed browser')
      }
      binding = server
      result = { sessionId: 'offline-acp-fixture', models: { availableModels: [{ modelId: 'offline-fixture' }] } }
    } else if (method === 'session/set_model' && params.modelId === 'offline-fixture') {
      result = {}
    } else if (method === 'session/prompt') {
      const env = { ...process.env, ...Object.fromEntries(binding.env.map(({ name, value }) => [name, value])) }
      const client = spawn(binding.command, binding.args, { env, stdio: ['pipe', 'pipe', 'ignore'] })
      const closed = once(client, 'exit')
      const responses = createInterface({ input: client.stdout })[Symbol.asyncIterator]()
      const send = (id, name, args = {}) => client.stdin.write(JSON.stringify({
        jsonrpc: '2.0', id, method: 'tools/call', params: { name, arguments: args }
      }) + '\n')
      const read = async (id, expected) => {
        const { value, done } = await responses.next()
        const reply = done ? {} : JSON.parse(value)
        if (reply.id !== id || reply.error || reply.result?.isError ||
            !JSON.stringify(reply.result ?? '').includes(expected)) throw Error('MCP result missing')
      }
      try {
        send(1, 'navigate', { url: origin + '/fixture' })
        if (phase === 'live') {
          await read(1, origin + '/fixture')
          send(2, 'read')
          await read(2, marker)
        }
        const stop = await fetch(origin + '/disconnect', { method: 'POST' })
        if (!stop.ok) throw Error('disconnect synchronization failed')
      } finally {
        if (!client.kill('SIGKILL')) throw Error('MCP peer was already dead')
        const [, signal] = await closed
        if (signal !== 'SIGKILL') throw Error('MCP loss not observed')
      }
      const finish = await fetch(origin + '/finish', { method: 'POST' })
      if (!finish.ok) throw Error('cleanup observation failed')
      result = { stopReason: 'end_turn' }
    } else {
      throw Error('unexpected ACP request')
    }
    process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id, result }) + '\n')
  }
}

run().catch(() => { console.error('offline ACP peer failed'); process.exit(1) })
