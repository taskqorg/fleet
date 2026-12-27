// System › Hosts cleanup diagnostics from the legacy inventory and cleanup telemetry.
import { createMemo, For, Show } from 'solid-js';
import { AgeChip, DetailSection, KvRow, ProblemRow, ShareBar, Sparkline, bytes, type SharePart } from '../../../packages/ui/src/index.ts';
import { useOp } from '../store.ts';
import type { HostRow } from '../../../contracts/generated/ops.ts';

// Why a worktree made outside Fleet stays (keepReason, go/executor/foreign_worktrees.go).
const KEPT: Record<string, [label: string, meta?: string]> = {
  recent: ['Used in the last 2 days', 'checked again every hour'], unknown: ['Could not be checked'],
  'ignored-files': ['Files that exist only there'], 'claude-session': ['Made by the Claude app'], changed: ['Unsaved changes'],
  unmerged: ['Not merged'], 'in-use': ['In use now'], locked: ['Locked in Git'], 'remove-failed': ['Git refused to remove it'],
};

const DAY_KEYS = ['sessions_worktree', 'sessions_other', 'run_tmp', 'tmp_owned', 'releases', 'harnesses', 'journal', 'candidates', 'spool'];

export function HostDisk(p: { host: HostRow; clockOffsetMs?: number }) {
  const disk = () => p.host.disk;
  const trend = useOp('telemetry_disk', () => (p.host.disk ? { host: p.host.id, days: 30 } : null), { quiet: 300_000 });
  const days = createMemo(() => (trend.data?.points ?? []).map(x => DAY_KEYS.reduce((s, k) => s + (x.values[k] ?? 0), 0)));
  const problems = useOp('problems_list', () => (p.host.disk ? { limit: 200 } : null), { quiet: 60_000 });
  const leftovers = createMemo(() => problems.data?.problems.find(x => x.cause === `problem:host:${p.host.id}:leftovers` && x.state === 'open'));
  const gb = (v: number | null | undefined) => bytes(v ?? 0).text;
  return <Show when={disk()}>{d => {
    const k = () => d().disk;
    const growth = () => { const v = days(); return v.length >= 2 ? v[v.length - 1] - v[v.length - 2] : null; };
    const left = () => (d().teardown ?? 0) + (d().unknown ?? 0);
    const freed = (): SharePart[] => {
      const f = trend.data?.freed;
      return f ? ([{ label: 'Builds', v: f.builds, tone: 'd1' }, { label: 'Old conversations', v: f.conversations, tone: 'd2' },
        { label: 'Other', v: f.other, tone: 'd3' }] satisfies SharePart[]).filter(x => x.v > 0) : [];
    };
    const kept = () => Object.entries(trend.data?.kept ?? {}).sort((a, b) => b[1] - a[1]);
    const num = (v: number | string) => <span class="num">{v}</span>;
    return <><Show when={left() > 0 || leftovers() || days().length > 1}><DetailSection title="Cleanup inventory" action={<AgeChip t={d().at} clockOffsetMs={p.clockOffsetMs} />}>
      <Show when={days().length > 1}><div class="disk-head">
        <Show when={growth() != null && growth()! > 0}>
          <span class="disk-figure attention"><b>+{gb(growth())}</b> <span class="muted">in 24 h</span></span>
        </Show>
        <span class="muted">Last 30 days</span>
        <Sparkline values={days()} label="Cleanup inventory, daily maximum, last 30 days" alertFrom={growth() != null && growth()! > 0 ? days().length - 1 : undefined} />
      </div></Show>
      <Show when={left() > 0 || leftovers()}>
        <ProblemRow title={`Leftovers: ${left()} worktrees nothing needs, ${gb(d().leftoverBytes)}`} severity="warning" actions={[]} code={`problem:host:${p.host.id}:leftovers`}
          facts={leftovers() ? <span class="muted">owned by {leftovers()!.ownerName ?? 'no bot'}</span> : <span class="muted">removed by the next inventory</span>} />
      </Show>
    </DetailSection></Show>
    <Show when={trend.data?.freed}>
      <DetailSection title="Freed in 24 h" action={<b class="num">{gb(freed().reduce((s, x) => s + x.v, 0))}</b>}>
        <ShareBar label="Freed in 24 hours by kind" parts={freed()} value={v => bytes(v).text} />
      </DetailSection>
    </Show>
    <Show when={k().projectGoCache != null || k().other != null || kept().length}>
      <DetailSection title="Kept">
        <Show when={k().projectGoCache != null}><KvRow label="Build cache" meta="makes builds fast" value={num(gb(k().projectGoCache))} /></Show>
        <Show when={k().other != null && k().projectGoCache != null}><KvRow label="Everything else" meta="not Fleet's" value={num(gb(k().other))} /></Show>
        <Show when={kept().length}>
          <h4 class="disk-sub">Worktrees made outside Fleet</h4>
          <For each={kept()}>{([reason, n]) => <KvRow label={KEPT[reason]?.[0] ?? reason} meta={KEPT[reason]?.[1]} value={num(n)} />}</For>
        </Show>
      </DetailSection>
    </Show></>;
  }}</Show>;
}
