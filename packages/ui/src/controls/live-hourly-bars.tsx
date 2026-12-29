import { createEffect, createMemo, For, onCleanup, Show } from 'solid-js';
import { utcClock } from '../format.ts';

const HOUR = 3_600_000;

export type LiveHourCursor = {
  hours: 24 | 168;
  toMs: number;
  selected?: number;
  preview?: (hour?: number) => void;
  keep?: (hour?: number) => void;
  readout?: (value?: { label: string; text: string }) => void;
};

export type LiveBarSample = {
  value: number | null;
  unplotted?: string;
  partial?: boolean;
  reason?: string;
  related?: boolean;
  /** Pressure of the reading: a coloured tip on its column, named in the readout. */
  level?: 'attention' | 'danger';
};

type Scale = readonly [linear: number, max: number];
export const liveBarScales = {
  runs: [60, 60],
  done: [8, 24],
  failed: [2, 2],
  Starts: [12, 48],
  CPU: [100, 1000],
  RAM: [100, 100],
  Disk: [100, 100],
} as const satisfies Record<string, Scale>;

function height(value: number, [linear, max]: Scale) {
  if (max === linear) return Math.min(1, value / max);
  if (value <= linear) return .72 * value / linear;
  return Math.min(1, .72 + .28 * Math.log(value / linear) / Math.log(max / linear));
}

/** A compact UTC series. The caller supplies observations and an independently authorized relation, when known. */
export function LiveHourlyBars(p: {
  label: string;
  cursor: LiveHourCursor;
  samples?: readonly LiveBarSample[];
  scale?: Scale;
  /** Resource readings in the logarithmic extension of the retained scale. */
  markResourcePeaks?: boolean;
  describeScale?: boolean;
  format: (value: number) => string;
  onInspect?: (hour: number, preview: boolean) => void;
  onPin?: (hour: number, anchor: HTMLElement) => void;
}) {
  let canvas!: HTMLCanvasElement;
  const index = () => Math.round(((p.cursor.selected ?? p.cursor.toMs - HOUR) -
    (p.cursor.toMs - p.cursor.hours * HOUR)) / HOUR);
  const dateAt = (i: number) => p.cursor.toMs - (p.cursor.hours - i) * HOUR;
  const active = () => index() >= 0 && index() < p.cursor.hours;
  const samples = () => p.samples?.length === p.cursor.hours && p.samples.some(sample => sample.value != null || sample.unplotted != null)
    ? p.samples : undefined;
  const scale = createMemo<Scale>(() => {
    if (p.scale) return p.scale;
    const max = Math.max(1e-9, ...(samples() ?? []).map(sample => sample.value ?? 0));
    return [max, max];
  });
  const describe = (i: number) => {
    const s = samples()?.[i];
    const measured = s?.value != null ? (s.partial ? 'At least ' : '') + p.format(s.value) : s?.unplotted ?? 'Unavailable';
    const qualifier = s?.value == null ? undefined : s.value > scale()[1] ? 'Above the chart scale'
      : (p.markResourcePeaks || p.describeScale) && scale()[0] < scale()[1] && s.value > scale()[0] ? 'Logarithmic extension' : undefined;
    const level = s?.level && (s.level === 'danger' ? 'Critical' : 'Warning');
    return [utcClock(dateAt(i)), measured, level, s?.reason, qualifier, s?.related ? 'Related to the selected task' : undefined].filter(Boolean).join(' · ');
  };
  const missing = createMemo(() => {
    const points = samples(), ranges: { start: number; length: number }[] = [];
    if (!points) return ranges;
    for (let i = 0; i < points.length;) {
      if (points[i].value != null) { i++; continue; }
      const start = i++;
      while (i < points.length && points[i].value == null) i++;
      ranges.push({ start, length: i - start });
    }
    return ranges;
  });
  createEffect(() => [samples(), scale(), p.markResourcePeaks] as const, ([points, domain, markResourcePeaks]) => {
    if (!canvas || !points?.length) return;
    const paint = () => {
      const w = canvas.clientWidth, h = canvas.clientHeight, dpr = window.devicePixelRatio || 1;
      if (!w || !h) return;
      canvas.width = Math.round(w * dpr);
      canvas.height = Math.round(h * dpr);
      const ctx = canvas.getContext('2d');
      if (!ctx) return;
      ctx.scale(dpr, dpr);
      const probe = document.createElement('i');
      probe.hidden = true;
      canvas.parentElement!.append(probe);
      const color = (token: string) => {
        probe.style.color = `var(${token})`;
        return getComputedStyle(probe).color;
      };
      const neutral = color('--fg-muted');
      const faint = color('--fg-faint');
      const linked = color('--running-fg');
      const surface = color('--surface');
      const tips = { attention: color('--attention-fg'), danger: color('--danger-fg') };
      probe.remove();
      const cell = w / points.length;
      const gap = points.length === 24 && cell >= 2 ? Math.min(1, cell / 4) : 0;
      points.forEach((point, i) => {
        if (point.value == null) return;
        const v = point.value;
        ctx.fillStyle = point.related ? linked : v === 0 ? faint : neutral;
        ctx.globalAlpha = v === 0 ? .55 : 1;
        const size = v === 0 ? 1 : Math.max(h * .07, h * height(v, domain));
        const width = points.length === 168 && v > 0 ? Math.min(.55, cell) : cell - gap;
        const x = (i + .5) * cell - width / 2;
        ctx.fillRect(x, h - size, width, size);
        if (markResourcePeaks && point.level) {
          const critical = point.level === 'danger';
          const tip = Math.min(size, critical ? 6 : 3);
          ctx.fillStyle = tips[point.level];
          ctx.fillRect(x, h - size, width, tip);
          // Critical also differs without colour: a thin gap splits its tip.
          if (critical && tip > 3) {
            ctx.fillStyle = surface;
            ctx.fillRect(x, h - size + 2, width, 1);
          }
        }
        if (!point.related && domain[0] < domain[1] && v > domain[0]) {
          if (markResourcePeaks) {
            ctx.strokeStyle = surface;
            ctx.lineWidth = 1 / dpr;
            ctx.beginPath();
            ctx.moveTo(x, .34 * h);
            ctx.lineTo(x + width, .24 * h);
            ctx.stroke();
          } else {
            ctx.fillStyle = surface;
            ctx.fillRect(x, .28 * h, width, 1 / dpr);
          }
        }
      });
    };
    const resize = new ResizeObserver(paint);
    const theme = new MutationObserver(paint);
    const scheme = matchMedia('(prefers-color-scheme: dark)');
    resize.observe(canvas);
    theme.observe(document.documentElement, { attributes: true });
    scheme.addEventListener('change', paint);
    paint();
    return () => { resize.disconnect(); theme.disconnect(); scheme.removeEventListener('change', paint); };
  });
  const pointerIndex = (target: HTMLElement, x: number) => {
    const box = target.getBoundingClientRect();
    return Math.max(0, Math.min(p.cursor.hours - 1, Math.floor(p.cursor.hours * (x - box.left) / box.width)));
  };
  const show = (i: number, preview: boolean) => {
    if (p.onInspect) p.onInspect(dateAt(i), preview);
    else p.cursor.readout?.({ label: p.label, text: describe(i) });
  };
  let previewing = false;
  const clear = (force = false) => {
    if (force || previewing) p.cursor.preview?.();
    previewing = false;
    if (!p.onInspect) p.cursor.readout?.();
  };
  onCleanup(() => { if (previewing) clear(); });
  return <span class="live-hourly-bars" data-ui="live-hourly-bars" data-hours={p.cursor.hours} data-samples={samples() ? '' : undefined}>
    <Show when={samples()} fallback={<span class="live-hourly-dash" role="img" aria-label={p.label + ' unavailable'}>—</span>}>
      <canvas ref={canvas} aria-hidden="true" />
      <For each={missing()} keyed={false}>{range => <span class="live-hourly-gap" aria-hidden="true"
        style={{ left: range().start / p.cursor.hours * 100 + '%', width: range().length / p.cursor.hours * 100 + '%' }} />}</For>
      <Show when={active()}><i class="live-hourly-hair" aria-hidden="true" style={{ left: (index() + .5) / p.cursor.hours * 100 + '%' }} /></Show>
      <span class="live-hourly-input" role={p.cursor.keep ? 'slider' : 'img'} aria-label={p.label}
        aria-description={p.describeScale ? (scale()[0] === scale()[1] ? `Linear scale, maximum ${scale()[1]}` :
          `Linear up to ${scale()[0]}, logarithmic above, maximum ${scale()[1]}`) : undefined}
        tabindex={p.cursor.keep ? 0 : undefined} aria-valuemin={p.cursor.keep ? 0 : undefined}
        aria-valuemax={p.cursor.keep ? p.cursor.hours - 1 : undefined}
        aria-valuenow={p.cursor.keep ? Math.max(0, Math.min(p.cursor.hours - 1, index())) : undefined}
        aria-valuetext={p.cursor.keep && active() ? describe(index()) : undefined}
        onPointerMove={e => {
          if (e.pointerType !== 'mouse' || !p.cursor.preview) return;
          const i = pointerIndex(e.currentTarget, e.clientX);
          previewing = true;
          p.cursor.preview(dateAt(i)); show(i, true);
        }}
        onPointerLeave={() => clear()}
        onPointerCancel={() => clear()}
        onBlur={() => clear()}
        onFocus={() => { if (active() && p.cursor.keep && !p.onInspect) show(index(), false); }}
        onPointerUp={e => {
          if (e.pointerType !== 'touch' || !p.onInspect || !p.cursor.keep) return;
          const i = pointerIndex(e.currentTarget, e.clientX);
          clear(true);
          p.cursor.keep(dateAt(i));
          show(i, false);
        }}
        onClick={e => {
          if (!p.cursor.keep || (p.onInspect && e instanceof PointerEvent && e.pointerType === 'touch')) return;
          const i = pointerIndex(e.currentTarget, e.clientX);
          clear(true); p.cursor.keep(dateAt(i)); show(i, false);
          p.onPin?.(dateAt(i), e.currentTarget);
        }}
        onKeyDown={e => {
          if (!p.cursor.keep) return;
          if (e.key === 'Escape') { e.preventDefault(); clear(true); p.cursor.keep?.(); return; }
          const step = e.key === 'ArrowLeft' ? -1 : e.key === 'ArrowRight' ? 1 : e.key === 'PageUp' ? -24 : e.key === 'PageDown' ? 24 : 0;
          if (!step && !['Home', 'End', 'Enter', ' '].includes(e.key)) return;
          e.preventDefault();
          const next = e.key === 'Home' ? 0 : e.key === 'End' ? p.cursor.hours - 1 : Math.max(0, Math.min(p.cursor.hours - 1, index() + step));
          clear(true);
          p.cursor.keep?.(dateAt(next));
          show(next, false);
          if (e.key === 'Enter' || e.key === ' ') p.onPin?.(dateAt(next), e.currentTarget);
        }} />
    </Show>
  </span>;
}
