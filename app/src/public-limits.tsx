import { createSignal, onSettled } from 'solid-js';
import { render } from '@solidjs/web';
import { PublicLimits, parsePublicLimits, type PublicLimitsSnapshot } from '../../packages/ui/src/index.ts';

const snapshotKey = 'fleet-public-limits-v1';
const refreshMs = 60_000;

function savedSnapshot() {
  try {
    const saved = localStorage.getItem(snapshotKey);
    return saved === null ? undefined : parsePublicLimits(JSON.parse(saved));
  } catch {
    return undefined;
  }
}

function Dashboard() {
  const [snapshot, setSnapshot] = createSignal<PublicLimitsSnapshot | undefined>(savedSnapshot());
  const [stale, setStale] = createSignal(Boolean(snapshot()));
  const [failed, setFailed] = createSignal(false);

  onSettled(() => {
    const controller = new AbortController();
    let timer: number | undefined;
    let pending = false;

    async function refresh() {
      if (pending) return;
      pending = true;
      window.clearTimeout(timer);
      try {
        const response = await fetch('./limits.json', {
          cache: 'no-store',
          credentials: 'omit',
          signal: controller.signal,
        });
        if (!response.ok) throw new Error('Public limits unavailable');
        const next = parsePublicLimits(await response.json());
        const previous = snapshot();
        if (!previous || next.generatedMs > previous.generatedMs) {
          setSnapshot(next);
          try {
            localStorage.setItem(snapshotKey, JSON.stringify(next));
          } catch {
            // A browser with storage disabled can still use the current snapshot.
          }
        }
        setFailed(false);
        setStale(!navigator.onLine || next.generatedMs < (previous?.generatedMs ?? 0)
          || Date.now() - next.generatedMs >= 2 * refreshMs);
      } catch {
        if (controller.signal.aborted) return;
        setFailed(true);
        setStale(Boolean(snapshot()));
      } finally {
        pending = false;
        if (!controller.signal.aborted) timer = window.setTimeout(refresh, refreshMs);
      }
    }

    const offline = () => setStale(Boolean(snapshot()));
    window.addEventListener('online', refresh);
    window.addEventListener('offline', offline);
    void refresh();
    return () => {
      controller.abort();
      window.clearTimeout(timer);
      window.removeEventListener('online', refresh);
      window.removeEventListener('offline', offline);
    };
  });

  return <PublicLimits snapshot={snapshot()} stale={stale()} failed={failed()} />;
}

render(() => <Dashboard />, document.getElementById('app')!);
if ('serviceWorker' in navigator) {
  void navigator.serviceWorker.register('./sw.js').catch(error => console.warn('Public limits offline shell unavailable', error));
}
