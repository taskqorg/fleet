import { createEffect, createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import { Portal } from '@solidjs/web';
import type { JSX } from '@solidjs/web';
import type { LiveDeliveryCell, LiveDeliveryHistoryReply } from '../../../../contracts/generated/ops.ts';
import { duration, durationSeconds, liveChartLabels, utcClock } from '../format.ts';
import { Plot } from '../patterns/live-indices.tsx';
import { ChartDetails } from './chart-details.tsx';

const { day, hour, dayRange } = liveChartLabels('UTC');
const HOUR = 3_600_000;
const fmt = (ms?: number) => ms == null ? '–' : duration(ms / 1000).text;
type Point = { row: number; at: number; cell: LiveDeliveryCell };
const sameObject = (a: Point, b: Point) => a.row === b.row && a.at === b.at &&
  a.cell.pr === b.cell.pr && a.cell.runId === b.cell.runId && a.cell.attempt === b.cell.attempt && (a.cell.pr != null || a.cell.runId != null || a.cell.atMs === b.cell.atMs);

export function DeliveryPace(p: {
  data: LiveDeliveryHistoryReply;
  passive?: boolean;
  updating?: boolean;
  cursor?: { previewHour?: number; keptHour?: number; preview: (hour?: number) => void; keep: (hour: number) => void };
  details: (repo: string, cell: LiveDeliveryCell) => JSX.Element;
  onRelatedTask?: (code?: string) => void;
}) {
  let chart!: HTMLDivElement;
  const [selection, select] = createSignal<{ row: number; at: number }>();
  const [hover, setHover] = createSignal<{ x: number; y: number }>();
  const [pinned, pin] = createSignal<Point>();
  const dismissHover = () => {
    if (hover()) p.cursor?.preview();
    setHover(undefined);
  };
  onSettled(() => {
    const escape = (event: KeyboardEvent) => { if (event.key === 'Escape') dismissHover(); };
    window.addEventListener('scroll', dismissHover, true);
    window.addEventListener('resize', dismissHover);
    window.addEventListener('blur', dismissHover);
    window.addEventListener('keydown', escape);
    return () => {
      window.removeEventListener('scroll', dismissHover, true);
      window.removeEventListener('resize', dismissHover);
      window.removeEventListener('blur', dismissHover);
      window.removeEventListener('keydown', escape);
    };
  });
  const at = (index: number) => p.data.fromMs + index * p.data.bucketMs;
  const caption = () => {
    const name = p.data.repo.split('/').at(-1) || 'Fleet';
    const title = name.charAt(0).toUpperCase() + name.slice(1);
    const end = at(Math.max(0, p.data.buckets - 1));
    const range = p.data.bucketMs === HOUR ? (p.data.buckets === 24 ? '24 h' : '7 d') : dayRange(p.data.fromMs, end);
    return `${title} · ${range}`;
  };
  const indexOf = (at: number) => (at - p.data.fromMs) / p.data.bucketMs;
  const slots = createMemo(() => Array.from({ length: p.data.buckets }, (_, i) => i));
  const upper = createMemo(() => Math.sqrt(Math.max(1, ...p.data.rows.flatMap(stage =>
    stage.cells.map(cell => Math.max(cell.peakMs, cell.medianMs ?? 0))))));
  const medianOf = (stage: { baselineMs?: number }, cell: LiveDeliveryCell) =>
    p.data.baselineVersion === 'prior-12-v1' ? cell.medianMs : stage.baselineMs;
  const plots = createMemo(() => p.data.rows.map(stage => {
    const cells = new Map(stage.cells.map(cell => [cell.index, cell]));
    const max = upper();
    const stack = new Map(stage.cells.map(cell => {
      const peak = Math.sqrt(cell.peakMs);
      const baseline = medianOf(stage, cell);
      const high = cell.spike ?? (p.data.baselineVersion !== 'prior-12-v1' && baseline != null && baseline > 0 && cell.peakMs >= 3 * baseline);
      return [cell.index, { values: high ? [0, peak] : [peak], tail: cell.medianMs == null ? undefined : Math.sqrt(cell.medianMs) }];
    }));
    return { stage, cells, max, stack };
  }));
  const points = createMemo(() => p.data.rows.flatMap((stage, row) => stage.cells
    .map(cell => ({ row, at: at(cell.index), cell }))));
  const latest = createMemo(() => points().reduce<Point | undefined>((last, point) =>
    !last || point.cell.atMs! > last.cell.atMs! ? point : last, undefined));
  const selected = () => {
    const row = selection()?.row ?? latest()?.row ?? 0;
    if (!p.cursor) return selection() ?? latest();
    const shared = p.cursor.previewHour ?? p.cursor.keptHour;
    const index = shared == null ? -1 : indexOf(shared);
    return { row, at: Number.isInteger(index) && index >= 0 && index < p.data.buckets ? shared! : at(p.data.buckets - 1) };
  };
  const selectHour = (value: {row: number; at: number} | undefined) => {
    select(value);
    if (value) p.cursor?.keep(value.at);
  };
  const pinHour = (value: Point) => {
    selectHour(value);
    pin(value);
  };
  const index = () => selected() ? indexOf(selected()!.at) : p.data.buckets - 1;
  const point = () => points().find(item => item.at === selected()?.at && item.row === selected()?.row);
  const visiblePin = () => pinned() && points().find(item => sameObject(item, pinned()!));
  const selectedPr = () => point()?.cell.pr;
  createEffect(() => {
    const pr = visiblePin()?.cell.pr ?? (hover() ? selectedPr() : undefined);
    return pr == null ? undefined : p.data.subjects[String(pr)]?.taskCode;
  }, code => p.onRelatedTask?.(code));
  onCleanup(() => p.onRelatedTask?.());

  const x = (i: number) => (i + .5) * 100 / p.data.buckets;
  const onPlot = () => index() >= 0 && index() < p.data.buckets;
  const interval = (start: number) => `${day(start)} · ${hour(start)}–${hour(start + p.data.bucketMs)} UTC`;
  const daily = () => p.data.bucketMs === HOUR && p.data.buckets === 24;
  const dateTicks = createMemo(() => slots().filter(i => p.data.bucketMs === HOUR
    ? (daily() ? i % 4 === 0 : new Date(at(i)).getUTCHours() === 0)
    : i === 0 || i === p.data.buckets - 1 ||
    (i % 4 === 0 && new Date(at(i)).getUTCDate() % 7 === 0 && i > 8 && i < p.data.buckets - 8)));
  const summary = (point: () => Point | undefined) => {
    const stage = () => p.data.rows[point()?.row ?? selected()?.row ?? 0];
    const cell = () => point()?.cell;
    const subject = () => cell()?.pr == null ? undefined : p.data.subjects[String(cell()!.pr)];
    const exact = (ms: number) => durationSeconds(ms / 1000);
    const baseline = () => stage() && cell() ? medianOf(stage()!, cell()!) : undefined;
    return <>
      <div class="dv-focus">
        <strong>{stage()?.label}</strong>
        <b class="mono">{cell() ? exact(cell()!.peakMs) : 'No samples'}</b>
        <Show when={cell()}>{sample => <span>N {sample().n}<Show when={baseline()}>
          {' · '}{(sample().peakMs / baseline()!).toFixed(1)}× median
        </Show></span>}</Show>
      </div>
      <Show when={cell()}>{value => <>
        <Show when={value().pr || subject()}><div class="dv-subject">
          <Show when={value().pr}>{pr => <><span class="mono">#{pr()}</span>{" "}</>}</Show>
          <Show when={subject()?.taskCode}>{code => <><span class="mono">{code()}</span>{" "}</>}</Show>
          <span>{subject()?.taskTitle || subject()?.title}</span>
        </div></Show>
        <div class="dv-focus"><span>Observed</span><span class="mono">{utcClock(value().atMs)}</span></div>
        <Show when={value().job} fallback={<Show when={point()?.row === 0 || point()?.row === 1}><span>Job timing unavailable</span></Show>}>
          <div class="dv-focus"><span>{value().job} · {value().jobMs == null ? '–' : exact(value().jobMs!)}</span>
            <span>Runner wait · {value().runnerWaitMs == null ? '–' : exact(value().runnerWaitMs!)}</span></div>
        </Show>
        <Show when={value().runId && value().attempt}>
          <div class="dv-focus"><span class="mono">Run {value().runId} · attempt {value().attempt}</span></div>
        </Show>
      </>}</Show>
    </>;
  };
  const stepFrom = () => pinned() ?? selected();
  const candidates = () => points().filter(item => item.row === stepFrom()?.row);
  const previous = () => candidates().findLast(item => item.at < (stepFrom()?.at ?? 0));
  const next = () => candidates().find(item => item.at > (stepFrom()?.at ?? 0));
  const move = (direction: number) => {
    const target = direction < 0 ? previous() : next();
    if (target) pinned() ? pinHour(target) : selectHour(target);
  };
  const locate = (el: HTMLElement, row: number, clientX: number) => {
    const bounds = el.getBoundingClientRect();
    const i = Math.max(0, Math.min(p.data.buckets - 1, Math.floor((clientX - bounds.left) / bounds.width * p.data.buckets)));
    return { row, at: at(i) };
  };

  return <section class="dv-sync" aria-label="Fleet delivery history" aria-busy={p.updating ? 'true' : undefined}>
    <div class="dv-caption"><strong>{caption()}</strong>
      <span class="mono"><Show when={!p.updating} fallback="Updating history…">{interval(selected()?.at ?? at(index()))}</Show></span>
    </div>
    <Show when={!latest()}><p class="muted">No delivery measurements in this period.</p></Show>
    <div ref={chart} class="dv-grid" role={p.passive ? undefined : 'slider'} tabindex={p.passive ? undefined : 0}
      aria-label="Delivery time" aria-valuemin={0} aria-valuemax={p.data.buckets - 1} aria-valuenow={Math.max(0, Math.min(p.data.buckets - 1, index()))}
      aria-valuetext={`${interval(selected()?.at ?? at(index()))} · ${p.data.rows[selected()?.row ?? 0]?.label ?? ''} · ${point() ? fmt(point()?.cell.peakMs) : 'No samples'}`}
      onPointerLeave={dismissHover} onPointerCancel={dismissHover} onBlur={dismissHover}
      onKeyDown={event => {
        if (p.passive || pinned()) return;
        if (event.key === 'Enter' || event.key === ' ') {
          event.preventDefault();
          const sample = point();
          if (sample) pinHour(sample);
        } else if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
          event.preventDefault();
          move(event.key === 'ArrowLeft' ? -1 : 1);
        } else if (event.key === 'ArrowUp' || event.key === 'ArrowDown') {
          event.preventDefault();
          const row = (selected()?.row ?? 0) + (event.key === 'ArrowUp' ? -1 : 1);
          const closest = points().filter(item => item.row === row).reduce<Point | undefined>((best, item) =>
            !best || Math.abs(item.at - at(index())) < Math.abs(best.at - at(index())) ? item : best, undefined);
          if (closest) selectHour(closest);
        } else if (event.key === 'Home' || event.key === 'End') {
          event.preventDefault();
          selectHour(event.key === 'Home' ? candidates()[0] : candidates().at(-1));
        }
      }}>
      <div class="dv-fields dv-cols"><span>Stage</span><span>N</span><span class="dv-max">Peak · {p.data.bucketMs / HOUR}h</span><span class="dv-med">P50 · 12</span><span class="dv-pr">{selectedPr() ? '#' + selectedPr() : 'PR'}</span></div>
      <For each={plots()} keyed={false}>{(plot, row) => {
        const i = row;
        const cell = () => plot().cells.get(index());
        const markers = () => (selectedPr() ? p.data.paths[String(selectedPr())] ?? [] : []).filter(marker => marker.row === i);
        const y = (ms: number) => 92 - 82 * Math.min(1, Math.sqrt(ms) / plot().max);
        return <div class="dv-stage" data-picked={selected()?.row === i}>
          <div class="dv-fields"><strong>{plot().stage.label}</strong><span>{cell()?.n ?? '–'}</span><span>{fmt(cell()?.peakMs)}</span>
            <span>{fmt(cell()?.medianMs)}</span><span class="dv-pr">{fmt(markers().length ? Math.max(...markers().map(marker => marker.valueMs)) : undefined)}</span></div>
          <div class="dv-graph"
            onPointerMove={event => {
              if (p.passive || pinned() || event.pointerType === 'touch') return;
              const position = locate(event.currentTarget, i, event.clientX);
              select(position);
              p.cursor?.preview(position.at);
              setHover({ x: event.clientX, y: event.clientY });
            }}
            onPointerLeave={dismissHover}
            onClick={event => {
              if (p.passive || pinned()) return;
              dismissHover();
              const position = locate(event.currentTarget, i, event.clientX);
              const selectedCell = plot().cells.get(indexOf(position.at));
              if (selectedCell) pinHour({...position, cell: selectedCell});
              else selectHour(position);
            }}>
            <Plot mode="delivery" hours={slots()} days={[]} max={plot().max} stack={plot().stack} />
            <Show when={cell()?.medianMs != null}><i class="dv-point" style={{ left: x(index()) + '%', top: y(cell()!.medianMs!) + '%' }} /></Show>
            <For each={markers()}>{marker => <i class="dv-related" style={{ left: x(marker.index) + '%', top: y(marker.valueMs) + '%' }} />}</For>
          </div>
        </div>;
      }}</For>
      <Show when={onPlot()}><i class="dv-track" style={{ left: x(index()) + '%' }} /></Show>
      <div class="dv-dates"><For each={dateTicks()}>{i => <span style={{ left: x(i) + '%' }}>{daily() ? hour(at(i)) : new Date(at(i)).getUTCDate()}</span>}</For></div>
    </div>
    <div class="dv-notes"><span class="dv-link-key">PR path</span><span class="dv-high">≥3× median</span><Show when={!p.passive}><span>Select for details</span></Show></div>
    <Show when={!pinned() && hover()}>{position => <Portal>
      <div class="ht-peek dv-peek" role="tooltip" data-above={position().y > innerHeight / 2 ? 'yes' : 'no'}
        style={{ '--at-x': position().x + 'px', '--at-y': (position().y + (position().y > innerHeight / 2 ? -14 : 14)) + 'px' }}>
        <span class="mono">{interval(at(index()))}</span>{summary(point)}
      </div>
    </Portal>}</Show>
    <Show when={pinned()}>{sample => <ChartDetails label={p.data.rows[sample().row].label + ' · ' + interval(sample().at)}
      anchor={chart} close={() => pin(undefined)} move={move} before={!!previous()} after={!!next()}>
      <Show when={visiblePin()} fallback={<p>Selected measurement is no longer available.</p>}>{value =>
        <div class="dv-inspect">{summary(value)}{p.details(p.data.repo, value().cell)}</div>}
      </Show>
    </ChartDetails>}</Show>
  </section>;
}
