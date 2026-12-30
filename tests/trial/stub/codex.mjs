#!/usr/bin/env node
// Stands in for `codex app-server`: it speaks the frames of go/executor's codex adapter and has no model. Each turn is
// played by the smoke: the turn's input and folders go to the smoke over the port in the file beside this one; the smoke
// may have it call the run's tools, and completes it with a reply. It outlives the
// executor, not the smoke: a lost connection ends it.
import {spawn} from 'node:child_process';
import {readFileSync} from 'node:fs';
import {connect} from 'node:net';
import {dirname, join} from 'node:path';
import {createInterface} from 'node:readline';

if (process.argv[2] !== 'app-server') { console.log(process.argv[2] === '--version' ? 'codex-cli 999.0.0' : '[]'); process.exit(0); }
const say = o => process.stdout.write(JSON.stringify({jsonrpc: '2.0', ...o}) + '\n');
let thread, turns = 0;
createInterface({input: process.stdin}).on('line', line => {
  const {id, method, params} = JSON.parse(line);
  if (method === 'initialize') say({id, result: {userAgent: 'stub'}});
  else if (/^thread\/(start|resume|fork)$/.test(method)) say({id, result: {thread: {id: thread = params.threadId ?? crypto.randomUUID()}}});
  else if (method === 'turn/start') {
    const turn = 'turn-' + ++turns;
    say({id, result: {turn: {id: turn}}});
    let played = false;
    const smoke = connect(Number(readFileSync(join(dirname(process.argv[1]), 'port'), 'utf8')), '127.0.0.1');
    const tell = o => smoke.write(JSON.stringify(o) + '\n');
    tell({text: params.input.map(i => i.text ?? '').join('\n'), cwd: process.cwd(), output: process.env.FLEET_OUTPUT_DIR, pid: process.pid});
    smoke.on('error', () => {}).on('close', () => { if (!played) process.exit(1); });
    createInterface({input: smoke}).on('error', () => {}).on('line', async line => {
      const {call, reply} = JSON.parse(line);
      if (call) return tell(await tool(...call).then(result => ({result}), e => ({error: String(e)})));
      played = true;
      if (params.input.some(i => i.text?.includes('smoke:file'))) {
        // The two shapes are from retained Codex observations. The counts are fixture inputs for the receipt path.
        const request = (last, total) => say({method: 'thread/tokenUsage/updated', params: {threadId: thread, turnId: turn, tokenUsage: {last, total}}});
        const first = {inputTokens: 34430, outputTokens: 194, totalTokens: 34624, cachedInputTokens: 10752, cacheWriteInputTokens: 0, reasoningOutputTokens: 0};
        request(first, first);
        request({inputTokens: 42629, outputTokens: 67, totalTokens: 42696, cachedInputTokens: 34427, cacheWriteInputTokens: 0, reasoningOutputTokens: 0},
          {inputTokens: 77059, outputTokens: 261, totalTokens: 77320, cachedInputTokens: 45179, cacheWriteInputTokens: 0, reasoningOutputTokens: 0});
      }
      say({method: 'item/completed', params: {threadId: thread, turnId: turn, item: {type: 'agentMessage', id: turn + '-reply', text: reply}}});
      say({method: 'turn/completed', params: {threadId: thread, turn: {id: turn, status: 'completed', durationMs: 1}}});
      smoke.end();
    });
  } else if (id !== undefined && method) say({id, result: {}});
});

// One call of a tool the run was given, through the MCP server command in this process's arguments.
async function tool(server, name, args) {
  // The disposable WAIT drill drives the existing native owner from this
  // harness process. These are fixture controls, not MCP tools.
  if (server === 'wait-fixture' && process.env.FLEET_HEAVY_CONTROL && process.env.FLEET_HEAVY_EXECUTOR) {
    const command = process.env.FLEET_HEAVY_EXECUTOR;
    const done = new Promise((resolve, reject) => {
      const child = spawn(command, ['heavy-local', ...args.argv], {stdio: ['ignore', 'pipe', 'pipe']});
      let stdout = '', stderr = '';
      child.stdout.on('data', chunk => { stdout += chunk; });
      child.stderr.on('data', chunk => { stderr += chunk; });
      child.on('error', reject);
      child.on('exit', (code, signal) => resolve({pid: child.pid, code, signal, stdout, stderr}));
      if (name === 'launch') child.on('spawn', () => resolve({pid: child.pid}));
    });
    return done;
  }
  const config = key => JSON.parse(process.argv.find(a => a.startsWith(`mcp_servers.${server}.${key}=`)).split(/=(.*)/s)[1]);
  const p = spawn(config('command'), config('args'), {stdio: ['pipe', 'pipe', 'inherit']}), lines = createInterface({input: p.stdout})[Symbol.asyncIterator]();
  const rpc = async (id, method, params) => {
    p.stdin.write(JSON.stringify({jsonrpc: '2.0', id, method, params}) + '\n');
    for (;;) { const {value, done} = await lines.next(); if (done) throw Error(`${server} ended before it answered ${method}`); const m = JSON.parse(value); if (m.id === id) return m; }
  };
  try {
    await rpc(1, 'initialize', {protocolVersion: '2025-06-18', capabilities: {}, clientInfo: {name: 'smoke', version: '1'}});
    p.stdin.write('{"jsonrpc":"2.0","method":"notifications/initialized"}\n');
    await rpc(2, 'tools/list', {});
    const {result, error} = await rpc(3, 'tools/call', {name, arguments: args});
    if (error || result.isError) throw Error(`${name}: ${JSON.stringify(error ?? result.content)}`);
    return JSON.parse(result.content[0].text);
  } finally { p.stdin.end(); }
}
