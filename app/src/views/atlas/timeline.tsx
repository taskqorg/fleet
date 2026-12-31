import { For, createMemo, createSignal, onSettled } from 'solid-js';
import { Button, PickMenu, RangeInput } from '../../../../packages/ui/src/index.ts';
import { action, type Mark } from './model.ts';

export const minSpan = 60_000;
export const speeds = [1, 5, 10, 30, 120] as const;
export const repeatModes = ['bounce', 'once', 'loop'] as const;
export type RepeatMode = typeof repeatModes[number];
export type Speed = typeof speeds[number];
export type RangeHandle = 'history' | 'start' | 'move' | 'end';
export type Direction = -1 | 1;

export const clamp = (value: number, min: number, max: number) => Math.max(min, Math.min(max, value));
export const utc = (at: number, precision = 0) => new Date(at).toISOString().slice(11, precision ? 23 : 19);

export function advance(offset: number, direction: Direction, elapsed: number, span: number, mode: RepeatMode) {
  if (mode === 'once') {
    const next = clamp(offset + direction * elapsed, 0, span);
    return { offset: next, direction, stopped: direction === 1 ? next === span : next === 0 };
  }
  if (mode === 'loop') {
    const next = ((direction === 1 ? offset : span - offset) + elapsed) % span;
    return { offset: direction === 1 ? next : span - next, direction, stopped: false };
  }
  const period = span * 2;
  const phase = ((direction === 1 ? offset : period - offset) + elapsed) % period;
  return { offset: phase <= span ? phase : period - phase, direction: (phase < span ? 1 : -1) as Direction, stopped: false };
}

export function adjustWindow(
  window: { start: number; span: number; history: number; floor: number; end: number; offset: number },
  handle: RangeHandle, delta: number,
) {
  const { start, span, history, floor, end, offset } = window;
  const last = start + span;
  switch (handle) {
    case 'history': return { start, span, offset, history: clamp(history + delta, floor, start) };
    case 'move': return { start: clamp(start + delta, history, end - span), span, offset, history };
    case 'start': {
      const first = clamp(start + delta, history, last - minSpan);
      return { start: first, span: last - first, offset: clamp(start + offset - first, 0, last - first), history };
    }
    case 'end': {
      const nextSpan = clamp(last + delta, start + minSpan, end) - start;
      return { start, span: nextSpan, offset: clamp(offset, 0, nextSpan), history };
    }
  }
}

export function through(rows: readonly Mark[], at: number) {
  let left = 0, right = rows.length;
  while (left < right) {
    const middle = (left + right) >>> 1;
    if (rows[middle].at <= at) left = middle + 1;
    else right = middle;
  }
  return left;
}

const dateTime = (at: number) => new Date(at).toISOString().replace('T', ' ').replace('Z', ' UTC');

export const duration = (ms: number) => {
  const minutes = Math.floor(ms / 60_000);
  return minutes ? (minutes >= 60 ? Math.floor(minutes / 60) + 'h' : '') + minutes % 60 + 'm' : Math.round(ms / 1000) + 's';
};

export function Timeline(p: {
  floor: number; history: number; end: number; start: number; span: number;
  all: readonly Mark[]; activity: readonly Mark[]; selected?: string;
  offset: number; direction: Direction; playing: boolean; speed: Speed; mode: RepeatMode; solo: boolean;
  play: () => void; reverse: () => void; changeSpeed: (speed: Speed) => void; repeat: () => void;
  seek: (offset: number) => void; soloToggle: () => void; latest: () => void; open: (ids: string[], offset: number) => void;
  adjust: (handle: RangeHandle, delta: number) => void; begin: () => void; finish: () => void;
}) {
  let overview: HTMLDivElement | undefined;
  let drag: { handle: RangeHandle; x: number; scale: number } | undefined;
  const [width, setWidth] = createSignal(0);
  const scale = () => Math.max(1, p.end - p.floor);
  const ratio = (t: number) => clamp((t - p.floor) / scale(), 0, 1);
  const bars = createMemo(() => {
    const count = Math.max(1, Math.min(180, Math.floor(width() / 2)));
    const data = Array.from({ length: count }, () => ({ count: 0, error: false }));
    for (const mark of p.all) {
      const bin = data[Math.min(count - 1, Math.floor(ratio(mark.at) * count))];
      bin.count++;
      bin.error ||= mark.outcome === 'error' || mark.outcome === 'refused';
    }
    const peak = Math.max(1, ...data.map(b => b.count));
    return data.map(b => ({ height: Math.sqrt(b.count / peak) * 100, error: b.error }));
  });
  const dots = createMemo(() => {
    const buckets: Mark[][] = [];
    for (const mark of p.activity) {
      const last = buckets.at(-1);
      if (last && (mark.at - last[0].at) / p.span < .008) last.push(mark);
      else buckets.push([mark]);
    }
    return buckets.map(rows => ({
      lead: rows.find(r => r.id === p.selected) ?? rows.find(r => r.outcome === 'error' || r.outcome === 'refused') ?? rows[0],
      ids: rows.map(r => r.id),
    }));
  });
  const boundary = (kind: RangeHandle) => ({
    history: p.history, start: p.start, move: p.start + p.span / 2, end: p.start + p.span,
  })[kind];
  const handles: [RangeHandle, string][] = [
    ['history', 'History start'], ['start', 'Activity start'], ['move', 'Move activity'], ['end', 'Activity end'],
  ];
  const limits = (kind: RangeHandle): [number, number] => {
    if (kind === 'history') return [p.floor, p.start];
    if (kind === 'start') return [p.history, p.start + p.span - minSpan];
    if (kind === 'end') return [p.start + minSpan, p.end];
    return [p.history + p.span / 2, p.end - p.span / 2];
  };
  const positions = createMemo(() => {
    const gap = 25, padding = 12;
    const positions: number[] = [];
    for (const [index, [kind]] of handles.entries()) {
      positions.push(clamp(ratio(boundary(kind)) * width(), index ? positions[index - 1] + gap : padding,
        width() - padding - (handles.length - 1 - index) * gap));
    }
    return positions;
  });
  onSettled(() => {
    const observer = new ResizeObserver(([entry]) => setWidth(entry.contentRect.width));
    if (overview) observer.observe(overview);
    return () => observer.disconnect();
  });

  return <div class="atlas-scale" aria-label="Atlas timeline">
    <div class="atlas-play-row">
      <div class="atlas-transport">
        <Button label={p.direction > 0 ? 'Reverse playback' : 'Play forward'} icon={p.direction > 0 ? 'arrow-right' : 'arrow-left'} iconOnly
          kind="quiet" onClick={p.reverse} />
        <Button label={p.playing ? 'Pause' : 'Play'} name={p.playing ? 'Pause' : 'Play'} icon={p.playing ? 'pause' : 'play'}
          kind="quiet" cls="atlas-play" onClick={p.play}>
          <span class="atlas-play-label">{p.playing ? 'Pause' : 'Play'}</span>
        </Button>
        <PickMenu label="Playback speed" icon="clock" value={String(p.speed)} options={speeds.map(speed => [String(speed), speed + '×'])}
          onChange={speed => p.changeSpeed(Number(speed) as Speed)} />
        <Button label={p.mode[0].toUpperCase() + p.mode.slice(1)} name={'Playback mode: ' + p.mode} kind="quiet" onClick={p.repeat} />
        <time class="atlas-cursor-clock" aria-label="Playback time UTC">{utc(p.start + Math.floor(p.offset / 100) * 100)}</time>
      </div>
      <time class="atlas-endpoint" aria-label="Activity start UTC">{utc(p.start)}</time>
      <div class="atlas-activity-track">
        <div class="atlas-cursor-line" aria-hidden="true" />
        <RangeInput min="0" max={p.span} step="1" aria-label="Playback cursor UTC"
          value={p.offset} aria-valuetext={utc(p.start + p.offset, 3)} onInput={event => p.seek(event.currentTarget.valueAsNumber)}
          onKeyDown={event => {
            if (!['ArrowRight', 'ArrowLeft', 'ArrowUp', 'ArrowDown'].includes(event.key)) return;
            event.preventDefault();
            const sign = event.key === 'ArrowRight' || event.key === 'ArrowUp' ? 1 : -1;
            p.seek(clamp(p.offset + sign * (event.shiftKey ? 10_000 : 1000), 0, p.span));
          }} />
        <div class="atlas-cursor-position" aria-hidden="true" style={{ translate: (100 * p.offset / p.span) + '% 0' }}><i /></div>
        <For each={dots()}>{dot => <span class="atlas-dot-position" data-outcome={dot.lead.outcome}
          style={{ left: (100 * (dot.lead.at - p.start) / p.span) + '%',
            '--atlas-dot-stack': dot.ids.slice(1, 5).map((_, i) => '0 ' + (i % 2 ? 1 : -1) * (Math.floor(i / 2) + 1) * 4 + 'px currentColor').join(',') || 'none' }}>
          <Button cls="atlas-activity-dot" label="•" kind="quiet"
            name={utc(dot.lead.at, 3) + ' · ' + action(dot.lead) + (dot.ids.length > 1 ? ' · ' + dot.ids.length + ' events' : '')}
            pressed={dot.ids.includes(p.selected ?? '')} onClick={() => p.open(dot.ids, dot.lead.at - p.start)} />
        </span>}</For>
      </div>
      <time class="atlas-endpoint" aria-label="Activity end UTC">{utc(p.start + p.span)}</time>
    </div>
    <div class="atlas-overview-row">
      <div class="atlas-overview-controls">
        <span class="atlas-trail-label" title={'History start ' + dateTime(p.history)}><span class="atlas-duration-label">Trail </span>{duration(Math.max(0, p.start - p.history))}</span>
        <span class="atlas-activity-label" title="Activity duration"><span class="atlas-duration-label">Activity </span>{duration(p.span)}</span>
        <Button label="Solo" kind="quiet" pressed={p.solo} onClick={p.soloToggle} />
        <Button label="Latest" kind="quiet" onClick={p.latest} />
      </div>
      <div class="atlas-overview-track" ref={el => { overview = el; }} aria-label="History overview UTC">
        <div class="atlas-histogram" aria-hidden="true">
          <For each={bars()}>{bar => <i class={bar.error ? 'atlas-bin-error' : undefined} style={{ height: bar.height + '%' }} />}</For>
        </div>
        <div class="atlas-interval-band atlas-history-band" aria-hidden="true" style={{ left: (100 * ratio(p.history)) + '%' }} />
        <div class="atlas-interval-band atlas-activity-band" aria-hidden="true"
          style={{ left: (100 * ratio(p.start)) + '%', width: (100 * (ratio(p.start + p.span) - ratio(p.start))) + '%' }} />
        <For each={handles}>{([kind, label], index) => <span class="atlas-overview-handle" role="slider" tabindex={0}
          aria-label={label} aria-valuemin={limits(kind)[0]} aria-valuemax={limits(kind)[1]} aria-valuenow={boundary(kind)}
          aria-valuetext={dateTime(boundary(kind))} data-handle={kind}
          style={{ left: positions()[index()] + 'px' }}
          onPointerDown={event => {
            if (event.button !== 0 || !event.isPrimary || !width()) return;
            event.currentTarget.setPointerCapture(event.pointerId);
            p.begin();
            const crowded = p.span / scale() * width() < 50;
            const trim = kind === 'start' || kind === 'end';
            // Close trim handles work at fragment scale. Move still traverses the day.
            const interval = crowded && trim && !event.shiftKey ? Math.max(p.span, 60_000) : scale();
            drag = { handle: kind, x: event.clientX, scale: interval / width() };
          }}
          onPointerMove={event => {
            if (!drag || !event.currentTarget.hasPointerCapture(event.pointerId)) return;
            p.adjust(drag.handle, Math.round((event.clientX - drag.x) * drag.scale));
          }}
          onLostPointerCapture={() => { drag = undefined; p.finish(); }}
          onKeyDown={event => {
            const keys = ['ArrowLeft', 'ArrowDown', 'ArrowRight', 'ArrowUp', 'Home', 'End', 'PageDown', 'PageUp'];
            const key = keys.indexOf(event.key);
            if (key < 0) return;
            event.preventDefault();
            const delta = key < 4 ? (key < 2 ? -1 : 1) * (event.shiftKey ? 60_000 : 1000)
              : key < 6 ? limits(kind)[key - 4] - boundary(kind)
              : (key === 6 ? -1 : 1) * 60 * 60_000;
            p.begin(); p.adjust(kind, delta); p.finish();
          }} />}</For>
      </div>
    </div>
  </div>;
}
