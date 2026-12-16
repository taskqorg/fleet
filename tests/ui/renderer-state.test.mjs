import assert from 'node:assert/strict';
import { test } from 'node:test';
import { refreshRenderer } from '../../deploy/design-verifier/renderer-state.mjs';

test('renderer recovers on a later poll after an unavailable probe', async () => {
  const state = {};
  assert.equal(await refreshRenderer(state, () => ({ probe: async () => { throw Error('offline'); } })), undefined);
  assert.equal(state.visualParity, 'unavailable');
  const runner = { probe: async () => ({ node: 'fixture' }) };
  assert.equal(await refreshRenderer(state, () => runner), runner);
  assert.equal(state.visualParity, 'ready');
  assert.deepEqual(state.renderer, { node: 'fixture' });
  assert.equal(state.visualParityReason, undefined);
});

test('provider can proceed while one probe waits and execution failure invalidates readiness', async () => {
  const { rendererController } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const { RendererUnavailable } = await import('../../deploy/design-verifier/provider.mjs');
  const state = {}, stop = new AbortController();
  let finish, unavailable, calls = 0;
  const manager = rendererController(state, failed => {
    calls++; unavailable = failed;
    return { probe: () => new Promise(resolve => { finish = resolve; }), measure: async () => { throw new RendererUnavailable('bad renderer reply'); } };
  }, stop.signal);
  manager.start(); manager.start();
  assert.equal(calls, 1);
  assert.equal(manager.current, undefined); // Provider polling need not await probe.
  finish({ node: 'fixture' }); await manager.wait();
  assert.equal(state.visualParity, 'ready'); assert.ok(manager.current);
  await assert.rejects(manager.current.measure(), /Visual parity is unavailable: .*bad renderer reply/);
  assert.equal(manager.current, undefined); assert.equal(state.visualParity, 'unavailable');
  unavailable();
  manager.start(); assert.equal(calls, 2);
  stop.abort(); finish({ node: 'fixture' }); await manager.wait();
  assert.equal(manager.current, undefined); assert.equal(state.visualParity, 'unavailable');
});

test('one-shot waits for local or VM probe and never succeeds with an unavailable renderer', async () => {
  const { rendererController, rendererPoll } = await import('../../deploy/design-verifier/renderer-state.mjs');
  for (const ready of [true, false]) {
    let finish, polled = false;
    const state = {}, stop = new AbortController();
    const controller = rendererController(state, () => ({ probe: () => new Promise((resolve, reject) => {
      finish = () => ready ? resolve({ node: 'fixture' }) : reject(Error('unavailable'));
    }) }), stop.signal);
    const result = rendererPoll(controller, async () => { polled = true; return true; }, true);
    await Promise.resolve(); assert.equal(polled, false);
    finish(); assert.equal(await result, ready); assert.equal(polled, true);
  }
});

test('ordinary polling continues while a local probe is pending', async () => {
  const { rendererController, rendererPoll } = await import('../../deploy/design-verifier/renderer-state.mjs');
  let finish;
  const controller = rendererController({}, () => ({ probe: () => new Promise(resolve => { finish = resolve; }) }));
  assert.equal(await rendererPoll(controller, async () => true, false), true);
  assert.equal(controller.current, undefined);
  finish({ node: 'fixture' }); await controller.wait();
});

test('one-shot status cannot succeed with pending results or unavailable evidence', async () => {
  const { pollComplete } = await import('../../deploy/design-verifier/renderer-state.mjs');
  assert.equal(pollComplete({ provider: 'ready' }, 'ready', [{ conclusion: 'success' }]), true);
  assert.equal(pollComplete({ provider: 'ready' }, 'ready', [{ conclusion: 'failure' }]), true);
  assert.equal(pollComplete({ provider: 'ready' }, 'ready', [{ conclusion: null }]), false);
  assert.equal(pollComplete({ provider: 'ready' }, 'ready', [{ state: 'unknown' }]), false);
  assert.equal(pollComplete({ provider: 'ready' }, 'unknown', []), false);
});

test('the real probe error reaches the status reason and a permanent failure is not a wait', async () => {
  const { rendererFailure } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const { RendererBusy } = await import('../../deploy/design-verifier/provider.mjs');
  const state = {};
  await refreshRenderer(state, () => ({ probe: async () => { throw Error('Protected VM identity does not match this signed release\n'); } }));
  assert.match(state.visualParityReason, /Chromium probe failed: Protected VM identity does not match this signed release$/);
  assert.equal(rendererFailure(state), state.visualParityReason);
  await refreshRenderer(state, () => ({ probe: async () => { throw new RendererBusy(); } }));
  assert.equal(rendererFailure(state), undefined);
  await refreshRenderer(state, () => ({ probe: async () => ({}) }));
  assert.equal(rendererFailure(state), undefined);
});

test('a Fleet or Git failure during measure is not reclassified as a renderer outage', async () => {
  const { rendererController } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const { RendererUnavailable } = await import('../../deploy/design-verifier/provider.mjs');
  const manager = rendererController({}, () => ({ probe: async () => ({}), measure: async () => { throw new Error('Fleet returned 503'); } }));
  manager.start(); await manager.wait();
  await assert.rejects(manager.current.measure(), error => !(error instanceof RendererUnavailable) && /Fleet returned 503/.test(error.message));
});

test('failure table: only a failed renderer job is an outage', async () => {
  const { rendererJobs } = await import('../../deploy/design-verifier/parity.mjs');
  const { RendererUnavailable, RendererBusy, DesignBlocked } = await import('../../deploy/design-verifier/provider.mjs');
  const boom = Error('x');
  const jobs = (job, error) => rendererJobs(async j => { if (j === job) throw error; return 'ok'; });
  for (const job of ['render', 'compare', 'probe'])
    await assert.rejects(jobs(job, boom)(job), RendererUnavailable);
  await assert.rejects(jobs('build', boom)('build'), error => error === boom); // build failure: not an outage
  for (const error of [new RendererBusy(), new DesignBlocked('d')])
    await assert.rejects(jobs('render', error)('render'), caught => caught === error);
  const stop = new AbortController(); stop.abort();
  await assert.rejects(rendererJobs(async () => { throw boom; }, stop.signal)('render'), caught => caught === boom);
});

test('a signed-release mismatch from the probe reaches the verifier as action_required text', async () => {
  const state = {};
  await refreshRenderer(state, () => ({ probe: async () => { throw Error('Protected VM identity does not match this signed release'); } }));
  const { rendererFailure } = await import('../../deploy/design-verifier/renderer-state.mjs');
  assert.match(rendererFailure(state), /does not match this signed release/);
});

test('an unavailable renderer stalls the alert after 30 minutes and clears on recovery', async () => {
  const { parityStall } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const state = { visualParity: 'unavailable' }, t0 = Date.UTC(2026, 11, 16);
  assert.equal(parityStall(state, t0), false);
  assert.equal(parityStall(state, t0 + 29 * 60_000), false);
  assert.equal(parityStall(state, t0 + 30 * 60_000), true);
  assert.equal(state.visualParityStalled, true);
  state.visualParity = 'ready';
  assert.equal(parityStall(state, t0 + 40 * 60_000), false);
  assert.equal(state.visualParitySince, undefined);
});

test('a Fleet failure during measure leaves a healthy renderer and its reason alone', async () => {
  const { rendererController } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const state = {};
  const manager = rendererController(state, () => ({ probe: async () => ({}), measure: async () => { throw new Error('Fleet returned 503'); } }));
  manager.start(); await manager.wait();
  await assert.rejects(manager.current.measure(), /Fleet returned 503/);
  assert.equal(state.visualParity, 'ready'); assert.ok(manager.current);
  assert.equal(state.visualParityReason, undefined);
});

test('the stall clock starts at the failure, not at the end of the poll', async () => {
  const { parityStall, stallAfterMs } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const state = {};
  await refreshRenderer(state, () => ({ probe: async () => { throw Error('down'); } }));
  const failedAt = Date.parse(state.visualParitySince);
  assert.ok(failedAt > 0);
  assert.equal(parityStall(state, failedAt + stallAfterMs + 5 * 60_000), true); // first status after a slow poll alerts at once
});

test('malformed render and compare replies are renderer failures', async () => {
  const { rendererReply } = await import('../../deploy/design-verifier/parity.mjs');
  const { RendererUnavailable } = await import('../../deploy/design-verifier/provider.mjs');
  const ok = value => value && typeof value.png === 'string';
  for (const text of ['not json', 'null', '{}', '{"png":1}'])
    assert.throws(() => rendererReply(text, ok), RendererUnavailable, text);
  assert.deepEqual(rendererReply('{"png":"a"}', ok), { png: 'a' });
});

test('incomplete render frames and comparison replies are rejected as renderer failures', async () => {
  const { renderedFrame, comparison } = await import('../../deploy/design-verifier/parity.mjs');
  const good = { observed: ['/a'], png: 'AA==' };
  assert.equal(renderedFrame(good), true);
  assert.equal(renderedFrame({ blocked: { observed: ['/a'] } }), true);
  for (const bad of [null, {}, { png: 'AA==' }, { observed: ['/a'] }, { observed: [1], png: 'AA==' }, { ...good, png: '' },
    { ...good, imageJourney: true }, { ...good, imageJourney: { focus: 'image stage' } }, { blocked: true }, { blocked: {} }, { blocked: { observed: 'x' } }])
    assert.equal(renderedFrame(bad), false, JSON.stringify(bad));
  // An image flow needs the exact journey observation for that flow; a truthy malformed one is a renderer failure.
  assert.equal(renderedFrame({ ...good, imageJourney: { focus: 'image stage' } }, 'image-open'), true);
  assert.equal(renderedFrame({ ...good, imageJourney: { focus: 'source opener', sourceScroll: [[0, 12]] } }, 'image-returned'), true);
  assert.equal(renderedFrame({ blocked: { observed: ['/a'] } }, 'image-open'), true);
  for (const imageJourney of [undefined, true, {}, { focus: 'x' }, { focus: 'Zoom in' }, { focus: 'image stage', extra: 1 }])
    assert.equal(renderedFrame({ ...good, imageJourney }, 'image-open'), false, JSON.stringify(imageJourney));
  assert.equal(renderedFrame({ ...good, imageJourney: { focus: 'source opener', sourceScroll: [[0, 0]] } }, 'image-returned'), false);
  const bounds = { X: 0, Y: 1, Width: 2, Height: 3 };
  assert.equal(comparison({ differingPixels: 0 }), true);
  assert.equal(comparison({ differingPixels: 4, bounds }), true);
  for (const bad of [null, {}, { differingPixels: 1 }, { differingPixels: 1, bounds: {} }, { differingPixels: 1, bounds: { ...bounds, X: -1 } },
    { differingPixels: 0, bounds }, { differingPixels: 'a' }])
    assert.equal(comparison(bad), false, JSON.stringify(bad));
});

test('the provider heartbeat carries the renderer failure and its onset to Fleet', async () => {
  const { parityReport } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const state = {};
  await refreshRenderer(state, () => ({ probe: async () => { throw Error('Protected VM identity does not match this signed release'); } }));
  const report = parityReport(state);
  assert.equal(report.paritySince, Date.parse(state.visualParitySince));
  assert.match(report.parityReason, /does not match this signed release/);
  await refreshRenderer(state, () => ({ probe: async () => ({}) }));
  assert.deepEqual(parityReport(state), {});
});

test('every probe error class records its real cause and the first failure time', async () => {
  const { RendererBusy, VerificationWait } = await import('../../deploy/design-verifier/provider.mjs');
  const state = {};
  for (const error of [new RendererBusy(), new VerificationWait('Protected VM probe did not match guest release and runtime pins'),
    new TypeError('socket closed'), 'plain string']) {
    await refreshRenderer(state, () => ({ probe: async () => { throw error; } }));
    assert.match(state.visualParityCause, /\S/);
    assert.ok(state.visualParitySince);
  }
  assert.match(state.visualParityCause, /plain string/);
  const first = state.visualParitySince;
  await refreshRenderer(state, () => ({ probe: async () => { throw new Error('again'); } }));
  assert.equal(state.visualParitySince, first);
  assert.match(state.visualParityCause, /Error: again/);
  await refreshRenderer(state, () => ({ probe: async () => ({}) }));
  assert.equal(state.visualParitySince, undefined);
  assert.equal(state.visualParityCause, undefined);
});

test('the status keeps the underlying diagnostic of a wrapped probe error', async () => {
  const { VerificationWait } = await import('../../deploy/design-verifier/provider.mjs');
  const state = {};
  const wrapped = new VerificationWait('Protected VM execution or identity could not be confirmed', undefined,
    Object.assign(new Error('connect ENOENT /run/fleet-design-vm/broker.sock'), { code: 'ENOENT' }));
  await refreshRenderer(state, () => ({ probe: async () => { throw wrapped; } }));
  assert.match(state.visualParityCause, /identity could not be confirmed.*<- Error: connect ENOENT/);
});

test('an abort without an error keeps the recorded probe cause', async () => {
  const { rendererController } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const state = {};
  let failed;
  const manager = rendererController(state, onUnavailable => { failed = onUnavailable; return { probe: async () => ({}), measure: async () => {} }; });
  manager.start(); await manager.wait();
  failed(new Error('watchdog expired: chromium crashed'));
  failed();
  assert.match(state.visualParityCause, /watchdog expired: chromium crashed/);
});

test('a later failure keeps the first failure time on every path', async () => {
  const { rendererController } = await import('../../deploy/design-verifier/renderer-state.mjs');
  const first = '2026-01-01T00:00:00.000Z';
  const state = { visualParity: 'unavailable', visualParitySince: first };
  await refreshRenderer(state, () => ({ probe: async () => { throw new Error('still down'); } }));
  assert.equal(state.visualParitySince, first);
  let failed;
  const manager = rendererController(state, onUnavailable => { failed = onUnavailable; return { probe: async () => ({}), measure: async () => {} }; });
  manager.start(); await manager.wait();
  assert.equal(state.visualParitySince, undefined); // a healthy probe ends the outage
  state.visualParitySince = first;
  failed(new Error('watchdog expired'));
  assert.equal(state.visualParitySince, first);
});
