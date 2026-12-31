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

// Data-only Questions profile. This validator runs on both sides of the private unit socket.
const questionsProfile = 'questions-f3-v1';
const questionsPath = '/questions/Q-TST-148';
const questionsLevels = [100,125,200,100];
const questionsOps = new Set(['boot','me','person_settings_get','nav_counts','project_list','projects_view',
  'changes_since','system_versions','questions_list','entity_resolve','entity_refs','person_settings_set']);
const questionsObject = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const questionsShape = (value, keys) => questionsObject(value) &&
  Object.keys(value).length === keys.length && keys.every(key => Object.hasOwn(value,key));
const questionsSHA = value => process.getBuiltinModule('node:crypto').createHash('sha256').update(value).digest('hex');
const questionsDigest = value => typeof value === 'string' && /^[0-9a-f]{64}$/.test(value);
function questionsJSON(value) {
  return JSON.stringify(value, (_, item) => questionsObject(item) ?
    Object.fromEntries(Object.keys(item).sort().map(key => [key,item[key]])) : item);
}
const questionsKey = (method, route, body) => questionsJSON([method,route,body]);
const questionsArtifact = /^\/api\/results\/([0-9a-f-]{36})(?:\/preview)?$/;
const questionsStream = /^\/api\/stream(?:\?cursor=(0|[1-9][0-9]*))?$/;

function questionsRPC(fixture, op, request) {
  if (!questionsObject(request) || !questionsOps.has(op)) return;
  if (op === 'person_settings_set') {
    if (questionsShape(request,['lastViews']) && questionsShape(request.lastViews,['questions']) &&
        [questionsPath,'/questions'].includes(request.lastViews.questions)) {
      const settings = questionsRPC(fixture,'person_settings_get',{});
      if (settings) return {...settings,lastViews:{...settings.lastViews,...request.lastViews}};
    }
    return;
  }
  if (op === 'entity_refs') {
    if (!questionsShape(request,['refs']) || !Array.isArray(request.refs) || !request.refs.length) return;
    const items = request.refs.map((ref,index) => {
      const typed = questionsShape(ref,['kind','id']) && ref.kind === 'result' &&
        typeof ref.id === 'string' && /^[0-9a-f-]{36}$/.test(ref.id);
      const byID = questionsShape(ref,['id']) && typeof ref.id === 'string' && ref.id.length > 0;
      const byCode = questionsShape(ref,['code']) && typeof ref.code === 'string' && ref.code.length > 0;
      if (!typed && !byID && !byCode) return;
      const matches = fixture.entities.filter(item => (!typed || item.kind === 'result') &&
        (byCode ? item.code === ref.code : item.id === ref.id));
      if (matches.length === 1) return {...matches[0],ref:index};
    });
    return items.every(Boolean) ? {items} : undefined;
  }
  const matches = fixture.responses.filter(row => row.op === op && questionsJSON(row.request) === questionsJSON(request));
  if (matches.length === 1) return matches[0].reply;
}

function questionsReplayInputs(builds) {
  const requireInput = value => { if (!value) throw Error('invalid-questions-replay-input'); };
  requireInput(Array.isArray(builds) && builds.length === 2);
  let shared;
  return builds.map((build,index) => {
    requireInput(questionsShape(build,['files','replies']) && questionsObject(build.files) &&
      Array.isArray(build.replies) && Object.entries(build.files).every(([key,value]) =>
        key.split('/').every(part => part !== '.' && part !== '..' && /^[a-zA-Z0-9_.-]+$/.test(part)) &&
        typeof value === 'string') && build.files['index.html']);
    const fixtureBytes = Buffer.from(build.files['questions-fixture.json'] ?? '', 'base64');
    const picturesBytes = Buffer.from(build.files['questions-pictures.json'] ?? '', 'base64');
    const fixture = JSON.parse(fixtureBytes), pictures = JSON.parse(picturesBytes);
    const fixtureSha256 = questionsSHA(fixtureBytes), picturesSha256 = questionsSHA(picturesBytes);
    requireInput(questionsShape(fixture,['route','clock','responses','entities']) && fixture.route === questionsPath &&
      Number.isSafeInteger(fixture.clock) && Math.abs(fixture.clock) <= 8.64e15 &&
      Array.isArray(fixture.entities) && fixture.entities.every(questionsObject) &&
      Array.isArray(fixture.responses) && fixture.responses.every(row =>
        questionsShape(row,['op','request','reply']) && questionsOps.has(row.op) &&
        questionsObject(row.request) && questionsObject(row.reply)) &&
      questionsShape(pictures,['reference','candidate','referenceTitle']) &&
      [pictures.reference,pictures.candidate].every(questionsDigest) &&
      typeof pictures.referenceTitle === 'string' && pictures.referenceTitle.trim());
    if (index === 0) shared = [fixtureSha256,picturesSha256];
    else requireInput(shared[0] === fixtureSha256 && shared[1] === picturesSha256);
    const detail = fixture.responses.filter(row => row.op === 'questions_list' && Object.hasOwn(row.request,'questionId'));
    requireInput(detail.length === 1 && Array.isArray(detail[0].reply.questions) && detail[0].reply.questions.length === 1);
    const question = detail[0].reply.questions[0], comparison = question?.choiceCard?.options?.filter(option => option.comparison);
    requireInput(question?.code === questionsPath.split('/').at(-1) && question.id === detail[0].request.questionId &&
      typeof question.choiceCard.decision === 'string' && question.choiceCard.decision.length > 0 && comparison?.length === 1);
    const values = comparison[0].comparison;
    requireInput(['scene','version','interval'].every(key => typeof values[key] === 'string' && values[key].trim()) &&
      ['eventCount','errorCount'].every(key => Number.isSafeInteger(values[key]) && values[key] >= 0) &&
      ['reference','candidate'].every(side => typeof values[side]?.label === 'string' && values[side].label.trim() &&
        /^[0-9a-f-]{36}$/.test(values[side].artifactId)) &&
      values.reference.artifactId !== values.candidate.artifactId && values.reference.label !== values.candidate.label);
    const resultRecords = new Map(), replies = new Map();
    if (index === 0) requireInput(build.replies.length === 0);
    for (const reply of build.replies) {
      requireInput(questionsShape(reply,['method','path','request','status','contentType','body']) &&
        reply.status === 200 && typeof reply.path === 'string');
      let bytes, op;
      const result = questionsArtifact.exec(reply.path);
      if (reply.method === 'POST' && /^\/api\/ops\/[a-z_]+$/.test(reply.path)) {
        op = reply.path.split('/').at(-1);
        const expected = questionsRPC(fixture,op,reply.request);
        requireInput(expected && reply.contentType === 'application/json' && questionsJSON(reply.body) === questionsJSON(expected));
        bytes = Buffer.from(JSON.stringify(reply.body));
      } else if (reply.method === 'GET' && reply.request === null && result) {
        const side = ['reference','candidate'].find(name => values[name].artifactId === result[1]);
        requireInput(side && reply.contentType === 'image/png' && typeof reply.body === 'string');
        bytes = Buffer.from(reply.body,'base64');
        requireInput(questionsSHA(bytes) === pictures[side]);
        op = 'artifact-' + side;
        resultRecords.set(reply.path,op);
      } else {
        const stream = questionsStream.exec(reply.path);
        if (stream && (stream[1] === undefined || Number.isSafeInteger(Number(stream[1])))) op = 'event-stream';
        if (reply.path === '/ui-release.json') op = 'ui-release';
        requireInput(reply.method === 'GET' && reply.request === null && op &&
          (op === 'event-stream' ? reply.contentType === 'text/event-stream' && typeof reply.body === 'string' :
            reply.contentType === 'application/json' && questionsObject(reply.body)));
        bytes = Buffer.from(op === 'event-stream' ? reply.body : JSON.stringify(reply.body));
      }
      const key = questionsKey(reply.method,reply.path,reply.request);
      requireInput(!replies.has(key));
      replies.set(key,{op,body:bytes,status:reply.status,contentType:reply.contentType,sha256:questionsSHA(bytes)});
    }
    const detailKey = questionsKey('POST','/api/ops/questions_list',detail[0].request);
    if (index === 1) requireInput(replies.has(detailKey) && ['reference','candidate'].every(side =>
      resultRecords.has('/api/results/' + values[side].artifactId)));
    return {files:build.files, fixture, pictures, values, decision:question.choiceCard.decision, detailKey,
      replies, resultRecords, provenance:{fixtureSha256,picturesSha256,buildSha256:questionsSHA(questionsJSON(build))}};
  });
}

Object.assign(globalThis,{questionsProfile,questionsPath,questionsLevels,questionsReplayInputs});
