// The private network unit's socket for a live zoom, shared by the adapter (loaded with --import) and the unit's
// worker (concatenated): so it takes built-ins through process.getBuiltinModule and sets globals.
// Byte streams multiplexed over that one socket. Frame: stream id (u32), kind (u8: 0 open, 1 data, 2 end), length (u32), bytes. The adapter opens odd ids
// (DevTools), the worker even ones (the granted origin); accept() connects the other end of a stream the peer opened.
// ponytail: no backpressure; the unit's MemoryMax bounds it and a zoom check moves one page's assets.
function unitLink(input, output, rest, accept, firstId) {
  const streams = new Map();
  let buffered = Buffer.alloc(0), next = firstId;
  const send = (id, kind, data = Buffer.alloc(0)) => {
    if (output.destroyed || output.writableEnded) return;
    const head = Buffer.alloc(9);
    head.writeUInt32BE(id, 0);
    head[4] = kind;
    head.writeUInt32BE(data.length, 5);
    output.write(Buffer.concat([head, data]));
  };
  const bind = (id, socket) => {
    streams.set(id, socket);
    socket.on('data', data => send(id, 1, data));
    socket.on('error', () => {});
    socket.on('close', () => { if (streams.delete(id)) send(id, 2); });
  };
  const receive = chunk => {
    buffered = Buffer.concat([buffered, chunk]);
    while (buffered.length >= 9 && buffered.length >= 9 + buffered.readUInt32BE(5)) {
      const id = buffered.readUInt32BE(0), kind = buffered[4], data = buffered.subarray(9, 9 + buffered.readUInt32BE(5));
      buffered = buffered.subarray(9 + data.length);
      if (kind === 0) bind(id, accept());
      else if (kind === 1) streams.get(id)?.write(data);
      else {
        const socket = streams.get(id);
        streams.delete(id);
        socket?.end();
      }
    }
  };
  input.on('data', receive);
  receive(rest);
  input.resume();
  return {
    open(socket, first) {
      const id = next;
      next += 2;
      send(id, 0);
      if (first?.length) send(id, 1, first);
      bind(id, socket);
    },
    destroy() {
      for (const socket of streams.values()) socket.destroy();
      streams.clear();
    },
  };
}
// The one line that precedes the frames, and what arrived after it.
function unitLine(input) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    const done = () => { input.off('data', read); input.off('end', ended); input.off('error', ended); input.off('close', ended); };
    const read = chunk => {
      const end = chunk.indexOf(10);
      if (end < 0) { chunks.push(chunk); return; }
      done();
      input.pause();
      chunks.push(chunk.subarray(0, end));
      resolve([Buffer.concat(chunks).toString(), chunk.subarray(end + 1)]);
    };
    const ended = () => { done(); reject(Error('no-line')); };
    input.on('data', read);
    input.on('end', ended);
    input.on('error', ended);
    input.on('close', ended);
  });
}
// The adapter's side. It relays two things over the unit's socket: its own DevTools connection, and bytes to the one
// granted origin. own() receives the link before any wait, so a closing adapter can cut it at once.
async function openZoomUnit(connect, origin, percent, bounded, own) {
  const net = process.getBuiltinModule('node:net'), fs = process.getBuiltinModule('node:fs');
  const target = new URL(origin);
  // A listener on the host's loopback that the unit must not reach.
  let reached = 0;
  const probe = net.createServer(socket => { reached++; socket.destroy(); });
  await new Promise(resolve => probe.listen(0, '127.0.0.1', resolve));
  let socket, link, server, closed = false;
  const close = () => { closed = true; server?.close(); link?.destroy(); socket?.destroy(); };
  own({close});
  const refuse = cause => { close(); throw Error(cause); };
  try {
    socket = await connect();
    socket.on('error', () => {});
    if (closed) refuse('zoom unit closed before launch');
    socket.write(JSON.stringify({live:{origin:target.origin, percent}, probePort:probe.address().port}) + '\n');
    let reply, rest;
    try {
      let line;
      [line, rest] = await bounded(unitLine(socket));
      reply = JSON.parse(line);
    } catch { refuse('zoom unit unreachable or silent'); }
    if (reply.error) refuse(['network-not-private','host-loopback-reachable','chrome-not-started'].includes(reply.error)
      ? 'zoom unit: ' + reply.error : 'zoom unit failed');
    if (reached || !reply.netns || reply.netns === fs.readlinkSync('/proc/self/ns/net')) refuse('zoom unit not isolated');
    const port = Number(target.port || (target.protocol === 'https:' ? 443 : 80));
    link = unitLink(socket, socket, rest, () => net.connect({host:target.hostname.replace(/^\[|\]$/g, ''), port}), 1);
    server = net.createServer(client => link.open(client));
    socket.once('close', close);
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve));
    return [String(server.address().port), reply.devtools];
  } finally { probe.close(); }
}
Object.assign(globalThis, {unitLink, unitLine, openZoomUnit});
