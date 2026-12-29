import { createMemo, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { ProblemRow } from '../../../contracts/generated/ops.ts';
import { Disclosure, Icon, LiveChevron, utcClock, utcDayLabel } from '../../../packages/ui/src/index.ts';
import { useLocation } from '../router.ts';
import { problemConfirmedActionLabel, problemNextStepLabel } from './problem-responsibility.ts';
import { problemPath } from './problem-signals.ts';

const phaseLabel = {
  stuck: 'Stuck', escalated: 'Escalated', new: 'New',
  working: 'Working', review: 'In review', watching: 'Watching', snoozed: 'Snoozed',
} satisfies Record<ProblemRow['phase'], string>;
const impacts = [
  ['regression', 'Regression'],
  ['no_progress', 'No progress'],
  ['no_access', 'No access'],
  ['unverified', 'Unverified'],
  ['unknown', 'Reported problem'],
] as const;

type Signal = { problem: ProblemRow; taskId?: string; task?: { code: string; title: string }; impact?: ProblemRow['impact']; linkedDecision?: Decision };
type Decision = { eligibility?: string; code?: string; taskId?: string };
type DisclosureMemory = { expanded: ReadonlySet<string>; onToggle: (key: string, open: boolean) => void };

function problemCategory(row: ProblemRow) {
  if (row.impact) return impacts.find(([kind]) => kind === row.impact?.kind)?.[1] ?? 'Reported problem';
  if (row.cause.startsWith('route:')) return 'Runner route';
  if (row.source === 'agent-gaps') return 'Agent capability';
  if (row.targetKind === 'host') return 'Host health';
  if (row.targetKind === 'task' || row.lifecycle === 'workflow_blocker') return 'Work blocked';
  return 'Reported problem';
}

function problemTitle(row: ProblemRow) {
  const seen = row.impact?.symptom ? undefined : row.observation;
  if (seen) {
    const project = (row.data as { bugsinkProject?: unknown } | null)?.bugsinkProject;
    return [typeof project === 'string' && project, seen.operation, seen.codes.join(' / ')].filter(Boolean).join(' · ');
  }
  const raw = (row.impact?.symptom || row.text).split('\n')[0].trim();
  const bugsinkReopen = raw.match(/^Reopened: this error issue was closed here as [\w-]+, but it is still unresolved(?: in Bugsink project (\S+))?/i);
  if (bugsinkReopen) {
    return bugsinkReopen[1] ? `${bugsinkReopen[1]} · reopened error` : 'Reopened error';
  }
  const title = row.cause ? raw.replaceAll(row.cause, problemCategory(row)) : raw;
  return title && !/^[\w-]+(?::[^\s]+)+$/.test(title) ? title : problemCategory(row);
}

function questionTitle(row: Signal) {
  let t = problemTitle(row.problem).replace(/^T-[A-Z0-9]+-\d+\s*[·:-]?\s*/, '');
  if (/^(?:github:|gitlab:|https?:\/\/)/i.test(t) && row.task?.title && row.task.title !== row.task.code) {
    t = row.task.title;
  }
  return t;
}

function repeatLabel(row: ProblemRow) {
  const repeat = row.measuredRepeat;
  if (repeat && repeat.count > 1 && repeat.unit && repeat.window) {
    return `×${repeat.count} ${repeat.unit} in ${repeat.window}`;
  }
  if ((row.reopened ?? 0) > 0) return `Reopened ×${row.reopened}`;
  if ((row.recurrenceCount ?? 0) > 1) return `×${row.recurrenceCount}`;
  return undefined;
}

function linkedQuestionRef(row: ProblemRow): string | undefined {
  const exit = row.responsibility?.exits?.find(e => (e.kind === 'question' || e.kind === 'owner_question') && e.ref);
  return exit?.ref || undefined;
}

function formatDayTime(iso: string | null | undefined) {
  if (!iso) return '';
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return '';
  return `${utcDayLabel(new Date(ms))} · ${utcClock(ms)}`;
}

function formatShortDate(iso: string | null | undefined) {
  if (!iso) return '';
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return '';
  return utcDayLabel(new Date(ms));
}

// waitEnd: the date on which a watch or a snooze ends by itself, as label and value; undefined when neither runs.
function waitEnd(row: ProblemRow): [string, string] | undefined {
  const exit = row.responsibility?.exits?.find(e => e.kind === 'watch' || e.kind === 'snooze');
  const day = formatShortDate(exit?.deadline);
  if (exit?.kind === 'snooze') return day ? ['Snooze ends', day] : ['Snoozed', 'until cleared'];
  return day ? ['Watch until', day] : undefined;
}

// WaitLine and ReturnEnd: when a watch, a snooze or a coordinator hold ends, the same on every Problem card.
function WaitLine(p: { row: ProblemRow }) {
  return <Show when={waitEnd(p.row)} keyed>{end => <div class="av-line info"><span>{end[0]}</span><span>{end[1]}</span></div>}</Show>;
}

function ReturnEnd(p: { row: ProblemRow; owner: string }) {
  return <Show when={p.row.responsibility?.exits?.some(e => e.kind === 'give_back')}>
    <span class="ic" aria-hidden="true"><Icon name="undo-2" /></span>
    <span>Ends on return to {p.owner}</span>
    {' · '}
  </Show>;
}

function firstNoteLine(note: string | null | undefined) {
  if (!note) return '';
  return note.split('\n')[0].trim();
}

function SignalLink(p: { href: string; returnKey?: string; children: JSX.Element }) {
  const [, go] = useLocation();
  return <a href={p.href} data-live-return={p.returnKey} onClick={e => {
    if (e.button !== 0 || e.metaKey || e.altKey || e.ctrlKey || e.shiftKey) return;
    e.preventDefault();
    go(p.href, { retainSource: true, opener: e.currentTarget });
  }}>{p.children}</a>;
}

function SignalChildRow(p: DisclosureMemory & {
  row: Signal;
  decisions?: ReadonlyMap<string, Decision>;
  kind: 'question' | 'other';
  confirmed: boolean;
}) {
  const problem = () => p.row.problem;
  const key = () => 'signal:' + problem().code;
  const owner = () => problem().ownerName ?? (problem().ownerBotId ? 'Owner' : 'System');
  const decision = () => p.row.linkedDecision ?? (problem().questionId ? p.decisions?.get(problem().questionId!) : undefined);
  const next = () => problemNextStepLabel(problem(), p.confirmed);
  const wait = () => waitEnd(problem());
  const endText = () => {
    if (p.kind === 'question') {
      return decision()?.eligibility === 'eligible'
        ? <span class="ask">Answer · {owner()}</span>
        : <span>Awaiting answer</span>;
    }
    // The date stands for the next step only while nobody is to act before it.
    const end = wait();
    if (end && (problem().phase === 'snoozed' || problem().responsibility?.next === 'observation')) return <span>{end.join(' ')}</span>;
    return <span class="turn">Next · {next()}</span>;
  };
  const label = () => {
    const code = p.row.task?.code;
    const title = problemTitle(problem());
    return code && !title.startsWith(code) ? `${code} · ${title}` : title;
  };
  const ts = () => problem().phaseAt || problem().openedAt;

  return <Disclosure cls="unit child" open={p.expanded.has(key())} onToggle={open => p.onToggle(key(), open)}
    summary={<><LiveChevron />
      <span><code class="ref">{problem().code}</code> {label()}</span>
      <span class="end">{endText()}</span>
    </>}>
    <div class="contents">
      <div class="lead">
        <Show when={decision()?.code} keyed>{code =>
          <span class="ticket"><span class="ic" aria-hidden="true"><Icon name="message-circle-question" /></span>
            <SignalLink href={'/questions/' + encodeURIComponent(code)} returnKey={key() + ':decision'}>{code}</SignalLink>
          </span>
        }</Show>
        <span class="route">{owner()}<span class="ic" aria-hidden="true"><Icon name="arrow-right" /></span>{next()}</span>
        <Show when={p.row.task} keyed>{task =>
          <SignalLink href={'/tasks/' + encodeURIComponent(task.code)} returnKey={key() + ':task'}>{task.code}</SignalLink>
        }</Show>
        <Show when={problem().trackedTaskCode && problem().trackedTaskCode !== p.row.task?.code} keyed>{code =>
          <SignalLink href={'/tasks/' + encodeURIComponent(code)} returnKey={key() + ':tracked-task'}>{code}</SignalLink>
        }</Show>
        <Show when={ts()}><time datetime={ts()}>{formatDayTime(ts())}</time></Show>
      </div>
    </div>
    <div class="av-line info"><span>Last action</span><span>{problemConfirmedActionLabel(problem(), p.confirmed)}</span></div>
    <WaitLine row={problem()} />
    <div class="low">
      <Disclosure cls="unit" summary={<><LiveChevron /><span>Report excerpt</span><span class="end" /></>}>
        <p class="excerpt">{problem().text}</p>
      </Disclosure>
      <Show when={problem().note}>
        <Disclosure cls="unit" summary={<><LiveChevron /><span>Latest note</span><span class="end" /></>}>
          <p class="excerpt">{problem().note}</p>
        </Disclosure>
      </Show>
      <span class="return">
        <ReturnEnd row={problem()} owner={owner()} />
        <SignalLink href={problemPath(problem().code)} returnKey={key() + ':problem'}>{problem().code}</SignalLink>
      </span>
    </div>
  </Disclosure>;
}

// StuckCard reads its row: an open Live page then shows each change of the Problem (Next, Last action, the end of a hold).
function StuckCard(p: DisclosureMemory & { row: Signal; confirmed: boolean }) {
  const problem = () => p.row.problem;
  const key = () => 'signal:' + problem().code;
  const owner = () => problem().ownerName ?? (problem().ownerBotId ? 'Owner' : 'System');
  const next = () => problemNextStepLabel(problem(), p.confirmed);
  const tracked = () => problem().trackedTaskCode
    || problem().work?.match(/^\s*(T-[A-Z0-9]+-\d+)\b/)?.[1]
    || p.row.task?.code;
  const nextStep = () => {
    const workLine = firstNoteLine(problem().work)
      .replace(/^T-[A-Z0-9]+-\d+\s*(?:[·:-]\s*)?/, '')
      .replace(/https?:\/\/\S+/g, '')
      .trim();
    const seen = problem().observation;
    const change = problem().workChange;
    const observed = seen && [`Events ${formatShortDate(seen.observedOn)}`, change && `${change.kind} ${change.kind === 'MR' ? '!' : '#'}${change.number}`].filter(Boolean).join(' · ');
    return workLine || observed || (tracked() ? 'Open tracked task' : '');
  };
  return <>
    <Disclosure cls="unit incident" open={p.expanded.has(key())} onToggle={open => p.onToggle(key(), open)}
      summary={<><LiveChevron />
        <span><b class="hot">{problem().phase === 'stuck' ? 'Stuck' : phaseLabel[problem().phase]}</b>{'\u3000'}{problemTitle(problem())}</span>
        <span class="end"><span class="next">Next · {next()}</span></span>
      </>}>
      <div class="contents">
        <div class="lead">
          <span class="route">{owner()}<span class="ic" aria-hidden="true"><Icon name="arrow-right" /></span>{next()}</span>
          <Show when={p.row.task} keyed>{task =>
            <SignalLink href={'/tasks/' + encodeURIComponent(task.code)} returnKey={key() + ':task'}>{task.code}</SignalLink>
          }</Show>
          <Show when={tracked() !== p.row.task?.code && tracked()} keyed>{code =>
            <SignalLink href={'/tasks/' + encodeURIComponent(code)} returnKey={key() + ':tracked-task'}>{code}</SignalLink>
          }</Show>
          <time datetime={problem().openedAt}>{formatDayTime(problem().openedAt)}</time>
        </div>
      </div>
      <div class="av-line info"><span>Last action</span><span>{problemConfirmedActionLabel(problem(), p.confirmed)}</span></div>
      <WaitLine row={problem()} />
      <div class="low">
        <Disclosure cls="unit" summary={<><LiveChevron /><span>Report excerpt</span><span class="end" /></>}>
          <p class="excerpt">{problem().text}</p>
        </Disclosure>
        <Show when={problem().note}>
          <Disclosure cls="unit" summary={<><LiveChevron /><span>Latest note</span><span class="end" /></>}>
            <p class="excerpt">{problem().note}</p>
          </Disclosure>
        </Show>
        <span class="return">
          <ReturnEnd row={problem()} owner={owner()} />
          <SignalLink href={problemPath(problem().code)} returnKey={key() + ':problem'}>Open {problem().code}</SignalLink>
        </span>
      </div>
    </Disclosure>
    <Show when={nextStep() || tracked()}>
      <div class="av-line info content-next-step">
        <span>{nextStep()}</span>
        <Show when={tracked()} keyed>{code =>
          <SignalLink href={'/tasks/' + encodeURIComponent(code)} returnKey={key() + ':tracked'}>{code}</SignalLink>
        }</Show>
      </div>
    </Show>
    <div class="av-line info context">
      <span>{[problem().code, repeatLabel(problem())].filter(Boolean).join(' · ')}</span>
      <span>{formatShortDate(problem().openedAt)}</span>
    </div>
  </>;
}

export function Signals(p: DisclosureMemory & {
  rows: readonly ProblemRow[];
  outsideRows?: readonly ProblemRow[];
  decisions?: ReadonlyMap<string, Decision>;
  decisionsByCode?: ReadonlyMap<string, Decision>;
  tasks: ReadonlyMap<string, { code: string; title: string }>;
  loaded: boolean;
  kept: boolean;
  failed: boolean;
  partial: boolean;
  offset: number;
  groupOpen: (key: string) => boolean;
  onGroupToggle: (key: string, open: boolean) => void;
}) {
  const lookupDecision = (row: ProblemRow): Decision | undefined => {
    if (row.phase === 'snoozed' || row.linkedQuestionClosed) return undefined;
    if (row.questionId) return p.decisions?.get(row.questionId);
    const qRef = linkedQuestionRef(row);
    if (qRef) return p.decisionsByCode?.get(qRef);
    return undefined;
  };
  const linkedDecision = (row: ProblemRow): Decision | undefined => {
    const d = lookupDecision(row);
    return d?.eligibility === 'eligible' ? d : undefined;
  };
  const bucket = (row: ProblemRow) =>
    linkedDecision(row)
      ? 'needs'
      : row.phase === 'stuck' || (row.phase === 'new' && row.impact?.kind === 'regression')
        ? 'failing'
        : 'tracking';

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
      const row: Signal = { problem, taskId, task, impact: problem.impact, linkedDecision: linkedDecision(problem) };
      const b = bucket(problem);
      if (b === 'needs') needs.push(row);
      else if (b === 'failing') active.push(row);
      else background.push(row);
    }
    const working = background.filter(r => r.problem.phase !== 'watching' && r.problem.phase !== 'snoozed');
    const watching = background.filter(r => r.problem.phase === 'watching' || r.problem.phase === 'snoozed');
    return { active, background, working, watching, needs, count: seen.size };
  });

  const status = () => p.kept ? (p.partial ? 'Last known problems · stale · partial' : 'Last known problems · stale')
    : p.failed ? 'Problems unavailable' : !p.loaded ? 'Loading problems…'
    : p.partial ? 'Partial list' : undefined;

  const confirmed = () => p.loaded && !p.kept && !p.partial && !p.failed;
  const eligibilityKnown = (rows: readonly ProblemRow[]) => rows.every(row => {
    if (row.linkedQuestionClosed || row.phase === 'snoozed') return true;
    const hasQuestionLink = Boolean(row.questionId || linkedQuestionRef(row));
    if (!hasQuestionLink) return true;
    const state = lookupDecision(row)?.eligibility;
    return !!state && state !== 'unknown' && state !== 'unavailable';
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

  const otherSummary = () => {
    const parts: string[] = [];
    if (workingAndWatchingKnown()) {
      if (groups().working.length) parts.push(`Coordinator ${groups().working.length}`);
      if (groups().watching.length) parts.push(`Watching ${groups().watching.length}`);
    }
    const outside = outsideBuckets()?.tracking;
    if (outside) parts.push(`${outside} outside`);
    return parts.join(' · ');
  };

  return <section class="live-signals" aria-label="Problems">
    <div class="live-signals-head">
      <h2><SignalLink href="/system/problems">Problems <Icon name="external-link" /></SignalLink></h2>
      <Show when={status()}><span role="status">{status()}</span></Show>
    </div>
    <div class="live-signals-list">
      <Show when={groups().needs.length || outsideBuckets()?.needs || !scopedKnown()}>
        <Disclosure cls="unit bots" open={p.groupOpen('live-problems-needs')} onToggle={open => p.onGroupToggle('live-problems-needs', open)}
          summary={<><LiveChevron />
            <span><span class={groups().needs.length ? 'ask' : undefined}>Open questions</span> <span class="mono ref">{scopedKnown() ? groups().needs.length : '–'}</span></span>
            <span class="end question-preview">
              <For each={groups().needs.slice(0, 2)} keyed={r => r.problem.id}>{row => <span>{row().problem.topic ?? questionTitle(row())}</span>}</For>
              <Show when={outsideBuckets()?.needs}>{count => <span class="outside">{count()} outside</span>}</Show>
            </span>
          </>}>
          <Show when={groups().needs.length} fallback={<p class="info">{scopedKnown() ? 'No open questions.' : 'Total unconfirmed.'}</p>}>
            <For each={groups().needs} keyed={r => r.problem.id}>{row =>
              <SignalChildRow row={row()} decisions={p.decisions} expanded={p.expanded} onToggle={p.onToggle} kind="question" confirmed={confirmed()} />
            }</For>
          </Show>
        </Disclosure>
      </Show>

      <Show when={groups().active.length > 0} fallback={
        <Show when={outsideBuckets()?.failing}>
          <div class="av-line info"><span>Stuck</span><span class="mono">{outsideBuckets()?.failing} outside</span></div>
        </Show>
      }>
        <For each={groups().active.slice(0, 3)} keyed={r => r.problem.id}>{row =>
          <StuckCard row={row()} expanded={p.expanded} onToggle={p.onToggle} confirmed={confirmed()} />
        }</For>
        <Show when={groups().active.length > 3}>
          <Disclosure cls="unit bots" open={p.groupOpen('live-problems-failing')} onToggle={open => p.onGroupToggle('live-problems-failing', open)}
            summary={<><LiveChevron /><span>More stuck <span class="mono ref">{groups().active.length - 3}</span></span><span class="end" /></>}>
            <For each={groups().active.slice(3)} keyed={r => r.problem.id}>{row =>
              <StuckCard row={row()} expanded={p.expanded} onToggle={p.onToggle} confirmed={confirmed()} />
            }</For>
          </Disclosure>
        </Show>
      </Show>

      <Disclosure cls="unit bots" open={p.groupOpen('live-problems-tracking')} onToggle={open => p.onGroupToggle('live-problems-tracking', open)}
        summary={<><LiveChevron />
          <span>Other open <span class="mono ref">{scopedKnown() ? groups().background.length : '–'}</span></span>
          <span class="end">{otherSummary()}</span>
        </>}>
        <Show when={groups().background.length} fallback={<p class="info">{scopedKnown() ? 'No open Problems in scope.' : 'Total unconfirmed.'}</p>}>
          <For each={groups().working.slice(0, 3)} keyed={r => r.problem.id}>{row =>
            <SignalChildRow row={row()} decisions={p.decisions} expanded={p.expanded} onToggle={p.onToggle} kind="other" confirmed={confirmed()} />
          }</For>
          <Show when={groups().working.length > 3}>
            <Disclosure cls="unit" summary={<><LiveChevron /><span>More with coordinator</span><span class="end">{groups().working.length - 3}</span></>}>
              <For each={groups().working.slice(3)} keyed={r => r.problem.id}>{row =>
                <SignalChildRow row={row()} decisions={p.decisions} expanded={p.expanded} onToggle={p.onToggle} kind="other" confirmed={confirmed()} />
              }</For>
            </Disclosure>
          </Show>
          <Show when={groups().watching.length > 0}>
            <Disclosure cls="unit" summary={<><LiveChevron /><span>Watching</span><span class="end">{groups().watching.length}</span></>}>
              <For each={groups().watching} keyed={r => r.problem.id}>{row =>
                <SignalChildRow row={row()} decisions={p.decisions} expanded={p.expanded} onToggle={p.onToggle} kind="other" confirmed={confirmed()} />
              }</For>
            </Disclosure>
          </Show>
        </Show>
      </Disclosure>
    </div>
  </section>;
}
