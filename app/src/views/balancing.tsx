import { createMemo, Show, useContext } from 'solid-js';
import { ErrorBanner, Skeleton, type AmountChange, harnesses, kinds, type Weights } from '../../../packages/ui/src/index.ts';
import { BalancingFrame, BalancingStageOne } from '../../../packages/ui/book/scenes/pages/system/balancing/scene.tsx';
import { clock, type Change, type Overview } from '../../../packages/ui/book/scenes/pages/system/balancing/fixture.ts';
import { roleChangeMessage, WhoWorks } from '../../../packages/ui/book/scenes/pages/system/balancing/who-works.tsx';
import { op, unknownOutcome } from '../api.ts';
import type { ModelClassDefinition } from '../../../contracts/generated/ops-definitions.ts';
import type { BalanceSetRequest } from '../../../contracts/generated/ops-people.ts';
import { hasWorkOrigin, RouteFrameContext, useLocation, useSearch } from '../router.ts';
import { useView } from '../store.ts';
import { WorkReturn } from '../work-return.tsx';
import { balanceSummary } from './balancing-summary.tsx';

export { balanceSummary };

export function Balancing() {
  const [, go] = useLocation();
  const search = useSearch();
  const request = () => ({ project: new URLSearchParams(search()).get('project') || undefined });
  // Executions change many times a second and a reading can take seconds: serialize background reads (P-5130).
  // Retained behind Spend or a task, the page asks nothing and keeps its last reading.
  const route = useContext(RouteFrameContext);
  const active = () => route?.active() ?? true;
  const roles = useView('balance_roles', () => active() ? request() : null, { quiet: 60_000, afterCurrent: true });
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
    };
  };
  // Relative durations use the server's clock. Manual changes and existing reset times need no clock read.
  const serverNow = async () => {
    const { serverNow: now } = await read.refresh({ allowQueuedChanges: true });
    if (!Number.isFinite(now)) throw new Error('The server time is unavailable.');
    return now;
  };
  let receipt: string | undefined;
  const mutate = (change: Change, dryRun: boolean) => op('balance_set', {
    item: { kind: { accounts: 'subscription', computers: 'host', agents: 'harness' }[change.kind] as BalanceSetRequest['item']['kind'], id: change.id },
    preferenceScope: change.kind === 'agents' ? 'installation' : undefined,
    field: change.kind === 'agents' ? 'preference' : 'intake',
    value: change.value as BalanceSetRequest['value'], until: change.until ?? undefined, dryRun,
  });
  const confirmWrite = async (write: () => Promise<string | null | undefined>) => {
    try {
      const warning = await write();
      // The mutation already has a receipt. A readback failure can only request another read.
      await read.refresh().catch(read.reload);
      return { warning };
    } catch (error) {
      if (!unknownOutcome(error)) throw error;
      receipt = undefined;
      await read.refresh().catch(read.reload);
      return { unconfirmed: true as const };
    }
  };
  const amountMutation = async (change: AmountChange, dryRun: boolean) => {
    const { field, value } = change;
    return op('balance_set', {
      item: change.field === 'weights' ? { kind: 'installation', id: 'balancing' } : { kind: 'subscription', id: change.id },
      field, value, dryRun, until: change.field === 'weights' ? change.until : undefined,
    });
  };
  const definition = (id: string, revision?: number) => op('definition_get', { kind: 'model-class', id, revision });
  const save = async (id: string, baseRevision: number, modelClass: ModelClassDefinition, message: string, restoreParent = false) => {
    await op('definition_save', { kind: 'model-class', id, baseRevision, content: { modelClass }, message, preserveDraft: true, restoreParent });
    await roles.refresh().catch(() => {});
  };
  async function saveOrder(id: string, revision: number, harness: string) {
    const current = await definition(id);
    const previous = current.content.modelClass;
    if (!previous || current.head !== revision) {
      roles.reload();
      throw new Error('The order changed. Close Change and open it again to see the current order.');
    }
    if (current.state !== 'synced') throw new Error('The current order must reach the repository before another change.');
    const first = previous.candidates.filter(c => c.harness === harness);
    if (!first.length || previous.candidates[0]?.harness === harness) throw new Error('Choose a reserve agent.');
    await save(id, revision, { ...previous, candidates: [...first, ...previous.candidates.filter(c => c.harness !== harness)] }, roleChangeMessage);
  }
  async function undoOrder(id: string, revision: number) {
    const latest = await definition(id);
    if (latest.head !== revision || latest.meta.message !== roleChangeMessage || !latest.meta.parent) {
      roles.reload();
      throw new Error('The order changed again. Open Change to select the order you want.');
    }
    const original = (await definition(id, latest.meta.parent)).content.modelClass;
    if (!original) throw new Error('The previous order is unavailable.');
    await save(id, revision, original, 'Restore the previous role order from Balancing', true);
  }
  return <>
    <Show when={hasWorkOrigin()}><WorkReturn parent="/system" close={false} /></Show>
    <BalancingFrame openSpend={opener => go('/system/spend', { retainSource: true, opener })}>
      <WhoWorks data={roles.error || roles.state !== 'current' ? null : roles.data} save={saveOrder} undo={undoOrder} />
      <Show when={roles.error}><ErrorBanner text="Could not read role orders and activity." onRetry={roles.reload} /></Show>
      <Show when={read.error}>{error => <ErrorBanner text={error()} onRetry={read.reload} />}</Show>
      <Show when={overview() != null} fallback={<Skeleton rows={5} />}>
        <BalancingStageOne data={overview()!} clock={reply()?.serverNow ?? clock} now={serverNow}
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
          apply={c => confirmWrite(async () => {
            const result = await mutate(c, false);
            receipt = result.changeId ?? undefined;
            return result.warning;
          })}
          undo={() => confirmWrite(async () => {
            if (receipt) await op('balance_undo', { change: receipt });
            receipt = undefined;
            return undefined;
          })} />
      </Show>
    </BalancingFrame>
  </>;
}
