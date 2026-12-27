import { createEffect, createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import { Portal, type JSX } from '@solidjs/web';
import type { LiveDeliveryCell, LiveDeliveryHistoryReply } from '../../../../contracts/generated/ops.ts';
import { duration, durationSeconds, liveChartLabels, utcClock } from '../format.ts';
import { Plot } from '../patterns/live-indices.tsx';
import { ChartDetails } from './chart-details.tsx';
import { Button } from './primitives.tsx';

const { day, hour, dayRange } = liveChartLabels('UTC');
const HOUR = 3_600_000;
const fmt = (ms?: number) => ms == null ? '–' : duration(ms / 1000).text;
type Position = { row: number; at: number };
type Point = Position & { cell: LiveDeliveryCell };
export type LinkedDeliveryMeasurement = {
  stage: string;
  pr: number;
  fromMs: number;
  toMs: number;
  valueMs: number;
};

type LinkedPoint = { row: number; at: number; pr: number; valueMs: number };
const sameObject = (a: Point, b: Point) => a.row === b.row && a.at === b.at &&
  a.cell.pr === b.cell.pr && a.cell.runId === b.cell.runId && a.cell.attempt === b.cell.attempt && (a.cell.pr != null || a.cell.runId != null || a.cell.atMs === b.cell.atMs);

export function DeliveryPace(p: {
  data: LiveDeliveryHistoryReply;
  passive?: boolean;
  updating?: boolean;
  cursor?: { previewHour?: number; keptHour?: number; preview: (hour?: number) => void; keep: (hour?: number) => void };
  details: (repo: string, sample: LiveDeliveryCell | LinkedDeliveryMeasurement) => JSX.Element;
  onRelatedTask?: (code?: string) => void;
  relatedTask?: string;
  selectionMount?: HTMLElement;
}) {
  let chart!: HTMLDivElement;
  const [selection, select] = createSignal<Position>();
  const [hover, setHover] = createSignal<Position>();
  const [pinned, pin] = createSignal<Point>();
  const [linkedPin, pinLinked] = createSignal<LinkedPoint>();
  const [keptPr, keepPr] = createSignal<number>();
  const retainedPr = () => {
    const pr = keptPr();
    return pr != null && p.data.subjects[String(pr)] ? pr : undefined;
  };
  const isPinned = () => pinned() || linkedPin();
  const dismissHover = () => {
    if (hover()) p.cursor?.preview();
    setHover(undefined);
  };
  const clearSelection = () => {
    dismissHover();
    select(undefined);
    pin(undefined);
    pinLinked(undefined);
    keepPr(undefined);
  };
  const clearFromPage = (mount: HTMLElement) => {
    const page = mount.parentElement;
    const scroller = page?.closest<HTMLElement>('.shell-main');
    const bounds = scroller?.getBoundingClientRect();
    const visible = bounds && document.elementFromPoint(bounds.x + bounds.width / 2, bounds.y + bounds.height / 2);
    const anchor = visible && page?.contains(visible) && !mount.contains(visible) ? visible : mount.nextElementSibling;
    const top = anchor?.getBoundingClientRect().top;
    clearSelection();
    requestAnimationFrame(() => {
      if (scroller?.isConnected && anchor?.isConnected && top !== undefined) {
        scroller.scrollTop += anchor.getBoundingClientRect().top - top;
      }
      page?.focus({ preventScroll: true });
    });
  };
  onSettled(() => {
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape' && !event.defaultPrevented && !isPinned()) {
        if (selection() || keptPr()) clearSelection();
        else dismissHover();
      }
    };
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
  const caption = () => p.data.repo.split('/').at(-1) || 'Fleet';
  const logDuration = (ms: number) => Math.log1p(ms / 30_000);
  const upper = logDuration(24 * HOUR);
  const indexOf = (at: number) => (at - p.data.fromMs) / p.data.bucketMs;
  const slots = createMemo(() => Array.from({ length: p.data.buckets }, (_, i) => i));
  const medianOf = (stage: { baselineMs?: number }, cell: LiveDeliveryCell) =>
    p.data.baselineVersion === 'prior-12-v1' ? cell.medianMs : stage.baselineMs;
  const plots = createMemo(() => p.data.rows.map(stage => {
    const cells = new Map(stage.cells.map(cell => [cell.index, cell]));
    const stack = new Map(stage.cells.map(cell => {
      const peak = logDuration(cell.peakMs);
      const baseline = medianOf(stage, cell);
      const high = cell.spike ?? (p.data.baselineVersion !== 'prior-12-v1' && baseline != null && baseline > 0 && cell.peakMs >= 3 * baseline);
      return [cell.index, { values: high ? [0, peak] : [peak], tail: cell.medianMs == null ? undefined : logDuration(cell.medianMs) }];
    }));
    return { stage, cells, stack };
  }));
  const points = createMemo(() => p.data.rows.flatMap((stage, row) => stage.cells
    .map(cell => ({ row, at: at(cell.index), cell }))));
  const latest = createMemo(() => points().reduce<Point | undefined>((last, point) =>
    !last || point.cell.atMs! > last.cell.atMs! ? point : last, undefined));
  const selected = () => {
    const row = hover()?.row ?? selection()?.row ?? latest()?.row ?? 0;
    if (!p.cursor) return hover() ?? selection() ?? latest();
    const shared = hover()?.at ?? p.cursor.previewHour ?? p.cursor.keptHour;
    const index = shared == null ? -1 : indexOf(shared);
    return { row, at: Number.isInteger(index) && index >= 0 && index < p.data.buckets ? shared! : at(p.data.buckets - 1) };
  };
  const selectHour = (value: Position | undefined) => {
    dismissHover();
    select(value);
    if (value) p.cursor?.keep(value.at);
  };
  const pinHour = (value: Point) => {
    selectHour(value);
    pin(value);
    keepPr(value.cell.pr ?? undefined);
  };
  const index = () => selected() ? indexOf(selected()!.at) : p.data.buckets - 1;
  const point = () => points().find(item => item.at === selected()?.at && item.row === selected()?.row);
  const readoutMedian = () => {
    const sample = point();
    return sample && medianOf(p.data.rows[sample.row], sample.cell);
  };
  const visiblePin = () => pinned() && points().find(item => sameObject(item, pinned()!));
  const observedPr = () => linkedPin()?.pr ?? visiblePin()?.cell.pr ?? retainedPr() ??
    (hover() || selection()?.at != null && selection()?.at === selected()?.at ? point()?.cell.pr : undefined);
  const selectedPr = () => {
    if (observedPr()) return observedPr();
    if (!p.relatedTask) return;
    const linked = Object.entries(p.data.subjects).filter(([, subject]) => subject.taskCode === p.relatedTask);
    if (linked.length === 1) return Number(linked[0][0]);
  };
  const selectedTask = () => p.data.subjects[String(selectedPr())]?.taskCode;
  const selectedCode = () => selectedTask() ?? `PR #${selectedPr()}`;
  createEffect(() => {
    const pr = observedPr();
    return pr == null ? undefined : p.data.subjects[String(pr)]?.taskCode;
  }, code => { p.onRelatedTask?.(code); });
  onCleanup(() => { p.onRelatedTask?.(); });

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
        <Show when={cell()}>{sample => <span>{sample().n} {sample().n === 1 ? 'sample' : 'samples'}<Show when={baseline()}>
          {' · '}{(sample().peakMs / baseline()!).toFixed(1)}× median
        </Show></span>}</Show>
      </div>
      <Show when={cell()}>{value => <>
        <Show when={value().pr || subject()}><div class="dv-subject">
          <Show when={value().pr}>{pr => <><span class="mono">#{pr()}</span>{" "}</>}</Show>
          <Show when={subject()?.taskCode}>{code => <><span class="mono">{code()}</span>{" "}</>}</Show>
          <span>{subject()?.taskTitle || subject()?.title}</span>
        </div></Show>
        <div class="dv-focus"><span>Recorded</span><span class="mono">{utcClock(value().atMs)}</span></div>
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

  return <section class="dv-sync" aria-label="Fleet delivery history" aria-busy={p.updating ? 'true' : undefined}
    data-path-selected={selectedPr() ? '' : undefined}>
    <Show when={retainedPr() != null ? p.selectionMount : undefined} keyed>{mount => <Portal mount={mount}>
      <Button kind="quiet" cls="live-selection-clear mono" label={`PR #${retainedPr()}`}
        name={`Clear selection for PR #${retainedPr()}`}
        onClick={() => clearFromPage(mount)}>
        <span>PR #{retainedPr()}</span><span aria-hidden="true">×</span>
      </Button>
    </Portal>}</Show>
    <div class="dv-key">
      <strong>{caption()}</strong>
      <span data-key="peak">Longest</span><span data-key="median">Median</span><span data-key="spike">≥3× median</span>
      <Show when={selectedPr()}><span class="dv-key-selected">
        <span class="dv-key-full">{selectedTask() ? 'Selected task' : 'Selected PR'}</span>
        <span class="dv-key-short" aria-hidden="true">Selected</span>
      </span></Show>
    </div>
    <div class="dv-readout">
      <time datetime={new Date(at(index())).toISOString()}>{hover() && !daily() ? day(at(index())) + ' ' : ''}{hour(at(index()))}{hover() ? ' UTC' : ''}</time>
      <Show when={p.updating} fallback={<>
        <Show when={hover() && point()}>{sample => <>
          <strong>{p.data.rows[sample().row].label}</strong>
          <b>{durationSeconds(sample().cell.peakMs / 1000)}</b>
          <span class="dv-readout-ratio">{readoutMedian() ? (sample().cell.peakMs / readoutMedian()!).toFixed(1) + '× median' : 'No baseline'}</span>
        </>}</Show>
        <Show when={selectedPr()}>
          <Show when={selection() && !hover() && observedPr()} fallback={<span class="dv-readout-task">{selectedCode()}</span>}>
            <Button kind="quiet" cls="dv-readout-task dv-clear" label={selectedCode()} name={`Clear selection for ${selectedCode()}`}
              onClick={() => { clearSelection(); chart.focus({ preventScroll: true }); }}>
              <span>{selectedCode()}</span><span aria-hidden="true">×</span>
            </Button>
          </Show>
        </Show>
      </>}>Updating history…</Show>
    </div>
    <Show when={!latest()}><p class="muted">No delivery measurements in this period.</p></Show>
    <div ref={chart} class="dv-grid" role={p.passive ? undefined : 'slider'} tabindex={p.passive ? undefined : 0}
      aria-label="Delivery time" aria-valuemin={0} aria-valuemax={p.data.buckets - 1} aria-valuenow={Math.max(0, Math.min(p.data.buckets - 1, index()))}
      aria-valuetext={`${interval(selected()?.at ?? at(index()))} · ${p.data.rows[selected()?.row ?? 0]?.label ?? ''} · ${point() ? fmt(point()?.cell.peakMs) : 'No samples'}`}
      onPointerLeave={dismissHover} onPointerCancel={dismissHover}
      onBlur={event => { if (!event.currentTarget.contains(event.relatedTarget as Node | null)) dismissHover(); }}
      onKeyDown={event => {
        if (event.target !== event.currentTarget || p.passive || isPinned()) return;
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
      <For each={plots()} keyed={false}>{(plot, row) => {
        const i = row;
        const cell = () => plot().cells.get(index());
        const markers = () => (selectedPr() ? p.data.paths[String(selectedPr())] ?? [] : []).filter(marker => marker.row === i);
        const y = (ms: number) => 92 - 82 * Math.min(1, logDuration(ms) / upper);
        const marker = () => markers().find(value => value.index === index()) ?? markers()[0];
        const durationAt = () => selectedPr() ? marker()?.valueMs : cell()?.peakMs;
        const openValue = () => {
          if (p.passive || isPinned()) return;
          const selected = marker(), pr = selectedPr();
          if (selected && pr) {
            const peak = plot().cells.get(selected.index);
            if (peak?.pr === pr && peak.peakMs === selected.valueMs) {
              pinHour({ row: i, at: at(selected.index), cell: peak });
              return;
            }
            selectHour({ row: i, at: at(selected.index) });
            pinLinked({ row: i, at: at(selected.index), pr, valueMs: selected.valueMs });
            keepPr(pr);
          } else if (cell()) {
            pinHour({ row: i, at: at(index()), cell: cell()! });
          }
        };
        return <div class="dv-stage" data-picked={selected()?.row === i ? 'true' : 'false'} data-linked={markers().length ? '' : undefined}>
          <strong class="dv-stage-name">{plot().stage.label}</strong>
          <div class="dv-graph"
            onPointerMove={event => {
              if (p.passive || isPinned() || event.pointerType === 'touch') return;
              const position = locate(event.currentTarget, i, event.clientX);
              p.cursor?.preview(position.at);
              setHover(position);
            }}
            onClick={event => {
              if (p.passive || isPinned()) return;
              const position = locate(event.currentTarget, i, event.clientX);
              const selectedCell = plot().cells.get(indexOf(position.at));
              const linked = markers().find(value => value.index === indexOf(position.at));
              const pr = selectedPr();
              if (linked && pr && (selectedCell?.pr !== pr || selectedCell.peakMs !== linked.valueMs)) {
                selectHour(position);
                pinLinked({ row: i, at: position.at, pr, valueMs: linked.valueMs });
                keepPr(pr);
              } else if (selectedCell) pinHour({...position, cell: selectedCell});
              else selectHour(position);
            }}>
            <Plot mode="delivery" hours={slots()} days={[]} max={upper} stack={plot().stack} />
            <For each={markers()}>{value => <i class="dv-linked-mark" aria-hidden="true" style={{
              left: x(value.index) + '%', width: `max(3px, ${78 / p.data.buckets}%)`, height: Math.max(5, 92 - y(value.valueMs)) + '%',
            }} />}</For>
          </div>
          <Show when={!p.passive && durationAt() != null} fallback={<span class="dv-stage-value mono">{fmt(durationAt())}</span>}>
            <button type="button" class="dv-stage-value mono" aria-haspopup="dialog" aria-label={plot().stage.label + ' ' + fmt(durationAt())}
              onClick={openValue}>{fmt(durationAt())}</button>
          </Show>
        </div>;
      }}</For>
      <Show when={onPlot()}><div class="dv-cursor" aria-hidden="true"><i style={{ left: x(index()) + '%' }} /></div></Show>
      <div class="dv-dates"><For each={dateTicks()}>{i => <span style={{ left: x(i) + '%' }}>{daily() ? hour(at(i)) : new Date(at(i)).getUTCDate()}</span>}</For></div>
    </div>
    <Show when={linkedPin()}>{sample => <ChartDetails label={p.data.rows[sample().row].label + ' · ' + interval(sample().at)}
      anchor={chart} close={() => pinLinked(undefined)}>
      <div class="dv-focus"><strong>PR #{sample().pr}</strong><b>{fmt(sample().valueMs)}</b></div>
      <div class="dv-subject">{p.data.subjects[String(sample().pr)]?.taskTitle ?? p.data.subjects[String(sample().pr)]?.title}</div>
      {p.details(p.data.repo, {
        stage: p.data.rows[sample().row].label, pr: sample().pr,
        fromMs: sample().at, toMs: sample().at + p.data.bucketMs, valueMs: sample().valueMs,
      })}
    </ChartDetails>}</Show>
    <Show when={pinned()}>{sample => <ChartDetails label={p.data.rows[sample().row].label + ' · ' + interval(sample().at)}
      anchor={chart} close={() => pin(undefined)} move={move} before={!!previous()} after={!!next()}>
      <Show when={visiblePin()} fallback={<p>Selected measurement is no longer available.</p>}>{value =>
        <div class="dv-inspect">{summary(value)}{p.details(p.data.repo, value().cell)}</div>}
      </Show>
    </ChartDetails>}</Show>
  </section>;
}
