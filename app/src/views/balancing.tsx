// Private T-FLT-748 normal-route preview adapter.
import { createSignal, Show } from 'solid-js';
import { ErrorBanner, Skeleton } from '../../../packages/ui/src/index.ts';
import { BalancingStageOne } from '../../../packages/ui/book/scenes/pages/system/balancing/scene.tsx';
import { clock, type Change, type Overview, type Window } from '../../../packages/ui/book/scenes/pages/system/balancing/fixture.ts';
import { op } from '../api.ts';
import type { BalanceSetRequest } from '../../../contracts/generated/ops-people.ts';
import { hasWorkOrigin, useLocation, useSearch } from '../router.ts';
import { invalidateView, useView } from '../store.ts';
import { WorkReturn } from '../work-return.tsx';
import { balanceSummary } from './balancing-summary.tsx';

export { balanceSummary };

export function Balancing() {
  const [, go] = useLocation();
  const search = useSearch();
  const [window, setWindow] = createSignal<Window>('24h');
  const request = () => ({ project: new URLSearchParams(search()).get('project') || undefined, window: window() });
  const read = useView('balance_view', request);
  const overview = (): Overview | undefined => {
    const raw = (read.data as unknown as { stageOne?: Omit<Overview, 'split'> & { split: { now: number[]; h24?: number[]; d7?: number[]; '24h'?: number[]; '7d'?: number[] } } } | undefined)?.stageOne;
    if (!raw) return undefined;
    return {
      ...raw,
      split: {
        now: raw.split.now,
        '24h': raw.split['24h'] ?? raw.split.h24 ?? [0, 0, 0, 0],
        '7d': raw.split['7d'] ?? raw.split.d7 ?? [0, 0, 0, 0],
      },
    };
  };
  const [undo, setUndo] = createSignal<{ change: Change; receipt: string }>();
  const [readbackError, setReadbackError] = createSignal(false);
  const readbackBlocked = () => readbackError() || read.stale || read.restored || !!read.error;
  async function refreshAfterWrite() {
    try {
      await read.refresh();
      setReadbackError(false);
    } catch {
      setReadbackError(true);
    }
  }
  const mutate = (change: Change, dryRun: boolean) => {
    if (readbackBlocked()) throw new Error('Refresh Balancing before editing again.');
    return op('balance_set', {
      item: { kind: { accounts: 'subscription', computers: 'host', agents: 'harness' }[change.kind] as BalanceSetRequest['item']['kind'], id: change.id },
      field: change.kind === 'agents' ? 'preference' : 'intake',
      scope: change.kind === 'agents' ? 'installation' : undefined,
      value: change.value as BalanceSetRequest['value'], until: change.until ?? undefined, dryRun,
    });
  };
  const refreshSavedChange = () => {
    invalidateView('balance_view');
    return refreshAfterWrite();
  };
  return <>
    <Show when={hasWorkOrigin()}><WorkReturn parent="/system" close={false} /></Show>
    <Show when={readbackError()} fallback={
      <Show when={read.error}>{error => <ErrorBanner text={error()} onRetry={read.reload} />}</Show>
    }>
      <ErrorBanner text="The change was saved. Refresh Balancing before editing again." onRetry={refreshAfterWrite} />
    </Show>
    <Show when={overview() != null} fallback={<Skeleton rows={5} />}>
      <BalancingStageOne data={overview()!} window={window()} setWindow={setWindow} clock={read.data?.serverNow ?? clock} readbackBlocked={readbackBlocked()} undoRow={undo()?.change}
        preview={async c => {
          const r = await mutate(c, true);
          return r.preview.length ? 'The queued runs would be evaluated with this setting. Running work stays assigned.' : 'No queued runs would move. Running work stays assigned.';
        }}
        apply={async change => {
          const { changeId } = await mutate(change, false);
          if (changeId) setUndo({ change, receipt: changeId });
          await refreshSavedChange();
        }}
        undo={async () => {
          const pending = undo();
          if (!pending) return;
          await op('balance_undo', { change: pending.receipt });
          setUndo(undefined);
          await refreshSavedChange();
        }}
        openSpend={opener => go('/system/spend', { retainSource: true, opener })} />
    </Show>
  </>;
}
