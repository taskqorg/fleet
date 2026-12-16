import { DesignBlocked, RendererBusy, RendererUnavailable } from './provider.mjs';

const clean = text => String(text).replace(/[\x00-\x1f\x7f]/g, ' ').trim().slice(0, 300);
// The real failure (for example a pinned-release mismatch) must reach status.json.
const failureReason = (error, fallback) => error instanceof RendererBusy ? error.message :
  error?.message ? `${fallback}: ${clean(error.message)}` : fallback;

// A reason the renderer will not recover from by waiting; undefined while busy or healthy.
export const rendererFailure = service => service.visualParity === 'unavailable' && service.visualParityReason &&
  service.visualParityReason !== new RendererBusy().message ? service.visualParityReason : undefined;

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
    delete service.visualParitySince; delete service.visualParityStalled;
    delete service.visualParityCause;
    return runner;
  } catch (error) {
    markUnavailable(service, error, failureReason(error, 'Isolated renderer runtime or Chromium probe failed'));
    return undefined;
  }
}

// Probe in the background, allowing provider and nonvisual work to continue.
export function rendererController(service, createRunner, signal) {
  let runner, probing;
  const unavailable = error => {
    runner = undefined;
    markUnavailable(service, error, failureReason(error, 'Isolated renderer execution could not be confirmed'));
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
            catch (error) {
              // Only a renderer failure invalidates the renderer and asks for action; Fleet, Git, input and
              // build failures leave a healthy renderer and its reason alone.
              if (!(error instanceof RendererUnavailable) || signal?.aborted) throw error;
              unavailable(error);
              throw new RendererUnavailable(`Visual parity is unavailable: ${service.visualParityReason}`, { key: error.key, cause: error });
            }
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

export const stallAfterMs = 30 * 60_000;

// The renderer has been unavailable for 30 minutes or more (journal alert; Fleet raises its own problem from parityReport). `since` is when it first failed.
export function parityStall(service, now = Date.now()) {
  if (service.visualParity !== 'unavailable') { delete service.visualParitySince; delete service.visualParityStalled; return false; }
  service.visualParitySince ??= new Date(now).toISOString(); // normally set at the failure
  const stalled = now - Date.parse(service.visualParitySince) >= stallAfterMs;
  if (stalled) service.visualParityStalled = true; else delete service.visualParityStalled;
  return stalled;
}

// The renderer state the provider heartbeat carries to Fleet, which raises a problem after 30 minutes.
export function parityReport(service) {
  if (service.visualParity !== 'unavailable' || !service.visualParitySince) return {};
  const since = Date.parse(service.visualParitySince);
  if (!(since > 0)) return {};
  return { paritySince: since, parityReason: String(service.visualParityReason || 'Isolated renderer unavailable').slice(0, 1000) };
}
