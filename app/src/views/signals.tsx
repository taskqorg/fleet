import { createMemo, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { ProblemRow } from '../../../contracts/generated/ops.ts';
import { AgeChip, Disclosure, Icon } from '../../../packages/ui/src/index.ts';
import { useLocation } from '../router.ts';
import { problemPath } from './problem-signals.ts';

const phaseLabel = {
  stuck: 'Stuck', escalated: 'Escalated', new: 'New',
  working: 'Working', review: 'In review', watching: 'Watching', snoozed: 'Snoozed',
} satisfies Record<ProblemRow['phase'], string>;
const foreground = ['stuck', 'escalated', 'new'] as const;
const followUp = ['working', 'watching', 'review', 'snoozed'] as const;
const impacts = [
  ['regression', 'Regression'],
  ['no_progress', 'No progress'],
  ['no_access', 'No access'],
  ['unverified', 'Unverified'],
  ['unknown', 'Unclassified'],
] as const;
type Impact = typeof impacts[number][0];
type Signal = { problem: ProblemRow; task?: { code: string; title: string }; impact?: ProblemRow['impact'] };
type DisclosureMemory = { expanded: ReadonlySet<string>; onToggle: (key: string, open: boolean) => void };

function SignalLink(p: { href: string; returnKey?: string; children: JSX.Element }) {
  const [, go] = useLocation();
  return <a href={p.href} data-live-return={p.returnKey} onClick={e => {
    if (e.button !== 0 || e.metaKey || e.altKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    go(p.href, { retainSource: true, opener: e.currentTarget });
  }}>{p.children}</a>;
}

function SignalRows(p: DisclosureMemory & { rows: readonly Signal[]; offset: number }) {
  return <div class="live-signal-rows">
    <For each={p.rows} keyed={row => row.problem.id}>{row => {
      const problem = () => row().problem;
      const key = () => 'signal:' + problem().code;
      const subject = () => row().task?.title ?? row().impact?.subject;
      return <Disclosure open={p.expanded.has(key())} onToggle={open => p.onToggle(key(), open)}
        summary={<span class="live-signal-grid">
        <code>{problem().code}</code>
        <span>{[row().task?.code ?? subject(), row().impact?.symptom].filter(Boolean).join(' · ') || 'Details'}</span>
        <span data-phase={problem().phase}>{phaseLabel[problem().phase]}</span>
        <span><AgeChip t={Date.parse(problem().openedAt) - p.offset} /></span>
      </span>}>
        <div class="live-signal-detail">
          <div class="live-signal-facts">
            <span>{problem().ownerName ?? (problem().ownerBotId ? 'Owner unavailable' : 'No owner assigned')}</span>
            <Show when={row().task} keyed>{task =>
              <SignalLink href={'/tasks/' + encodeURIComponent(task.code)} returnKey={key() + ':task'}>{task.title === task.code ? task.code : `${task.code} · ${task.title}`}</SignalLink>
            }</Show>
            <SignalLink href={problemPath(problem().code)} returnKey={key() + ':problem'}>Open {problem().code}</SignalLink>
          </div>
          <Show when={row().impact && subject()}><p>{row().impact?.symptom}</p></Show>
          <Disclosure summary="Original report"><p>{problem().text}</p></Disclosure>
          <Show when={problem().note}><Disclosure summary="Latest note"><p>{problem().note}</p></Disclosure></Show>
        </div>
      </Disclosure>;
    }}</For>
  </div>;
}

export function Signals(p: DisclosureMemory & {
  rows: readonly ProblemRow[];
  tasks: ReadonlyMap<string, { code: string; title: string }>;
  loaded: boolean;
  kept: boolean;
  failed: boolean;
  partial: boolean;
  offset: number;
}) {
  const groups = createMemo(() => {
    const impact = new Map<Impact, Signal[]>();
    const background: Signal[] = [];
    const seen = new Set<string>();
    for (const problem of p.rows) {
      if (seen.has(problem.id)) continue;
      seen.add(problem.id);
      const taskId = (problem.data as { taskId?: unknown } | null)?.taskId;
      const resolved = problem.relatedTaskCode;
      const task = resolved ? (typeof taskId === 'string' ? p.tasks.get(taskId) : undefined) ?? { code: resolved, title: resolved } : undefined;
      const evidence = problem.impact;
      const row = { problem, task, impact: evidence };
      if (followUp.some(phase => phase === problem.phase)) {
        background.push(row);
        continue;
      }
      const kind = impacts.find(([key]) => key === evidence?.kind)?.[0] ?? 'unknown';
      const rows = impact.get(kind) ?? [];
      rows.push(row);
      impact.set(kind, rows);
    }
    const phaseIndex = (row: Signal) => foreground.findIndex(phase => phase === row.problem.phase);
    for (const rows of impact.values()) rows.sort((a, b) => phaseIndex(a) - phaseIndex(b));
    return { impact, background, count: seen.size };
  });
  const status = () => p.kept ? 'Last known problems · stale'
    : p.failed ? 'Problems unavailable' : !p.loaded ? 'Loading problems…'
    : p.partial ? 'Partial list' : undefined;

  return <section class="live-signals" aria-label="Problems">
    <div class="live-signals-head">
      <h2><SignalLink href="/system/problems">Problems <Show when={p.loaded && !p.kept && !p.partial}>
        <b class="mono">{groups().count}</b>
      </Show> <Icon name="external-link" /></SignalLink></h2>
      <span role="status">{status() ?? (groups().count ?
        `${groups().count - groups().background.length} flagged · ${groups().background.length} in follow-up` : 'No open problems in scope')}</span>
    </div>
    <Show when={groups().count}>
      <div class="live-signals-list">
        <For each={impacts}>{item => {
          const [kind, label] = item;
          const rows = () => groups().impact.get(kind) ?? [];
          const subjects = createMemo(() => new Map(rows().flatMap(row => row.task
            ? [[row.task.code, row.task.title] as const]
            : row.impact?.subject ? [[row.impact.subject, row.impact.subject] as const] : [])));
          const symptom = createMemo(() => new Set(rows().map(row => row.impact?.symptom)));
          return <Show when={rows().length}>
            <Disclosure open={p.expanded.has('impact:' + kind)} onToggle={open => p.onToggle('impact:' + kind, open)}
              summary={<span class="live-signal-grid live-signal-impact" data-impact={kind}>
              <span>{label}</span>
              <span>{subjects().size === 1 ? subjects().values().next().value : subjects().size > 1 ? `${subjects().size} affected objects` : '—'}</span>
              <span>{symptom().size === 1 ? [...symptom()][0] ?? 'Impact unknown' : kind === 'unverified' ? 'Proof missing' : 'See recorded symptoms'}</span>
              <span class="mono">{rows().length}</span>
            </span>}>
              <SignalRows rows={rows()} offset={p.offset} expanded={p.expanded} onToggle={p.onToggle} />
            </Disclosure>
          </Show>;
        }}</For>
        <Show when={groups().background.length}>
          <Disclosure open={p.expanded.has('impact:background')} onToggle={open => p.onToggle('impact:background', open)}
            summary={<span class="live-signal-followup">
            <For each={followUp}>{item => {
              const n = () => groups().background.filter(row => row.problem.phase === item).length;
              return <Show when={n()}><span>{phaseLabel[item]} <b class="mono">{n()}</b></span></Show>;
            }}</For>
          </span>}>
            <SignalRows rows={groups().background} offset={p.offset} expanded={p.expanded} onToggle={p.onToggle} />
          </Disclosure>
        </Show>
      </div>
    </Show>
  </section>;
}
