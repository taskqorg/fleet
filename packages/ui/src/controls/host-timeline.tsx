import { createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import type { HostRow, RunnerRun } from '../../../../contracts/generated/ops.ts';
import { duration, liveChartLabels, utcClock } from '../format.ts';
import { ChartDetails } from './chart-details.tsx';
import { hostActivity, hostActivityBucket, hostJobsTrackHeight, type HostMark, type HostSpan } from './host-activity.ts';
import type { LiveHourCursor } from './live-hourly-bars.tsx';
import { LiveRow } from './live-row.tsx';
import { lifeOf } from '../registry.ts';
import { WorkerSlot, type WorkerSlotProps } from './worker-slot.tsx';

const { hour } = liveChartLabels('UTC');
const runName = (run: RunnerRun) => run.taskTitle || run.sessionTitle || run.kind.replaceAll('_', ' ');
const spanName = (span: HostSpan) => [span.run.taskCode || span.run.sessionCode, runName(span.run), span.run.kind === 'child_agent' ? 'Child run' : undefined, span.phase].filter(Boolean).join(' · ');
type TrackPoint = { trackId: string; time: number; runId?: string; bin?: number; failures?: boolean; x: number; y: number };

export function HostTimeline(p: {
  slots: readonly WorkerSlotProps[]; host?: HostRow; runs: readonly RunnerRun[];
  currentRuns: HostRow['runs']; scoped?: boolean;
  partial: boolean; recordedFrom: number; now: number; cursor: LiveHourCursor; jobsCeiling: number;
  relatedTask?: string; onRelatedTask?: (code?: string) => void;
}) {
  let chart!: HTMLElement;
  let trigger: HTMLElement | undefined;
  const [hover, setHover] = createSignal<TrackPoint>();
  const [pinned, pin] = createSignal<TrackPoint>();
  const position = () => pinned() ?? hover();
  const plot = createMemo(() => hostActivity(p.runs, p.now, p.cursor.hours, p.cursor.toMs, p.jobsCeiling, p.host));
  const windowLabel = () => p.cursor.hours === 24 ? '24 h' : '7 d';
  const complete = () => !p.partial && p.recordedFrom <= plot().from;
  const missing = () => p.recordedFrom < plot().to ? plot().x(plot().binAt(p.recordedFrom)) : 100;
  const inspect = (sample: TrackPoint, keep = false) => {
    const code = p.runs.find(run => run.id === sample.runId)?.taskCode ?? undefined;
    p.onRelatedTask?.(code);
    if (!sample.failures) {
      const stamp = plot().binAt(sample.time);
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
  const jobs = () => {
    const sample = position();
    if (!sample) return [];
    if (!pinned()) return plot().bins.get(plot().binAt(sample.time)) ?? [];
    const from = sample.bin ?? plot().binAt(sample.time);
    return plot().spans.filter(span => span.kind === 'job' && span.from >= from && span.from < from + hostActivityBucket);
  };
  const concurrent = () => plot().spans.filter(span => span.kind !== 'job' && span.from <= (time() ?? 0) && span.until >= (time() ?? 0));
  const phases = createMemo(() => (p.host ? p.currentRuns ?? [] : []).reduce((counts, run) => {
    const phase = run.phase ?? run.state;
    if (phase === 'running') counts.running++;
    if (phase === 'preparing') counts.preparing++;
    if (phase === 'finishing') counts.finishing++;
    return counts;
  }, { running: 0, preparing: 0, finishing: 0 }));
  const failures = createMemo(() => plot().spans.filter(span => span.failed));
  const failurePoint = (el: HTMLElement): TrackPoint => {
    const bounds = el.getBoundingClientRect();
    return { trackId: '', time: p.now, failures: true, x: bounds.left + bounds.width / 2, y: bounds.top };
  };
  const listedRuns = () => position()?.failures ? failures() : jobs();
  const summary = () => <Show when={!position()?.failures} fallback={
    <div class="ht-top"><strong>Failed runs</strong><b class="mono">{complete() ? '' : '≥'}{failures().length}</b></div>
  }><Show when={!outsideWindow() || found()} fallback={<p>Selected activity is outside the history window.</p>}>
    <Show when={found()} fallback={<>
      <div class="ht-top"><strong>Activity</strong><b class="mono">{time() != null ? utcClock(time()!) : '–'}</b></div>
      <Show when={position()?.runId == null} fallback={<p>Selected run is no longer available.</p>}>
        <div class="ht-stat"><span>Task runs</span><span class="mono">{complete() ? '' : '≥'}{concurrent().filter(item => item.kind === 'task').length}</span></div>
        <div class="ht-stat"><span>Sessions</span><span class="mono">{complete() ? '' : '≥'}{concurrent().filter(item => item.kind === 'session').length}</span></div>
        <div class="ht-stat"><span>Jobs · 1 h</span><span class="mono">{complete() ? '' : '≥'}{jobs().length}</span></div>
        <Show when={jobs().some(item => item.failed)}><div class="ht-stat"><span>Failed jobs</span><span class="mono">{jobs().filter(item => item.failed).length}</span></div></Show>
      </Show>
    </>}>{span => <>
      <ul class="ht-task-card"><LiveRow kind="task" code={span().run.taskCode ?? span().run.sessionCode ?? undefined}
        title={runName(span().run)} state={lifeOf.execution[span().run.state]} stateLabel={span().phase} /></ul>
      <div class="ht-stat"><span>{span().phase}</span><span class="mono">{utcClock(span().from)}–{span().live ? 'now' : hour(span().until)} · {duration((span().until - span().from) / 1000).text}</span></div>
      <Show when={span().run.model}><div class="ht-stat"><span>{span().run.harness}</span><span>{span().run.model}</span></div></Show>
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
      <Show when={failures().length}>
        <button type="button" class="ht-failures" data-ink="error" aria-haspopup="dialog"
          onFocus={event => { if (!pinned()) inspect(failurePoint(event.currentTarget)); }} onBlur={clear}
          onPointerEnter={event => { if (!pinned() && event.pointerType !== 'touch') inspect(failurePoint(event.currentTarget)); }}
          onPointerLeave={clear} onClick={event => { trigger = event.currentTarget; inspect(failurePoint(trigger), true); }}>
          {complete() ? '' : '≥'}{failures().length} failed
        </button>
      </Show>
    </div>
    <Show when={remaining().length}><div class="slot-jobs"><For each={remaining()} keyed={false}>{slot => <WorkerSlot {...slot()} quietPhase={false} />}</For></div></Show>
    <div class="ht-scan">
      <span>Run history</span>
      <span class="muted"><Show when={!complete()}>Partial · </Show>{windowLabel()}</span>
      <Show when={position() && !position()?.failures}>
        <span class="ht-inspected" aria-hidden="true">{time() == null ? '–' : hour(time()!)}
          {' · '}{found() ? spanName(found()!) : (time() ?? 0) < p.recordedFrom ? 'Unavailable' : `${concurrent().length} runs · ${jobs().length} jobs`}</span>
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
          <div class="ht-track" role="group" aria-label={track().name} style={{ '--host-history-gap': Math.min(missing(), ...track().marks.map(mark => mark.left)) + '%',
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
            <For each={track().marks} keyed={mark => mark.id}>{mark => <button type="button" aria-haspopup="dialog"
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
                top: (mark().bar ? hostJobsTrackHeight - mark().bar!.height : mark().lane * 11 + 2) + 'px',
                height: (mark().bar?.height ?? 8) + 'px',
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
      <Show when={!found() && listedRuns().length}>
        <ul class="ht-run-links"><For each={listedRuns()} keyed={span => span.run.id}>{span =>
          <li><a href={`/executions/${encodeURIComponent(span().run.id)}`} target="_blank" rel="noopener noreferrer">
            {spanName(span())} · {utcClock(span().from)}
          </a></li>}
        </For></ul>
      </Show>
    </ChartDetails></Show>
  </section>;
}
