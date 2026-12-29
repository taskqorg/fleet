import { createMemo, createSignal, For, Show } from 'solid-js';
import { Ago, DetailHead, DetailSection, duration, Empty, ErrorBanner, exact, Skeleton, timeOf, utcDayLabel, AutomationOverviewContent } from '../../../packages/ui/src/index.ts';
import type { TriggerOverviewRow } from '../../../contracts/generated/ops.ts';
import { useLocation, useSearch } from '../router.ts';
import { useView } from '../store.ts';
import { useAlive, writeOnce } from '../api.ts';

function cadence(row: TriggerOverviewRow): string {
  if (row.when === 'manual') return 'On demand';
  if (row.when === 'at') return 'Once';
  if (row.when === 'daily') return row.dailyTime ? `Daily at ${row.dailyTime}` : 'Unknown';
  return row.everyMs ? `Every ${duration(row.everyMs / 1000).text}` : 'Unknown';
}

export function Triggers(p: { onClose: () => void }) {
  const [, go] = useLocation();
  const search = useSearch();
  const today = new Date();
  const periods = Array.from({ length: 2 }, (_, daysAgo) => {
    const day = new Date(today);
    day.setUTCDate(day.getUTCDate() - daysAgo);
    return { id: day.toISOString().slice(0, 10), label: utcDayLabel(day) };
  });
  const linkedDay = new URLSearchParams(search()).get('period');
  const parsedDay = linkedDay && /^\d{4}-\d{2}-\d{2}$/.test(linkedDay) ? new Date(linkedDay) : null;
  if (parsedDay && Number.isFinite(parsedDay.valueOf()) && !periods.some(p => p.id === linkedDay)) {
    const id = parsedDay.toISOString().slice(0, 10);
    if (id === linkedDay) periods.push({ id, label: utcDayLabel(parsedDay) });
  }
  periods.push({ id: '7d', label: 'Last 7 days' });
  const [period, setPeriod] = createSignal(periods.find(p => p.id === linkedDay)?.id ?? periods[0].id);
  const read = useView('trigger_overview', () => ({ period: period() }));
  const [pending, setPending] = createSignal<Record<string, boolean>>({});
  const [failure, setFailure] = createSignal<Record<string, string | undefined>>({});
  const signal = useAlive();
  let panel: HTMLElement | undefined;

  async function enable(id: string, enabled: boolean) {
    const row = read.data?.rows.find(row => row.id === id);
    if (!row?.canEnable || pending()[id] || read.state !== 'current' || read.stale || read.error) return;
    setPending(old => ({ ...old, [id]: true }));
    setFailure(old => ({ ...old, [id]: undefined }));
    try {
      await writeOnce('trigger_save', { id, baseRevision: row.revision, settings: { enabled } }, () => {}, { signal });
      if (signal.aborted) return;
      const confirmed = (await read.refresh()).rows.find(row => row.id === id);
      if (confirmed?.enabled !== enabled) throw new Error('The current switch value could not be confirmed.');
    } catch (err) {
      if (signal.aborted) return;
      setFailure(old => ({ ...old, [id]: err instanceof Error ? err.message : String(err) }));
      read.reload();
    } finally {
      if (!signal.aborted) {
        setPending(old => ({ ...old, [id]: false }));
        requestAnimationFrame(() => {
          if (document.activeElement === document.body) {
            panel?.querySelector<HTMLElement>(`[data-trigger-enable="${CSS.escape(id)}"]`)?.focus({ preventScroll: true });
          }
        });
      }
    }
  }
  const rows = createMemo(() => (read.data?.rows ?? []).map(row => {
    const fire = timeOf(row.lastFireAt);
    const next = timeOf(row.nextAt);
    const problem = row.problemCode ? `/system/problems/${encodeURIComponent(row.problemCode)}` : null;
    return {
      key: row.id, name: row.name, target: row.target, cadence: cadence(row), state: row.state, owner: row.owner,
      enabled: row.enabled, setBy: row.setBy ?? 'Unknown',
      canEnable: row.canEnable && read.state === 'current' && !read.stale && !read.error,
      usage: row.usage ?? null, inFindings: row.state === 'runaway' || row.state === 'overdue',
      saving: pending()[row.id], saveError: failure()[row.id],
      lastFire: fire == null ? (row.state === 'unknown' ? 'Unknown' : 'Never') : <Ago t={fire} />,
      evidence: <>
        <p>{row.evidence}</p>
        <Show when={next != null}><p>{row.state === 'overdue' ? 'Due' : 'Next check'} {exact(next!)}</p></Show>
        <Show when={row.dailyZone}><p>Time zone {row.dailyZone}</p></Show>
        <Show when={problem} keyed>{href => (
          <a href={href} onClick={e => {
            if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
            e.preventDefault();
            go(href, { retainSource: true, opener: e.currentTarget });
          }}>{row.problemCode}</a>
        )}</Show>
      </>,
    };
  }));

  return (
    <article ref={panel} class="detail" data-ui="detail" aria-label="Triggers" tabindex={-1}>
      <DetailHead title="Triggers" onClose={p.onClose} />
      <Show when={read.data && !read.restored && !read.error && read.state !== 'offline'}>
        <For each={read.data?.waitingBots}>{bot =>
          <DetailSection title={`${bot.botName} · Requests waiting`} count={bot.requests.length}>
            <ul><For each={bot.requests}>{request => <li>{request}</li>}</For></ul>
          </DetailSection>
        }</For>
      </Show>
      <AutomationOverviewContent
        rows={read.data && !read.restored && !read.error && read.state !== 'offline' ? rows() : []}
        periods={periods} period={period()} onPeriod={setPeriod} onEnable={(id, enabled) => void enable(id, enabled)}
        fallback={<Show when={read.error || read.state === 'offline'} fallback={
          <Show when={!read.data || read.restored} fallback={<Empty text="No triggers in view." />}><Skeleton rows={5} /></Show>
        }>
          <ErrorBanner text="Trigger observations are unavailable." onRetry={read.reload} />
        </Show>} />
    </article>
  );
}
