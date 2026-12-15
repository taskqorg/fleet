import { DesignBlocked, RendererBusy } from './provider.mjs';

// Every error class records its real cause and the first failure time in the service state (status.json).
function markUnavailable(service, error, reason) {
  delete service.renderer;
  service.visualParity = 'unavailable';
  service.visualParityReason = reason;
  service.visualParitySince ??= new Date().toISOString();
  // An abort or a late invalidation without an error keeps the cause already recorded.
  if (error === undefined && service.visualParityCause) return;
  const chain = [];
  for (let e = error; chain.length < 4 && e !== undefined; e = e?.cause) chain.push(`${e?.constructor?.name ?? 'Error'}: ${String(e?.message ?? e)}`);
  service.visualParityCause = chain.join(' <- ')
    .replace(/[\x00-\x1f\x7f]/g, ' ').slice(0, 600);
  console.error(JSON.stringify({ visualParity: 'unavailable', since: service.visualParitySince, cause: service.visualParityCause }));
}

// Retry an unavailable renderer on normal polls; never retain a failed runner.
export async function refreshRenderer(service, createRunner) {
  try {
    const runner = createRunner();
    const runtime = await runner.probe();
    service.renderer = runtime;
    service.visualParity = 'ready';
    service.rendererProbedAt = new Date().toISOString();
    delete service.visualParityReason;
    delete service.visualParitySince;
    delete service.visualParityCause;
    return runner;
  } catch (error) {
    markUnavailable(service, error, error instanceof RendererBusy ? error.message : 'Isolated renderer runtime or Chromium probe failed');
    return undefined;
  }
}

// Probe in the background, allowing provider and nonvisual work to continue.
export function rendererController(service, createRunner, signal) {
  let runner, probing;
  const unavailable = error => {
    runner = undefined;
    markUnavailable(service, error, error instanceof RendererBusy ? error.message : 'Isolated renderer execution could not be confirmed');
  };
  return {
    get current() { return runner; },
    start() {
      if (runner || probing || signal?.aborted) return;
      probing = refreshRenderer(service, () => createRunner(unavailable))
        .then(found => {
          if (signal?.aborted) { unavailable(); return; }
          if (!found) { runner = undefined; return; }
          runner = { ...found, async measure(...args) {
            try { return await found.measure(...args); }
            catch (error) { if (!(error instanceof DesignBlocked)) unavailable(error); throw error; }
          } };
        }).finally(() => { probing = undefined; });
    },
    async wait() { await probing; },
  };
}

// One-shot mode must consume the completed probe before reporting success.
export async function rendererPoll(controller, poll, once) {
  controller.start();
  if (once) await controller.wait();
  const ok = await poll();
  return Boolean(ok && (!once || controller.current));
}

export function pollComplete(observation, fleetEvidence, results) {
  return observation.provider === 'ready' && fleetEvidence === 'ready' &&
    results.every(result => result.state !== 'unknown' && result.conclusion != null);
}
