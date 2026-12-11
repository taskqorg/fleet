// Private T-FLT-748 normal-route preview adapter.
import { createSignal, Show } from 'solid-js';
import { Button, ErrorBanner, Skeleton } from '../../../packages/ui/src/index.ts';
import { BalancingStageOne } from '../../../packages/ui/book/scenes/pages/system/balancing/scene.tsx';
import { clock, type Change, type Overview, type Window } from '../../../packages/ui/book/scenes/pages/system/balancing/fixture.ts';
import { op } from '../api.ts';
import type { BalanceSetRequest } from '../../../contracts/generated/ops-people.ts';
import { hasWorkOrigin, useLocation, useSearch } from '../router.ts';
import { useView } from '../store.ts';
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
  let receipt: string | undefined;
  const mutate = (change: Change, dryRun: boolean) => op('balance_set', {
    item: { kind: { accounts: 'subscription', computers: 'host', agents: 'harness' }[change.kind] as BalanceSetRequest['item']['kind'], id: change.id },
    preferenceScope: change.kind === 'agents' ? 'installation' : undefined,
    field: change.kind === 'agents' ? 'preference' : 'intake',
    value: change.value as BalanceSetRequest['value'], until: change.until ?? undefined, dryRun,
  });
  return <>
    <Show when={hasWorkOrigin()}><WorkReturn parent="/system" close={false} /></Show>
    <Show when={read.error}>{error => <ErrorBanner text={error()} onRetry={read.reload} />}</Show>
    <Show when={overview() != null} fallback={<Skeleton rows={5} />}>
      <BalancingStageOne data={overview()!} window={window()} setWindow={setWindow} clock={read.data?.serverNow ?? clock}
        preview={async c => {
          const r = await mutate(c, true);
          return r.warning ?? (r.preview.length ? 'The queued runs would be evaluated with this setting. Running work stays assigned.' : 'No queued runs would move. Running work stays assigned.');
        }}
        apply={async c => {
          const result = await mutate(c, false);
          receipt = result.changeId ?? undefined;
          await read.reload();
          return result.warning;
        }}
        undo={async () => { if (receipt) await op('balance_undo', { change: receipt }); receipt = undefined; await read.reload(); }}
        openSpend={opener => go('/system/spend', { retainSource: true, opener })} />
    </Show>
  </>;
}
