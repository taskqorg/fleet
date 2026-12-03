import { createMemo, Show } from 'solid-js';
import { Ago, DetailHead, duration, ErrorBanner, exact, Skeleton, timeOf, TriggerOverviewContent } from '../../../packages/ui/src/index.ts';
import type { TriggerOverviewRow } from '../../../contracts/generated/ops.ts';
import { useLocation } from '../router.ts';
import { useView } from '../store.ts';

function cadence(row: TriggerOverviewRow): string {
  if (row.when === 'manual') return 'On demand';
  if (row.when === 'daily') return row.dailyTime ? `Daily at ${row.dailyTime}` : 'Unknown';
  return row.everyMs ? `Every ${duration(row.everyMs / 1000).text}` : 'Unknown';
}

export function Triggers(p: { onClose: () => void }) {
  const [, go] = useLocation();
  const read = useView('trigger_overview', {});
  const rows = createMemo(() => (read.data?.rows ?? []).map(row => {
    const fire = timeOf(row.lastFireAt);
    const next = timeOf(row.nextAt);
    const problem = row.problemCode ? `/system/problems/${encodeURIComponent(row.problemCode)}` : null;
    return {
      key: row.id, name: row.name, target: row.target, cadence: cadence(row), state: row.state, owner: row.owner,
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
    <article class="detail" data-ui="detail" aria-label="Triggers" tabindex={-1}>
      <DetailHead title="Triggers" onClose={p.onClose} />
      <Show when={read.error || read.state === 'offline'} fallback={
        <Show when={read.data && !read.restored} fallback={<Skeleton rows={5} />}>
          <TriggerOverviewContent rows={rows()} />
        </Show>
      }>
        <ErrorBanner text="Trigger observations are unavailable." onRetry={read.reload} />
      </Show>
    </article>
  );
}
