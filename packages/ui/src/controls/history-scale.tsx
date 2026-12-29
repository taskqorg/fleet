import { createEffect, createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import { clock, day, exact, plural } from '../format.ts';
import { Button, Icon } from './primitives.tsx';
import { HistoryCalendar } from './history-calendar.tsx';

import { historyBucketCount, historyDay, historyDefaultSpan, historyEdge, historyMinute, historySpan, historyWidth,
  type HistoryInterval, type HistoryRange, type HistorySelection } from './history-period.ts';

const spans = [1, 2, 5, 10, 15, 30, 60, 120, 180, 360, 720, 1440, 2880, 4320, 10080, 20160, 43200]
  .map(minutes => minutes * historyMinute);
const buckets = Array.from({ length: historyBucketCount }, (_, i) => i);
const wheelPause = 120;
const wheelStep = 64;

/** The bound to draw and the response that supplied the bars are deliberately
 * separate while a gesture or the next summary is pending. */
export function HistoryScale(p: {
  range?: HistoryRange;
  intervals?: readonly HistoryInterval[];
  pending: boolean;
  selection?: HistorySelection;
  reset: number;
  onPreview: (active: boolean) => void;
  onPeriod: (period: HistoryRange | number, selection?: HistorySelection) => void;
  onSelection: (range: HistoryRange, selection?: HistorySelection) => void;
}) {
  const [draft, setDraft] = createSignal<HistoryRange>();
  const [draftSelection, setDraftSelection] = createSignal<HistorySelection>();
  const [dragSelection, setDragSelection] = createSignal<HistorySelection>();
  const [custom, setCustom] = createSignal<HistoryRange>();
  const [hover, setHover] = createSignal<number>();
  const [active, setActive] = createSignal(30);
  const [progress, setProgress] = createSignal(0);
  const [calendarFrom, setCalendarFrom] = createSignal<HTMLElement>();
  let plot: HTMLDivElement | undefined;
  let controls: HTMLDivElement | undefined;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let wheel: { axis: 'x' | 'y'; value: number; last: number; fired: boolean; declining: number; pulse: number } | undefined;
  let selectDrag: { id: number; first: number; range: HistoryRange } | undefined;
  let panDrag: { id: number; x: number; width: number; range: HistoryRange; selection?: HistorySelection; moved: boolean } | undefined;
  let suppressClick = false;

  const range = () => draft() ?? p.range;
  const selected = () => dragSelection() ?? (draft() ? draftSelection() : p.selection);
  const width = () => range() ? historyWidth(range()!) : 0;
  const availableSpans = () => {
    const saved = custom();
    return saved ? [...spans, historyWidth(saved)].sort((a, b) => a - b) : spans;
  };
  const nextSpan = (direction: number) => direction > 0
    ? availableSpans().find(span => span > width())
    : availableSpans().findLast(span => span < width());
  const bar = (i: number) => p.intervals?.[i];
  const peak = createMemo(() => Math.max(width() === historyDefaultSpan ? 6 : 1, ...(p.intervals ?? []).map(bin => bin.events)));
  const stale = () => !!draft() || p.pending;
  const timeAt = (i: number) => historyEdge(range()!, i);
  const dateAt = (t: number) => day(t);
  const stamp = (t: number) => width() >= historyDay ? dateAt(t) : width() < 60 * historyMinute ? clock(t) : clock(t).slice(0, 5);
  const binText = (i: number) => {
    const bin = stale() ? undefined : bar(i);
    return bin ? `${plural(bin.events, 'event')} · ${bin.errors} failed` : 'Count unavailable';
  };
  const binTime = (i: number) => `${exact(timeAt(i), true)} – ${exact(timeAt(i + 1), true)}`;

  const preview = (next?: HistoryRange, selection?: HistorySelection) => {
    setDraft(next);
    setDraftSelection(selection);
    p.onPreview(!!next);
  };
  const stopGesture = () => {
    clearTimeout(timer);
    wheel = undefined;
    setProgress(0);
    preview();
  };
  const finish = () => {
    const next = draft(), selection = draftSelection();
    stopGesture();
    if (next) p.onPeriod(next, selection);
  };
  createEffect(() => p.reset, () => {
    stopGesture();
    setCustom(undefined);
    setCalendarFrom(undefined);
    setHover(undefined);
  });
  const zoom = (direction: number, fraction: number, later = false) => {
    const current = range(), span = nextSpan(direction);
    if (!current || span === undefined || span === historyWidth(current)) return;
    const previous = custom();
    if (!spans.includes(historyWidth(current))) setCustom(current);
    const start = Math.round(current.since + (historyWidth(current) - span) * fraction);
    const until = Math.min(Date.now(), start + span);
    const next = previous && historyWidth(previous) === span ? previous : { since: until - span, until };
    if (later) preview(next);
    else p.onPeriod(next);
  };
  const shifted = (current: HistoryRange, selected: HistorySelection | undefined, columns: number) => {
    const span = historyWidth(current);
    let delta = Math.round(span * columns / historyBucketCount);
    if (selected) {
      const offset = Math.max(-selected.first, Math.min(columns, historyBucketCount - 1 - selected.last));
      selected = { first: selected.first + offset, last: selected.last + offset };
      delta = Math.round(span * (columns - offset) / historyBucketCount);
    }
    delta = Math.min(Math.max(0, Date.now() - current.until), delta);
    return { next: { since: current.since + delta, until: current.until + delta }, selection: selected };
  };
  const pan = (columns: number, later = false) => {
    const current = range();
    if (!current || !columns) return;
    const { next, selection } = shifted(current, selected(), columns);
    if (later) preview(next, selection);
    else if (next.since === current.since) p.onSelection(current, selection);
    else p.onPeriod(next, selection);
  };
  const fractionAt = (x: number) => {
    const rect = plot?.getBoundingClientRect();
    return rect?.width ? Math.min(1, Math.max(0, (x - rect.left) / rect.width)) : 1;
  };
  const columnAt = (x: number) => Math.min(59, Math.floor(fractionAt(x) * historyBucketCount));

  function onWheel(e: WheelEvent) {
    if (!range() || e.ctrlKey || e.metaKey || e.altKey || selectDrag || panDrag || calendarFrom()) return;
    const factor = e.deltaMode === 1 ? 32 : e.deltaMode === 2 ? 100 : 1;
    const x = (e.shiftKey && !e.deltaX ? e.deltaY : e.deltaX) * factor, y = e.shiftKey ? 0 : e.deltaY * factor;
    if (!x && !y) return;
    e.preventDefault();
    setHover(undefined);
    const axis = Math.abs(x) > Math.abs(y) ? 'x' : 'y';
    if (!wheel || e.timeStamp - wheel.last > 48 && axis !== wheel.axis) {
      wheel = { axis, value: 0, fired: false, last: e.timeStamp, declining: 0, pulse: 0 };
    }
    const gap = e.timeStamp - wheel.last;
    wheel.last = e.timeStamp;
    clearTimeout(timer);
    timer = setTimeout(finish, wheelPause);
    if (wheel.axis === 'x') {
      const cell = (plot?.clientWidth || controls?.clientWidth || 600) / historyBucketCount;
      wheel.value += x;
      const columns = Math.round(wheel.value / cell);
      if (columns) { pan(columns, true); wheel.value -= columns * cell; }
      setProgress(wheel.value / cell);
      return;
    }
    const pulse = Math.abs(y);
    const reversal = y * wheel.value < 0;
    if (reversal || wheel.fired && (gap >= 60 || wheel.declining >= 2 && pulse > wheel.pulse * 1.55)) {
      wheel.fired = false;
      wheel.value = 0;
    }
    wheel.declining = pulse < wheel.pulse ? wheel.declining + 1 : 0;
    wheel.pulse = pulse;
    if (wheel.fired || !y) return;
    wheel.value += y;
    if (Math.abs(wheel.value) >= wheelStep || e.deltaMode !== 0) {
      const fraction = e.currentTarget === plot ? fractionAt(e.clientX) : 1;
      zoom(Math.sign(wheel.value), fraction, true);
      wheel.fired = true;
      setProgress(0);
    } else setProgress(wheel.value / wheelStep);
  }
  const listenWheel = (el: HTMLDivElement) => {
    el.addEventListener('wheel', onWheel, { passive: false });
    onCleanup(() => el.removeEventListener('wheel', onWheel));
  };
  onCleanup(() => clearTimeout(timer));

  const choose = (current: HistoryRange, first: number, last: number) => {
    const selection = p.selection;
    p.onSelection(current, first === last && selection && first >= selection.first && first <= selection.last
      ? undefined : { first: Math.min(first, last), last: Math.max(first, last) });
  };
  const chartKey = (e: KeyboardEvent) => {
    if (e.ctrlKey || e.metaKey || e.altKey || e.shiftKey && e.key !== '+') return;
    const moves: Record<string, number> = { ArrowLeft: -1, ArrowRight: 1, PageUp: -60, PageDown: 60 };
    const move = moves[e.key];
    if (move === undefined && !['Escape', '0', '+', '=', '-'].includes(e.key)) return;
    e.preventDefault();
    e.stopPropagation();
    finish();
    if (move !== undefined) pan(move);
    else if (e.key === 'Escape' && calendarFrom()) closeCalendar();
    else if (e.key === 'Escape' && range()) p.onSelection(range()!);
    else if (e.key === '0') { setCustom(undefined); p.onPeriod(historyDefaultSpan); }
    else if (e.key !== 'Escape') zoom(e.key === '-' ? 1 : -1, (active() + 0.5) / historyBucketCount);
  };
  const closeCalendar = () => {
    const opener = calendarFrom();
    setCalendarFrom(undefined);
    queueMicrotask(() => {
      if (opener?.isConnected) opener.focus({ preventScroll: true });
      else controls?.querySelector('button')?.focus({ preventScroll: true });
    });
  };
  const openCalendar = (opener: HTMLElement) => {
    if (calendarFrom()) { closeCalendar(); return; }
    finish();
    setCalendarFrom(opener);
  };
  const endPan = (e: PointerEvent, commit: boolean) => {
    if (panDrag?.id !== e.pointerId) return;
    if (panDrag.moved) suppressClick = true;
    panDrag = undefined;
    if (commit) finish();
    else { preview(); setProgress(0); }
  };
  const contains = (i: number) => {
    const selection = selected();
    return !!selection && i >= selection.first && i <= selection.last;
  };

  return <>
    <Show when={range()}>
      <div ref={el => { plot = el; listenWheel(el); }} class={['history-plot', { 'history-plot-stale': stale() }]} role="group"
        aria-label="Timeline. Arrows move one bar, Page Up or Down moves one period, plus and minus zoom, Enter selects, Escape clears and 0 returns to now."
        onKeyDown={chartKey}
        onPointerDown={e => {
          if (e.button !== 0 || !e.isPrimary) return;
          finish();
          const first = columnAt(e.clientX);
          selectDrag = { id: e.pointerId, first, range: range()! };
          setActive(first);
          plot?.querySelectorAll('button')[first]?.focus({ preventScroll: true });
          e.currentTarget.setPointerCapture(e.pointerId);
          setDragSelection({ first, last: first });
        }}
        onPointerMove={e => {
          const i = columnAt(e.clientX);
          setHover(i);
          if (selectDrag?.id === e.pointerId) setDragSelection({ first: Math.min(selectDrag.first, i), last: Math.max(selectDrag.first, i) });
        }}
        onPointerLeave={() => setHover(undefined)}
        onPointerUp={e => {
          if (selectDrag?.id !== e.pointerId) return;
          const { first, range: start } = selectDrag;
          selectDrag = undefined;
          setDragSelection(undefined);
          choose(start, first, columnAt(e.clientX));
        }}
        onLostPointerCapture={e => {
          if (selectDrag?.id === e.pointerId) { selectDrag = undefined; setDragSelection(undefined); }
        }}>
        <For each={buckets}>{i => <button type="button" tabindex={active() === i ? 0 : -1}
          aria-label={`${binTime(i)} · ${binText(i)}`} aria-pressed={contains(i) ? 'true' : 'false'}
          class={{ 'history-bin-muted': !!selected() && !contains(i), 'history-bin-active': hover() === i }}
          onFocus={() => setActive(i)} onClick={e => { if (e.detail === 0) choose(range()!, i, i); }}>
          <span aria-hidden="true" class="history-bin" style={{ height: `${bar(i)?.events ? Math.max(5, bar(i)!.events / peak() * 100) : 0}%` }}>
            <span style={{ height: `${bar(i)?.errors ? Math.max(8, bar(i)!.errors / bar(i)!.events * 100) : 0}%` }} />
          </span>
        </button>}</For>
      </div>
    </Show>
    <div ref={el => { controls = el; listenWheel(el); }} class={['history-scale-controls', { 'history-scale-unbounded': !range() }]}
      onKeyDown={e => { if (e.key === 'Escape' && calendarFrom()) { e.stopPropagation(); closeCalendar(); } }}
      onPointerDown={e => {
        suppressClick = false;
        const current = range();
        if (!current || e.button !== 0 || !e.isPrimary || (e.target as HTMLElement).closest('.history-scale-ruler')) return;
        finish();
        panDrag = { id: e.pointerId, x: e.clientX, width: plot?.clientWidth || e.currentTarget.clientWidth, range: current, selection: selected(), moved: false };
      }}
      onPointerMove={e => {
        if (panDrag?.id !== e.pointerId) return;
        if (!e.buttons) { endPan(e, false); return; }
        const delta = panDrag.x - e.clientX;
        if (!panDrag.moved && Math.abs(delta) < 4) return;
        if (!panDrag.moved) e.currentTarget.setPointerCapture(e.pointerId);
        panDrag.moved = true;
        const columns = delta / panDrag.width * historyBucketCount;
        const { next, selection } = shifted(panDrag.range, panDrag.selection, Math.round(columns));
        setProgress(columns - Math.round(columns));
        preview(next, selection);
      }}
      onPointerLeave={e => { if (!panDrag?.moved) endPan(e, false); }}
      onPointerUp={e => endPan(e, true)}
      onLostPointerCapture={e => endPan(e, false)}>
      <div class="history-scale-start">
        <Button label={range() ? dateAt(range()!.since) : 'Any time'} icon="clock" kind="quiet"
          name={range() ? `Choose dates · ${exact(range()!.since)}` : 'Any time'} expanded={!!calendarFrom()}
          onClick={e => { if (!suppressClick || e.detail === 0) openCalendar(e.currentTarget as HTMLElement); }} />
        <Show when={range() && width() < historyDay}><span>{stamp(range()!.since)}</span></Show>
      </div>
      <Show when={range()}>
        <span class="history-scale-reading">{hover() === undefined ? stamp(timeAt(15)) : `${stamp(timeAt(hover()!))} – ${stamp(timeAt(hover()! + 1))}`}</span>
        <div class="history-scale-ruler" role="group" aria-label="Timeline scale"
          onKeyDown={e => {
            if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
            e.preventDefault(); finish(); zoom(e.key === 'ArrowLeft' ? -1 : 1, 1);
          }}>
          <Button cls="history-scale-less" label="Zoom in" icon="chevron-right" iconOnly kind="quiet"
            disabledReason={!nextSpan(-1) ? 'Shortest scale' : undefined} onClick={() => { finish(); zoom(-1, 1); }} />
          <Button label={historySpan(width())} name={`Choose dates · ${historySpan(width())}`} kind="quiet" expanded={!!calendarFrom()}
            onClick={e => openCalendar(e.currentTarget as HTMLElement)} />
          <Button label="Zoom out" icon="chevron-right" iconOnly kind="quiet"
            disabledReason={!nextSpan(1) ? 'Longest scale' : undefined} onClick={() => { finish(); zoom(1, 1); }} />
          <span class="history-scale-track" aria-hidden="true"><span style={{ transform: `translateX(${progress() * 120}%)` }} /></span>
        </div>
        <span class="history-scale-reading">{hover() === undefined ? stamp(timeAt(45)) : binText(hover()!)}</span>
        <div class="history-scale-end"><span data-tip="Time per bar"><Icon name="chart-no-axes-column" label="Time per bar" />{historySpan(width() / historyBucketCount)}</span><span>{stamp(range()!.until)}</span></div>
      </Show>
    </div>
    <Show when={calendarFrom()}>
      <HistoryCalendar initial={range()} close={closeCalendar} apply={period => { p.onPeriod(period); closeCalendar(); }} />
    </Show>
  </>;
}
