import { createMemo, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { ProblemRow } from '../../../contracts/generated/ops.ts';
import { AgeChip, Disclosure, Icon, StateDot } from '../../../packages/ui/src/index.ts';
import { useLocation } from '../router.ts';
import { problemPath } from './problem-signals.ts';

const phaseLabel = {
  stuck: 'Stuck', escalated: 'Escalated', new: 'New',
  working: 'Working', review: 'In review', watching: 'Watching', snoozed: 'Snoozed',
} satisfies Record<ProblemRow['phase'], string>;
const foreground = ['stuck', 'escalated', 'new'] as const;
const unclassifiedImpact = ['unknown', 'Reported problem'] as const;
const impacts = [
  ['regression', 'Regression'],
  ['no_progress', 'No progress'],
  ['no_access', 'No access'],
  ['unverified', 'Unverified'],
  unclassifiedImpact,
] as const;
type Impact = typeof impacts[number][0];
type Signal = { problem: ProblemRow; taskId?: string; task?: { code: string; title: string }; impact?: ProblemRow['impact'] };
type ImpactGroup = { key: string; kind: Impact; label: string; rows: Signal[] };
type Decision = { eligibility: string; code?: string };
type DisclosureMemory = { expanded: ReadonlySet<string>; onToggle: (key: string, open: boolean) => void };

function problemCategory(row: ProblemRow) {
  if (row.impact) return impacts.find(([kind]) => kind === row.impact?.kind)?.[1] ?? unclassifiedImpact[1];
  if (row.cause.startsWith('route:')) return 'Runner route';
  if (row.source === 'agent-gaps') return 'Agent capability';
  if (row.targetKind === 'host') return 'Host health';
  if (row.targetKind === 'task' || row.lifecycle === 'workflow_blocker') return 'Work blocked';
  return unclassifiedImpact[1];
}

function problemTitle(row: ProblemRow) {
  const report = (row.impact?.symptom || row.text).split('\n')[0].trim();
  const title = row.cause ? report.replaceAll(row.cause, problemCategory(row)) : report;
  return title && !/^[\w-]+(?::[^\s]+)+$/.test(title) ? title : problemCategory(row);
}

function repeatLabel(row: ProblemRow) {
  const repeat = row.measuredRepeat;
  return repeat && repeat.count > 1 && repeat.unit && repeat.window
    ? `×${repeat.count} ${repeat.unit} in ${repeat.window}` : undefined;
}

function SignalLink(p: { href: string; returnKey?: string; children: JSX.Element }) {
  const [, go] = useLocation();
  return <a href={p.href} data-live-return={p.returnKey} onClick={e => {
    if (e.button !== 0 || e.metaKey || e.altKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    go(p.href, { retainSource: true, opener: e.currentTarget });
  }}>{p.children}</a>;
}

function SignalRows(p: DisclosureMemory & { rows: readonly Signal[]; offset: number; decisions?: ReadonlyMap<string, Decision> }) {
  return <div class="live-signal-rows">
    <For each={p.rows} keyed={row => row.problem.id}>{row => {
      const problem = () => row().problem;
      const key = () => 'signal:' + problem().code;
      const subject = () => row().task?.title ?? row().impact?.subject;
      return <Disclosure open={p.expanded.has(key())} onToggle={open => p.onToggle(key(), open)}
        summary={<span class="live-signal-grid">
        <code>{problem().code}</code>
        <span>{[row().task?.code ?? subject(), problemTitle(problem())].filter(Boolean).join(' · ')}</span>
        <span data-phase={problem().phase}>{phaseLabel[problem().phase]}</span>
        <span><AgeChip t={Date.parse(problem().openedAt) - p.offset} /></span>
      </span>}>
        <div class="live-signal-detail">
          <div class="live-signal-facts">
            <Show when={problem().questionId && p.decisions?.get(problem().questionId!)?.code} keyed>{code =>
              <SignalLink href={'/questions/' + encodeURIComponent(code)} returnKey={key() + ':decision'}>Open decision</SignalLink>
            }</Show>
            <Show when={repeatLabel(problem())}><span class="mono">{repeatLabel(problem())}</span></Show>
            <span>{problem().ownerName ?? (problem().ownerBotId ? 'Owner unavailable' : 'No owner assigned')}</span>
            <Show when={row().task} keyed>{task =>
              <SignalLink href={'/tasks/' + encodeURIComponent(task.code)} returnKey={key() + ':task'}>{task.title === task.code ? task.code : `${task.code} · ${task.title}`}</SignalLink>
            }</Show>
            <Show when={problem().trackedTaskCode !== row().task?.code && problem().trackedTaskCode} keyed>{code =>
              <SignalLink href={'/tasks/' + encodeURIComponent(code)} returnKey={key() + ':tracked-task'}>Tracked by {code}</SignalLink>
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
  outsideRows?: readonly ProblemRow[];
  decisions?: ReadonlyMap<string, Decision>;
  tasks: ReadonlyMap<string, { code: string; title: string }>;
  loaded: boolean;
  kept: boolean;
  failed: boolean;
  partial: boolean;
  offset: number;
  groupOpen: (key: string) => boolean;
  onGroupToggle: (key: string, open: boolean) => void;
}) {
  const bucket = (row: ProblemRow) => row.phase !== 'snoozed' && !row.linkedQuestionClosed && row.questionId && p.decisions?.get(row.questionId)?.eligibility === 'eligible'
    ? 'needs' : row.phase === 'stuck' || row.phase === 'new' && row.impact?.kind === 'regression' ? 'failing' : 'tracking';
  const groups = createMemo(() => {
    const active: Signal[] = [];
    const background: Signal[] = [];
    const needs: Signal[] = [];
    const seen = new Set<string>();
    for (const problem of p.rows) {
      if (seen.has(problem.id)) continue;
      seen.add(problem.id);
      const resolved = problem.relatedTaskCode;
      const reportedId = (problem.data as { taskId?: unknown } | null)?.taskId;
      const taskId = resolved && typeof reportedId === 'string' && reportedId ? reportedId : undefined;
      const task = resolved ? (taskId ? p.tasks.get(taskId) : undefined) ?? { code: resolved, title: resolved } : undefined;
      const row = { problem, taskId, task, impact: problem.impact };
      if (bucket(problem) === 'needs') { needs.push(row); continue; }
      if (bucket(problem) === 'tracking') {
        background.push(row);
        continue;
      }
      active.push(row);
    }
    const noProgressTasks = new Set(active.flatMap(row =>
      row.impact?.kind === 'no_progress' && row.taskId ? [row.taskId] : []));
    const impact = new Map<string, ImpactGroup>();
    for (const row of active) {
      const ownKind = row.impact?.kind;
      const joinProgress = ownKind === 'unverified' && row.taskId && noProgressTasks.has(row.taskId);
      const [kind, label] = impacts.find(([key]) => key === (joinProgress ? 'no_progress' : ownKind)) ?? unclassifiedImpact;
      const key = kind === 'no_progress' && row.taskId ? `${kind}:${row.taskId}` : kind;
      const group = impact.get(key) ?? { key, kind, label, rows: [] };
      group.rows.push(row);
      impact.set(key, group);
    }
    const phaseIndex = (row: Signal) => foreground.findIndex(phase => phase === row.problem.phase);
    for (const group of impact.values()) group.rows.sort((a, b) => phaseIndex(a) - phaseIndex(b));
    const kindIndex = (group: ImpactGroup) => group.kind === 'unknown' ? -1 : impacts.findIndex(([kind]) => kind === group.kind);
    return { impact: [...impact.values()].sort((a, b) => kindIndex(a) - kindIndex(b)), background, needs, count: seen.size };
  });
  const status = () => p.kept ? (p.partial ? 'Last known problems · stale · partial' : 'Last known problems · stale')
    : p.failed ? 'Problems unavailable' : !p.loaded ? 'Loading problems…'
    : p.partial ? 'Partial list' : undefined;

  const confirmed = () => p.loaded && !p.kept && !p.partial && !p.failed;
  const eligibilityKnown = (rows: readonly ProblemRow[]) => rows.every(row => {
    if (!row.questionId || row.linkedQuestionClosed || row.phase === 'snoozed') return true;
    const state = p.decisions?.get(row.questionId)?.eligibility;
    return state && state !== 'unknown' && state !== 'unavailable';
  });
  const scopedKnown = () => confirmed() && eligibilityKnown(p.rows);
  const workingAndWatchingKnown = () => confirmed() && eligibilityKnown(
    p.rows.filter(row => row.phase === 'working' || row.phase === 'watching'));
  const outsideBuckets = createMemo(() => {
    if (!p.outsideRows || !eligibilityKnown(p.outsideRows)) return;
    const counts = { needs: 0, failing: 0, tracking: 0 };
    for (const row of new Map(p.outsideRows.map(row => [row.id, row])).values()) counts[bucket(row)]++;
    return counts;
  });
  const groupPanel = (id: 'needs' | 'failing' | 'tracking', label: string, count: () => number, children: () => JSX.Element) => {
    const key = 'live-problems-' + id;
    const known = scopedKnown;
    const outside = () => outsideBuckets()?.[id];
    const lead = () => p.rows.find(row => bucket(row) === id);
    const tone = () => known() && count() > 0 && id !== 'tracking' ? id === 'needs' ? 'attention' : 'danger' : undefined;
    return <Disclosure open={p.groupOpen(key)} onToggle={open => p.onGroupToggle(key, open)}
      summary={<span class="live-signal-bucket" data-tone={tone()}>
        <span class="live-signal-label">
          <Show when={tone()}><span aria-hidden="true"><StateDot state={id === 'needs' ? 'waiting' : 'failed'} bare /></span></Show>
          <span>{label}</span><b class="mono" aria-label={known() ? undefined : 'Total unconfirmed'}>{known() ? count() : '–'}</b>
        </span>
        <Show when={id !== 'tracking' && lead()} keyed>{row =>
          <span class="live-signal-example"><span class="live-signal-preview">{problemTitle(row)}</span>
            <Show when={repeatLabel(row)}><small class="muted mono">{repeatLabel(row)}</small></Show>
          </span>}
        </Show>
        <Show when={id === 'tracking' && workingAndWatchingKnown()}>
          <span class="live-signal-preview muted">Working {groups().background.filter(row => row.problem.phase === 'working').length}
            {' · '}Watching {groups().background.filter(row => row.problem.phase === 'watching').length}</span>
        </Show>
        <Show when={outside()}><span class="muted">{outside()} outside</span></Show>
      </span>}>
      <Show when={count()} fallback={<p class="muted">{known() ? 'No open Problems in this group.' : 'Total unconfirmed.'}</p>}>
        {children()}
      </Show>
    </Disclosure>;
  };

  return <section class="live-signals" aria-label="Problems">
    <div class="live-signals-head">
      <h2><SignalLink href="/system/problems">Problems <Icon name="external-link" /></SignalLink></h2>
      <Show when={status()}><span role="status">{status()}</span></Show>
    </div>
    <div class="live-signals-list">
      {groupPanel('needs', 'Needs you', () => groups().needs.length, () =>
        <SignalRows rows={groups().needs} offset={p.offset} expanded={p.expanded} onToggle={p.onToggle} decisions={p.decisions} />)}
      {groupPanel('failing', 'Stuck / Failing', () => groups().count - groups().background.length - groups().needs.length, () =>
        <div>
        <For each={groups().impact} keyed={group => group.key}>{group => {
          const rows = () => group().rows;
          const subjects = createMemo(() => new Map(rows().flatMap(row => row.task
            ? [[row.task.code, row.task.title] as const]
            : row.impact?.subject ? [[row.impact.subject, row.impact.subject] as const] : [])));
          const fact = createMemo(() => {
            const kind = group().kind;
            const symptoms = new Set(rows().flatMap(row => row.impact?.kind === kind ? [row.impact.symptom] : []));
            return symptoms.size === 1 ? symptoms.values().next().value : kind === 'unverified' ? 'Proof missing' : 'See recorded symptoms';
          });
          const key = () => 'impact:' + group().key;
          const details = () => <SignalRows rows={rows()} offset={p.offset} expanded={p.expanded} onToggle={p.onToggle} />;
          return <Show when={group().kind !== 'unknown'} fallback={
            <ul class="live-signal-direct">
              <For each={rows()} keyed={row => row.problem.id}>{row => {
                const problem = () => row().problem;
                return <li>
                  <div class="live-signal-direct-title">
                    <code title={phaseLabel[problem().phase]}>{problem().code}</code>
                    <SignalLink href={problemPath(problem().code)} returnKey={'signal:' + problem().code + ':problem'}>
                      {problemTitle(problem())}
                    </SignalLink>
                  </div>
                  <div class="live-signal-direct-facts">
                    <span>{problemCategory(problem())}</span>
                    <Show when={problem().ownerName}><span>{problem().ownerName}</span></Show>
                    <Show when={repeatLabel(problem())}><span class="mono">{repeatLabel(problem())}</span></Show>
                    <AgeChip t={Date.parse(problem().openedAt) - p.offset} />
                  </div>
                </li>;
              }}</For>
            </ul>
          }>
            <Disclosure open={p.expanded.has(key())} onToggle={open => p.onToggle(key(), open)}
              summary={<span class="live-signal-grid live-signal-impact" data-impact={group().kind}>
              <span>{group().label}</span>
              <span>{subjects().size === 1 ? subjects().values().next().value : subjects().size > 1 ? `${subjects().size} affected objects` : '—'}</span>
              <span>{fact()}</span>
              <span class="mono">{rows().length}</span>
            </span>}>
              {details()}
            </Disclosure>
          </Show>;
        }}</For>
        </div>)}
      {groupPanel('tracking', 'Handled by bots', () => groups().background.length, () =>
        <SignalRows rows={groups().background} offset={p.offset} expanded={p.expanded} onToggle={p.onToggle} />)}
    </div>
  </section>;
}
