import { LiveChevron } from './live-chevron.tsx';
// Live row: one compact row of the Live side column, a project, a task in work, a pull request, a CI runner, a route or an event
// (controls/live-row.md). Work rows carry the shared work facts (controls/work-facts.md) on the right.
import { For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { actions, stages, type Tone, type Stage, type Life } from '../registry.ts';
import { AgeChip, Ago, Icon, StageChip } from './primitives.tsx';
import { Sparkline } from './figure-tile.tsx';
import { StatusMarker } from './status-line.tsx';
import { StateDot } from './state-dot.tsx';
import { Disclosure } from './tables.tsx';

export type LiveRowProps = (
  | { kind: 'project'; name: string; running: number; open?: number; queued: number; done: number; trend: readonly (number | null)[]; trendLabel: string }
  /** A task in work: its state in the one vocabulary (OR-55), code and title. */
  | { kind: 'task'; state: Life; stateLabel?: string; code?: string; title: string; workStatus?: JSX.Element;
      /** Runs so far, quiet beside the identity instead of in the facts (from two). */
      repeats?: number;
      /** A control of its own on the first line, outside the row's button; the row keeps its width free in `facts`. */
      action?: JSX.Element }
  | { kind: 'delivery'; tone: Tone; code: string; title: string; stage: Stage; stageInFacts?: boolean }
  | { kind: 'runner'; name: string; fact: string; activity?: 'Busy' | 'Idle' }
  /** A route's health (fleet-route-health.md): `host · kind · account · project`, then state, last cause and next check. */
  | { kind: 'route'; tone: Tone; name: string; fact: string }
  /** An event's state in the one vocabulary (OR-55): Done, Failed, Working. */
  | { kind: 'event'; layout?: 'sentence'; at: number; state: Life; text: JSX.Element }
  | { kind: 'event'; layout: 'work'; state: Life; stateLabel?: string; code?: string; title: string; workStatus?: JSX.Element }
) & {
  /** The dot and the right-hand fact in the danger tone. */
  trouble?: boolean;
  /** Task, delivery and event rows: the shared work facts (WorkFacts) on the right, after the stage chip; the time is always the last fact (an event's age after its facts). */
  facts?: JSX.Element;
  stale?: boolean;
  related?: boolean;
  /** Opens the item. Omit in wall mode. */
  onOpen?: (opener: HTMLButtonElement) => void;
  /** Stable return target in the same Live list. */
  returnKey?: string;
  expanded?: boolean;
  controls?: string;
  onKeyDown?: JSX.EventHandler<HTMLLIElement, KeyboardEvent>;
  details?: JSX.Element;
  stallReturnKey?: string;
  cls?: string;
  group?: string;
  causeSep?: boolean;
  rail?: JSX.Element;
  toneAttr?: string;
};

/** A row's kind is fixed for its life: key rows by item and kind. */
export function LiveRow(p: LiveRowProps) {
  const tone = () => p.trouble ? 'danger' : 'tone' in p ? p.tone : p.kind === 'runner' ? 'success' : 'neutral';
  // Delivery stages and runner states are not session states: those rows keep a dot in their own tone.
  const body = (): JSX.Element => {
    const r = p;
    const repeats = () => <Show when={r.kind === 'task' && (r.repeats ?? 0) > 1 ? r.repeats : undefined}>{n =>
      <>{" "}<span class="lr-repeats mono" data-tip={`${n().toLocaleString('en')} attempts`}><Icon name={actions.runs} />{n().toLocaleString('en')}<span class="sr-only"> attempts</span></span></>}</Show>;
    if (r.kind === 'project') return (
      <>
        <span class="lr-main lr-two">
          <span class="lr-text">{r.name}</span>
          <span class="lr-counts">
            <Show when={r.running > 0}><span class="t-running">{r.running} running</span></Show>
            <Show when={(r.open ?? 0) > 0}><span class="muted">{r.open} open</span></Show>
            <Show when={r.queued > 0}><span class="muted">{r.queued} queued</span></Show>
            <Show when={r.done > 0}><span class="t-success">{r.done} done</span></Show>
          </span>
        </span>
        <Sparkline values={r.trend} label={r.trendLabel} />
      </>
    );
    if (r.kind === 'task' || r.kind === 'event' && r.layout === 'work') return (
      <>
        <Show when={r.rail} fallback={<StateDot state={r.trouble ? 'failed' : r.state} label={r.stateLabel} bare row />}>{r.rail}</Show>
        <span class="lr-main"><Show when={r.code}><span class="lr-identity"><span class="mono lr-code">{r.code}</span>{repeats()}</span>{" "}</Show><span class="lr-text">{r.title}</span><Show when={!r.code}>{repeats()}</Show></span>
        {r.facts}
        <Show when={r.related}><span class="sr-only">Related to inspected Delivery evidence</span></Show>
        <Show when={r.workStatus}>{status => <span class="lr-work-status" data-attention={r.kind === 'event' && r.state === 'waiting' ? '' : undefined}>{status()}</span>}</Show>
      </>
    );
    if (r.kind === 'delivery') return <><Show when={r.expanded !== undefined}><LiveChevron /></Show><Show when={r.trouble} fallback={<i class="dot" aria-hidden="true" />}><StatusMarker icon="triangle-alert" label={r.stageInFacts ? undefined : stages[r.stage]?.label ?? String(r.stage)} /></Show><span class="lr-main"><span class="mono lr-code">{r.code}</span> <span class="lr-text">{r.title}</span></span><Show when={!r.stageInFacts && !r.trouble}><StageChip stage={r.stage} /></Show>{r.facts}</>;
    if (r.kind === 'route') return <><i class="dot" aria-hidden="true" /><span class="lr-main lr-text">{r.name}</span><Show when={r.fact}><span class="lr-fact">{r.fact}</span></Show></>;
    if (r.kind === 'runner') return <>
      <i class="dot" aria-hidden="true" /><span class="lr-main lr-text">{r.name}</span>
      <Show when={r.activity} fallback={<span class="lr-fact mono">{r.fact}</span>}>
        {activity => <span class="lr-activity" data-tip={activity()}><Icon name={activity() === 'Busy' ? 'activity' : 'circle-check'} label={activity()} /></span>}
      </Show>
    </>;
    return <><StateDot state={r.trouble ? 'failed' : r.state} bare row /><span class="lr-main lr-text">{r.text}</span>{r.facts}<span class="lr-age"><Ago t={r.at} /></span></>;
  };
  return (
    <li class={['lrow', `t-${tone()}`, p.cls ?? ''].filter(Boolean)} data-kind={p.kind} data-group={p.group} data-tone={p.toneAttr} data-cause-sep={p.causeSep ? '' : undefined} data-related={p.related ? '' : undefined} data-work-row={p.kind === 'task' || p.kind === 'event' && p.layout === 'work' ? '' : undefined} data-state={p.stale ? 'stale' : p.trouble ? 'trouble' : 'normal'} data-ui="live-row" onKeyDown={p.onKeyDown}>
      <Show when={p.onOpen && !p.stale} fallback={<span class="lr-in">{body()}</span>}>
        <button type="button" class="lr-in" aria-expanded={p.expanded === undefined ? undefined : p.expanded ? "true" : "false"} aria-controls={p.controls} data-live-return={p.returnKey} data-return-key={p.controls ? p.returnKey : undefined} data-stall-return={p.stallReturnKey} data-tip={p.kind === 'runner' ? p.activity : undefined} onClick={event => p.onOpen?.(event.currentTarget)}>{body()}</button>
      </Show>
      <Show when={p.kind === 'task' && !p.stale ? p.action : undefined}>{action => <span class="lr-action">{action()}</span>}</Show>
      {p.details}
    </li>
  );
}


export function LiveStallCount(p: { count: number; tone?: 'danger' | 'attention' }) {
  return <Show when={p.count > 0}>
    <span class={['stall-count', 't-' + (p.tone ?? 'danger')]}>
      <Icon name="circle-alert" />
      <span class="mono">{p.count}</span>
      <span>{p.count === 1 ? 'stalled task' : 'stalled tasks'}</span>
    </span>
  </Show>;
}

export function LiveStallReason(p: { reason: string; tone: 'attention' | 'danger' }) {
  return <span class={['stall-reason', 't-' + p.tone]}>{p.reason}</span>;
}

export function LiveStallAge(p: { since: number; compact?: boolean }) {
  return <span class="stall-since"><span class={p.compact ? "sr-only" : undefined}>Stalled for </span><AgeChip t={p.since} /></span>;
}


const projectColumns = ['Running', 'Open', 'Queue', 'Done today', '24h'] as const;
type ProjectColumn = typeof projectColumns[number];

const projectIcons = ['activity','list','hourglass','circle-check'] as const;
const projectTips = ['Running or preparing','Other open tasks','Queued or held','Done today · local time','Completed in the last 24 hours'];
export function LiveProjectHeader(p:{heading?:JSX.Element;icons?:boolean;hours?:24|168}={}) {
  return <div class="live-project-grid live-project-head">{p.heading}
    <For each={projectColumns}>{(name,i) => <span data-tip={projectTips[i()]} aria-label={projectTips[i()]}>
      <Show when={p.icons && i() < 4} fallback={name === '24h' && p.hours === 168 ? '7d' : name}><Icon name={projectIcons[i()]} label={name}/></Show>
    </span>}</For>
  </div>;
}

export function LiveProjectRow(p: {
  tile?:JSX.Element; icons?:boolean; queueTip?:string;
  name: string; running?: number; open?: number; queued?: number; done?: number; partial?: boolean;
  history: readonly (number | null)[]; plot?: JSX.Element; hours?: 24 | 168; stale?: boolean; related?: boolean;
  completed: JSX.Element; onOpen?: () => void; passive?: boolean; returnKey?: string;
  expanded?: boolean; onExpanded?: (expanded: boolean) => void;
}) {
  const values = (): readonly [number | undefined, number | undefined, number | undefined, number | undefined] =>
    [p.running, p.open, p.queued, p.done];
  const label = (name: ProjectColumn) => <span class="live-project-label" aria-hidden="true" data-tip={name}>
    <Show when={p.icons&&name!=='24h'} fallback={name === '24h' && p.hours === 168 ? '7d' : name}><Icon name={projectIcons[projectColumns.indexOf(name)]} label={name}/></Show>
  </span>;
  const row = () => <>
    <span class="live-project-name">{p.tile}
      <Show when={p.plot != null && p.onOpen && !p.stale} fallback={<span data-tip={p.name}>{p.name}</span>}>
        <button type="button" class="live-project-open" data-tip={p.name}
          data-live-return={p.returnKey} onClick={() => p.onOpen?.()}>{p.name}</button>
      </Show>
    </span>
    <For each={projectColumns.slice(0, 4)}>{(name, index) => {
      const value = () => values()[index()];
      const shown = () => value() == null ? '–' : `${name === 'Done today' && p.partial ? '≥' : ''}${value()}`;
      return <span class="live-project-value">
        {label(name)}
        <span class="sr-only">{name}: </span><span class="mono" data-tip={index()===2?p.queueTip:projectTips[index()]} data-zero={value()===0?'':undefined}>{shown()}</span>
        <Show when={index() === 2 && p.queueTip}><span class="sr-only"> · {p.queueTip}</span></Show>
      </span>;
    }}</For>
    <span class="live-project-value">{label('24h')}{p.plot ?? <Sparkline values={p.history} label={`${p.name} tasks done, last 24 hours`} />}</span>
  </>;
  return <li class="live-project-row" data-stale={p.stale ? '' : undefined} data-related={p.related ? '' : undefined}>
    <Show when={p.plot == null && p.onOpen && !p.stale} fallback={<span class="live-project-grid">{row()}</span>}>
      <button type="button" class="live-project-grid" data-live-return={p.returnKey} onClick={() => p.onOpen?.()}>{row()}</button>
    </Show>
    <Show when={!p.passive}>
      <Disclosure summaryClass="live-project-completed" open={p.expanded} onToggle={p.onExpanded} summary={<><LiveChevron/><span class="sr-only">{p.name} completed tasks</span></>}>{p.completed}</Disclosure>
    </Show>
  </li>;
}
