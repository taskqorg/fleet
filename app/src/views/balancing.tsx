import { createMemo, createSignal, Show, useContext } from 'solid-js';
import { ErrorBanner, Skeleton, type AmountChange, harnesses, kinds, type Weights } from '../../../packages/ui/src/index.ts';
import { BalancingStageOne } from '../../../packages/ui/book/scenes/pages/system/balancing/scene.tsx';
import { clock, type Change, type Overview, type Window } from '../../../packages/ui/book/scenes/pages/system/balancing/fixture.ts';
import { op } from '../api.ts';
import type { BalanceSetRequest } from '../../../contracts/generated/ops-people.ts';
import { hasWorkOrigin, RouteFrameContext, useLocation, useSearch } from '../router.ts';
import { useView } from '../store.ts';
import { WorkReturn } from '../work-return.tsx';
import { balanceSummary } from './balancing-summary.tsx';

export { balanceSummary };

export function Balancing() {
  const [, go] = useLocation();
  const search = useSearch();
  const [window, setWindow] = createSignal<Window>('24h');
  const request = () => ({ project: new URLSearchParams(search()).get('project') || undefined, window: window() });
  // Executions change many times a second and a reading can take seconds: one read at a time (P-5130).
  // Retained behind Spend or a task, the page asks nothing and keeps its last reading.
  const route = useContext(RouteFrameContext);
  const active = () => route?.active() ?? true;
  const read = useView('balance_view', () => active() ? request() : null, { quiet: 2000, afterCurrent: true });
  const reply = createMemo<typeof read.data>(shown => active() ? read.data : shown ?? null);
  const overview = (): Overview | undefined => {
    const raw = reply()?.stageOne;
    if (!raw) return undefined;
    const weights = raw.weights?.length === 3 ? raw.weights as Weights : null;
    return {
      ...raw,
      weights,
      sharesActive: weights && raw.weightsChange?.setBy ? {
        setBy: raw.weightsChange.setBy, until: raw.weightsChange.until,
        restores: raw.weightsRestores?.length === 3 ? raw.weightsRestores as Weights : null,
      } : null,
      picks: (raw.starts ?? []).flatMap(start => {
        const kind = kinds.find(kind => kind === start.harness);
        if (!kind) return [];
        const drawn = kinds.find(kind => kind === start.drawn);
        if (drawn && start.override) {
          const why = start.reason && start.reason !== 'No eligible route' ? `${harnesses[drawn].label} could not start: ${start.reason}` : `${harnesses[drawn].label} could not start the task`;
          return [{ kind, reason: `0% share overridden · ${harnesses[kind].label} started because ${why}${why.endsWith('.') ? '' : '.'}` }];
        }
        return [{ kind, reason: drawn ? `Drawn ${harnesses[drawn].label} · ${start.reason ?? 'No eligible route'} · went to ${harnesses[kind].label}.` : undefined }];
      }),
      split: { now: raw.split.now, '24h': raw.split.h24, '7d': raw.split.d7 },
    };
  };
  // The end time of a zero share is the server's clock plus the duration: read it fresh, a cached snapshot may be old.
  const serverNow = async () => (await read.refresh()).serverNow;
  let receipt: string | undefined;
  const mutate = (change: Change, dryRun: boolean) => op('balance_set', {
    item: { kind: { accounts: 'subscription', computers: 'host', agents: 'harness' }[change.kind] as BalanceSetRequest['item']['kind'], id: change.id },
    preferenceScope: change.kind === 'agents' ? 'installation' : undefined,
    field: change.kind === 'agents' ? 'preference' : 'intake',
    value: change.value as BalanceSetRequest['value'], until: change.until ?? undefined, dryRun,
  });
  const amountMutation = async (change: AmountChange, dryRun: boolean) => {
    const { field, value } = change;
    return op('balance_set', {
      item: change.field === 'weights' ? { kind: 'installation', id: 'balancing' } : { kind: 'subscription', id: change.id },
      field, value, dryRun, until: change.field === 'weights' ? change.until : undefined,
    });
  };
  return <>
    <Show when={hasWorkOrigin()}><WorkReturn parent="/system" close={false} /></Show>
    <Show when={read.error}>{error => <ErrorBanner text={error()} onRetry={read.reload} />}</Show>
    <Show when={overview() != null} fallback={<Skeleton rows={5} />}>
      <BalancingStageOne data={overview()!} window={window()} setWindow={setWindow} clock={reply()?.serverNow ?? clock} now={serverNow}
        amounts={{
          preview: async change => {
            const result = await amountMutation(change, true);
            const moved = result.preview.length;
            return result.warning ?? (moved ? `${moved} queued ${moved === 1 ? 'route would change' : 'routes would change'}. Running work stays assigned.` : 'No queued routes would change. Running work stays assigned.');
          },
          apply: async change => {
            const response = await amountMutation(change, false);
            await read.reload();
            return response.changeId ?? '';
          },
          undo: async change => { await op('balance_undo', { change }); await read.reload(); },
        }}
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
