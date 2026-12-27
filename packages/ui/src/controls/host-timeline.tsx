import { createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { HostRow, LiveHostActivity, LiveHostActivityRow } from '../../../../contracts/generated/ops.ts';
import { duration, liveChartLabels, utcClock } from '../format.ts';
import { ChartDetails } from './chart-details.tsx';
import { hostActivity, hostActivityBucket, hostJobsTrackHeight, type HostMark, type HostSpan } from './host-activity.ts';
import type { LiveHourCursor } from './live-hourly-bars.tsx';
import { LiveRow } from './live-row.tsx';
import { lifeOf } from '../registry.ts';
import { WorkerSlot, type WorkerSlotProps } from './worker-slot.tsx';

const { day, hour } = liveChartLabels('UTC');
const runName = (run: LiveHostActivityRow) => run.taskTitle || run.sessionTitle || run.kind.replaceAll('_', ' ');
const spanName = (span: HostSpan) => [span.run.taskCode || span.run.sessionCode, runName(span.run), span.run.kind === 'child_agent' ? 'Child run' : undefined, span.phase].filter(Boolean).join(' · ');
type TrackPoint = { trackId: string; time: number; runId?: string; bin?: number; failures?: boolean; x: number; y: number };

export function HostTimeline(p: {
  slots: readonly WorkerSlotProps[]; host?: HostRow; hostId: string; activity?: LiveHostActivity;
  activityDetails: (hostId: string, hour: number | undefined, hours: 24 | 168, end: number) => JSX.Element;
  currentRuns: HostRow['runs']; scoped?: boolean;
  partial: boolean; now: number; cursor: LiveHourCursor;
  relatedTask?: string; onRelatedTask?: (code?: string) => void;
}) {
  let chart!: HTMLElement;
  let trigger: HTMLElement | undefined;
  const [hover, setHover] = createSignal<TrackPoint>();
  const [pinned, pin] = createSignal<TrackPoint>();
  const position = () => pinned() ?? hover();
  const plot = createMemo(() => hostActivity(p.activity, p.now, p.cursor.hours, p.cursor.toMs, p.host));
  const windowLabel = () => p.cursor.hours === 24 ? '24 h' : '7 d';
  const missing = createMemo(() => p.activity?.tracks.filter(bucket => bucket.coverage !== 'complete') ?? []);
  const complete = () => !!p.activity && !missing().length;
  const selectedBucket = () => position()?.bin ?? plot().binAt(position()?.time ?? 0);
  const hourUnavailable = () => !p.activity ||
    missing().filter(bucket => bucket.hourMs === selectedBucket() && bucket.coverage === 'missing').length === 3;
  const count = (track: string) => {
    const bucket = selectedBucket();
    const total = p.activity?.tracks.find(row => row.hourMs === bucket && row.track === track);
    if (!total || total.coverage === 'missing') return '–';
    const value = track === 'job' ? total.starts : total.overlaps;
    if (total.coverage === 'partial') return '≥' + value;
    return value;
  };
  const inspect = (sample: TrackPoint, keep = false) => {
    const code = p.activity?.rows.find(run => run.id === sample.runId)?.taskCode ?? undefined;
    p.onRelatedTask?.(code);
    if (!sample.failures) {
      const stamp = sample.bin ?? plot().binAt(sample.time);
      if (keep) { p.cursor.preview?.(); p.cursor.keep?.(stamp); }
      else p.cursor.preview?.(stamp);
    }
    if (keep) pin(sample);
    else setHover(sample);
  };
  const found = () => plot().spans.find(span => span.run.id === position()?.runId);
  const time = () => position()?.time;
  const outsideWindow = () => time() != null && time()! < plot().from;
  const cursor = () => {
    const at = p.cursor.selected ?? plot().to - hostActivityBucket;
    return at >= plot().from && at < plot().to ? plot().x(at + hostActivityBucket / 2) : undefined;
  };
  const clear = () => {
    if (!hover()) return;
    setHover(undefined);
    p.cursor.preview?.();
    if (!pinned()) p.onRelatedTask?.();
  };
  const close = () => { clear(); pin(undefined); p.onRelatedTask?.(); };
  onCleanup(() => { if (position()) { p.cursor.preview?.(); p.onRelatedTask?.(); } });
  onSettled(() => {
    const escape = (event: KeyboardEvent) => { if (event.key === 'Escape') clear(); };
    window.addEventListener('scroll', clear, true);
    window.addEventListener('resize', clear);
    window.addEventListener('blur', clear);
    window.addEventListener('keydown', escape);
    return () => {
      window.removeEventListener('scroll', clear, true);
      window.removeEventListener('resize', clear);
      window.removeEventListener('blur', clear);
      window.removeEventListener('keydown', escape);
    };
  });
  const fromPointer = (trackId: string, track: HTMLElement, x: number, y: number, marks: readonly HostMark[]): TrackPoint => {
    const bounds = track.getBoundingClientRect();
    const ratio = Math.max(0, Math.min(1, (x - bounds.left) / bounds.width));
    const mark = marks.find(mark => ratio * 100 >= mark.left && ratio * 100 <= mark.left + mark.width &&
      (mark.bar ? y - bounds.top >= hostJobsTrackHeight - mark.bar.height : y - bounds.top >= 2 + mark.lane * 11 && y - bounds.top <= 13 + mark.lane * 11));
    const time = plot().from + ratio * plot().window;
    return { trackId, time, runId: mark?.span?.run.id, bin: trackId === 'jobs' ? mark?.bin ?? plot().binAt(time) : undefined, x, y };
  };
  const fromMark = (trackId: string, mark: HostMark, button: HTMLElement): TrackPoint => {
    const bounds = button.getBoundingClientRect();
    return { trackId, time: Math.max(plot().from, mark.span?.from ?? (mark.bin == null ? plot().from : mark.bin + hostActivityBucket / 2)),
      runId: mark.span?.run.id, bin: mark.bin, x: bounds.left + bounds.width / 2, y: bounds.top };
  };
  const marks = () => plot().tracks.find(track => track.id === position()?.trackId)?.marks ?? [];
  const currentBin = () => {
    const bin = position()?.bin;
    return bin === undefined ? undefined : plot().binAt(bin + hostActivityBucket / 2);
  };
  const markerIndex = () => marks().findIndex(mark => mark.span?.run.id === position()?.runId && mark.bin === currentBin());
  const move = (direction: number) => {
    const next = marks()[markerIndex() + direction];
    const keep = pinned();
    if (next && keep) inspect({ ...keep, runId: next.span?.run.id, bin: next.bin, time: Math.max(plot().from, next.span?.from ?? next.bin ?? plot().from) }, true);
  };
  const match = (ids?: string[]) => ids ? p.slots.filter(slot => slot.state === 'busy' && ids.some(id => slot.returnKey?.endsWith(':' + id))) : [];
  const cards = (track: ReturnType<typeof hostActivity>['tracks'][number]) => {
    const slots = match(track.activeIds);
    return track.marks[0]?.span?.kind === 'task'
      ? Array.from(Map.groupBy(slots, slot => slot.phase).values(), ([slot]) => slot)
      : slots;
  };
  const taskPhase = (slot: WorkerSlotProps) => {
    const task = slot.state === 'busy' ? p.host?.runs?.[slot.slot - 1]?.taskId : undefined;
    return task ? JSON.stringify([task, slot.phase]) : undefined;
  };
  const remaining = () => {
    const tracked = new Set(plot().tracks.flatMap(track => match(track.activeIds)));
    const phases = new Set([...tracked].map(taskPhase));
    return p.slots.filter(slot => {
      if (tracked.has(slot)) return false;
      const phase = taskPhase(slot);
      if (!phase) return true;
      if (phases.has(phase)) return false;
      phases.add(phase);
      return true;
    });
  };
  const phases = createMemo(() => (p.host ? p.currentRuns ?? [] : []).reduce((counts, run) => {
    const phase = run.phase ?? run.state;
    if (phase === 'running') counts.running++;
    if (phase === 'preparing') counts.preparing++;
    if (phase === 'finishing') counts.finishing++;
    return counts;
  }, { running: 0, preparing: 0, finishing: 0 }));
  const failures = () => p.activity?.tracks.reduce((n, bucket) => n + bucket.failures, 0) ?? 0;
  const failurePoint = (el: HTMLElement): TrackPoint => {
    const bounds = el.getBoundingClientRect();
    const time = p.activity?.tracks.filter(bucket => bucket.failures).reduce((latest, bucket) => Math.max(latest, bucket.hourMs), plot().from) ?? plot().from;
    return { trackId: '', time, failures: true, x: bounds.left + bounds.width / 2, y: bounds.top };
  };
  const summary = () => <Show when={!position()?.failures} fallback={
    <div class="ht-top"><strong>Failed runs</strong><b class="mono">{complete() ? '' : '≥'}{failures()}</b></div>
  }><Show when={!outsideWindow() || found()} fallback={<p>Selected activity is outside the history window.</p>}>
    <Show when={found()} fallback={<>
      <div class="ht-top"><strong>Activity</strong><b class="mono">{time() != null ? day(selectedBucket()) + ' · ' + utcClock(selectedBucket()) : '–'}</b></div>
      <Show when={position()?.runId == null} fallback={<p>Selected run is no longer available.</p>}>
        <Show when={!hourUnavailable()} fallback={<p>Activity unavailable for this hour.</p>}>
          <Show when={missing().some(bucket => bucket.hourMs === plot().binAt(time() ?? 0))}><p>Some activity timing is unavailable.</p></Show>
          <div class="ht-stat"><span>Task runs</span><span class="mono">{count('task')}</span></div>
          <div class="ht-stat"><span>Sessions</span><span class="mono">{count('session')}</span></div>
          <div class="ht-stat"><span>Jobs · 1 h</span><span class="mono">{count('job')}</span></div>
        </Show>
      </Show>
    </>}>{span => <>
      <ul class="ht-task-card"><LiveRow kind="task" code={span().run.taskCode ?? span().run.sessionCode ?? undefined}
        title={runName(span().run)} state={lifeOf.execution[span().run.state]} stateLabel={span().phase} /></ul>
      <div class="ht-stat"><span>{span().phase}</span><span class="mono">{day(span().from)} · {utcClock(span().from)}–{span().live ? 'now' : day(span().from) === day(span().until)
        ? hour(span().until) : day(span().until) + ' ' + hour(span().until)} · {duration((span().until - span().from) / 1000).text}</span></div>
    </>}</Show>
  </Show></Show>;

  return <section ref={chart} tabindex="-1" class="slot-past host-time" aria-label="Run history">
    <div class="ht-info">
      <Show when={p.host}><span data-ink="task">{p.scoped && p.partial ? '≥' : ''}{phases().running} running</span>
        <Show when={phases().preparing}><span data-ink="prep">{phases().preparing} preparing</span></Show>
        <Show when={phases().finishing}><span>{phases().finishing} finishing</span></Show>
        <Show when={!p.scoped && p.host!.running > phases().running + phases().preparing + phases().finishing}>
          <span>Some phases unavailable</span>
        </Show></Show>
      <Show when={p.host?.slotLimit != null}><span>{Math.max(0, p.host!.slotLimit! - p.host!.running)} free</span></Show>
      <Show when={failures()}>
        <button type="button" class="ht-failures" data-ink="error" aria-haspopup="dialog"
          onFocus={event => { if (!pinned()) inspect(failurePoint(event.currentTarget)); }} onBlur={clear}
          onPointerEnter={event => { if (!pinned() && event.pointerType !== 'touch') inspect(failurePoint(event.currentTarget)); }}
          onPointerLeave={clear} onClick={event => { trigger = event.currentTarget; inspect(failurePoint(trigger), true); }}>
          {complete() ? '' : '≥'}{failures()} failed
        </button>
      </Show>
    </div>
    <Show when={remaining().length}><div class="slot-jobs"><For each={remaining()} keyed={false}>{slot => <WorkerSlot {...slot()} quietPhase={false} />}</For></div></Show>
    <div class="ht-scan">
      <span>Run history</span>
      <span class="muted"><Show when={!complete()}>Partial · </Show>{windowLabel()}</span>
      <Show when={position() && !position()?.failures}>
        <span class="ht-inspected" aria-hidden="true">{time() == null ? '–' : hour(time()!)}
          {' · '}{found() ? spanName(found()!) : hourUnavailable() ? 'Unavailable' : `${count('task')} runs · ${count('job')} jobs`}</span>
      </Show>
    </div>
    <div class="ht-body">
        <For each={plot().tracks} keyed={track => track.id}>{track => <>
          <Show when={cards(track()).length}><div class="slot-jobs ht-current">
            <For each={cards(track())} keyed={false}>{slot => <WorkerSlot {...slot()} code={undefined} quietPhase={false} />}</For>
          </div></Show>
          <span class={track().activeIds ? 'ht-label mono ht-code' : 'ht-label'}>{track().name}
            <b class="mono">{track().count == null ? '' : (complete() ? '' : '≥') + track().count}</b>
          </span>
          <div class="ht-track" role="group" aria-label={track().name} style={{ '--host-history-gap': p.activity ? '0%' : '100%',
              'block-size': (track().id === 'jobs' ? hostJobsTrackHeight : Math.max(18, track().lanes * 11)) + 'px' }}
            onPointerMove={event => {
              if (!pinned() && event.pointerType !== 'touch') inspect(fromPointer(track().id, event.currentTarget, event.clientX, event.clientY, track().marks));
            }}
            onPointerLeave={clear} onPointerCancel={clear}
            onClick={event => {
              if (!pinned()) {
                trigger = undefined;
                inspect(fromPointer(track().id, event.currentTarget, event.clientX, event.clientY, track().marks), true);
              }
            }}>
            <For each={missing().filter(bucket => bucket.track === (track().id === 'jobs' ? 'job' : track().id))}>{bucket => <i class="ht-gap" style={{
              left: plot().x(bucket.hourMs) + '%', width: 100 / p.cursor.hours + '%',
            }} />}</For>
            <For each={track().marks} keyed={mark => mark.id}>{mark => <button type="button" aria-haspopup="dialog"
              data-live-return={`host-mark:${encodeURIComponent(p.hostId)}:${encodeURIComponent(mark().id)}`}
              aria-label={mark().span ? spanName(mark().span!) : 'Jobs · ' + utcClock(mark().bin!)}
              onClick={event => {
                event.stopPropagation();
                if (!pinned()) {
                  trigger = event.currentTarget;
                  inspect(fromMark(track().id, mark(), event.currentTarget), true);
                }
              }}
              onFocus={event => { if (!pinned()) inspect(fromMark(track().id, mark(), event.currentTarget)); }} onBlur={clear}
              data-related={p.relatedTask && mark().span?.run.taskCode === p.relatedTask ? '' : undefined} data-ink={mark().tone} data-active={mark().span?.live ? 'yes' : undefined}
              data-current={position()?.runId && mark().span?.run.id === position()?.runId || position()?.bin != null && mark().bin === currentBin() ? 'yes' : undefined}
              style={{ left: mark().left + '%', width: mark().width + '%',
                top: (mark().tone === 'untimed' ? 0 : mark().bar ? hostJobsTrackHeight - mark().bar!.height : mark().lane * 11 + 2) + 'px',
                height: (mark().tone === 'untimed' ? hostJobsTrackHeight : mark().bar?.height ?? 8) + 'px',
                '--job-failed-height': mark().tone === 'job' && mark().bar?.failedHeight ? mark().bar!.failedHeight + 'px' : undefined }} />}</For>
            <Show when={!outsideWindow() && cursor() != null}><i class="ht-hair" style={{ left: cursor() + '%' }} /></Show>
          </div>
        </>}</For>
        <span class="ht-label">UTC</span><div class="ht-axis mono"><For each={plot().axis}>{tick => <span>{tick}</span>}</For></div>
    </div>
    <Show when={pinned()}><ChartDetails anchor={chart} returnTo={trigger} label="Run details" close={close} move={move}
      before={markerIndex() > 0} after={markerIndex() < marks().length - 1}>
      {summary()}
      <Show when={found()}>{span => <div class="cd-actions">
        <Show when={span().run.taskCode}>{code => <a href={`/tasks/${encodeURIComponent(code())}`} target="_blank" rel="noopener noreferrer">Task</a>}</Show>
        <Show when={span().run.sessionCode}>{code => <a href={`/conversations/${encodeURIComponent(code())}`} target="_blank" rel="noopener noreferrer">Session</a>}</Show>
        <a href={`/executions/${encodeURIComponent(span().run.id)}`} target="_blank" rel="noopener noreferrer">Run</a>
      </div>}</Show>
      <Show when={!found() && !outsideWindow() && p.activity && position()} keyed>{sample =>
        p.activityDetails(p.hostId, sample.failures ? undefined : sample.bin ?? plot().binAt(sample.time), p.cursor.hours, plot().to)
      }</Show>
    </ChartDetails></Show>
  </section>;
}
