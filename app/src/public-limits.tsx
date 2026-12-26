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
    let refreshTimer: number | undefined;
    let expiryTimer: number | undefined;
    let pending = false;

    function markStale() {
      window.clearTimeout(expiryTimer);
      expiryTimer = undefined;
      setStale(Boolean(snapshot()));
    }

    function checkFreshness(generatedMs: number) {
      window.clearTimeout(expiryTimer);
      const remaining = generatedMs + 2 * refreshMs - Date.now();
      if (!navigator.onLine || remaining <= 0) {
        markStale();
      } else {
        setStale(false);
        expiryTimer = window.setTimeout(() => checkFreshness(generatedMs), Math.min(remaining, refreshMs));
      }
    }

    function checkVisibleSnapshot() {
      const current = snapshot();
      if (document.visibilityState === 'visible' && expiryTimer !== undefined && current) {
        checkFreshness(current.generatedMs);
      }
    }

    async function refresh() {
      if (pending) return;
      pending = true;
      window.clearTimeout(refreshTimer);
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
        if (previous && next.generatedMs < previous.generatedMs) markStale();
        else checkFreshness(next.generatedMs);
      } catch {
        if (controller.signal.aborted) return;
        setFailed(true);
        markStale();
      } finally {
        pending = false;
        if (!controller.signal.aborted) refreshTimer = window.setTimeout(refresh, refreshMs);
      }
    }

    window.addEventListener('online', refresh);
    window.addEventListener('offline', markStale);
    document.addEventListener('visibilitychange', checkVisibleSnapshot);
    void refresh();
    return () => {
      controller.abort();
      window.clearTimeout(refreshTimer);
      window.clearTimeout(expiryTimer);
      window.removeEventListener('online', refresh);
      window.removeEventListener('offline', markStale);
      document.removeEventListener('visibilitychange', checkVisibleSnapshot);
    };
  });

  return <PublicLimits snapshot={snapshot()} stale={stale()} failed={failed()} />;
}

render(() => <Dashboard />, document.getElementById('app')!);
if ('serviceWorker' in navigator) {
  void navigator.serviceWorker.register('./sw.js').catch(error => console.warn('Public limits offline shell unavailable', error));
}
