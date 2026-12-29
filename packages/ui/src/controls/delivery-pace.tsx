import { createEffect, createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import { Portal, type JSX } from '@solidjs/web';
import type { LiveDeliveryCell, LiveDeliveryHistoryReply, LiveDeliveryPrFlow } from '../../../../contracts/generated/ops.ts';
import { duration, durationSeconds, liveChartLabels, utcClock } from '../format.ts';
import { Plot } from '../patterns/live-indices.tsx';
import { ChartDetails } from './chart-details.tsx';
import { LiveChevron } from './live-chevron.tsx';
import { Button } from './primitives.tsx';

const { day, hour } = liveChartLabels('UTC');
const HOUR = 3_600_000;
const DAY_SEC = 86_400;
const fmt = (ms?: number) => ms == null ? '–' : duration(ms / 1000).text;
const fmtSec = (t: number) => t >= DAY_SEC
  ? `${Math.floor(t / DAY_SEC)}d ${Math.floor((t % DAY_SEC) / 3600)}h`
  : t >= 3600
    ? `${Math.floor(t / 3600)}h ${Math.floor((t % 3600) / 60)}m`
    : t >= 60 ? `${Math.floor(t / 60)}m` : `${Math.round(t)}s`;
const stampSec = (t: number) => {
  const d = new Date(t * 1000);
  const mon = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'][d.getUTCMonth()];
  return `${String(d.getUTCDate()).padStart(2, '0')} ${mon} ${String(d.getUTCHours()).padStart(2, '0')}:${String(d.getUTCMinutes()).padStart(2, '0')}`;
};
const clockSec = (t: number) => stampSec(t).slice(-5);

type Position = { row: number; at: number };
type Point = Position & { cell: LiveDeliveryCell };
export type LinkedDeliveryMeasurement = {
  stage: string;
  pr: number;
  fromMs: number;
  toMs: number;
  valueMs: number;
};
export type OpenPrFlowInput = {
  number: number;
  openedMs: number;
  taskCode?: string;
  stage?: string;
  sinceMs?: number;
};

type LinkedPoint = { row: number; at: number; pr: number; valueMs: number };
const sameObject = (a: Point, b: Point) => a.row === b.row && a.at === b.at &&
  a.cell.pr === b.cell.pr && a.cell.runId === b.cell.runId && a.cell.attempt === b.cell.attempt && (a.cell.pr != null || a.cell.runId != null || a.cell.atMs === b.cell.atMs);

const FLOW_STAGES = ['Open', 'CI → queue', 'Queue', 'Release', 'Install'] as const;
type FlowBar = {
  id: number;
  o: number;
  z: number;
  parts: [number, number, number][];
  open: boolean;
  stage: number;
  unknown: boolean;
  closed: boolean;
  done: boolean;
  retry: boolean;
  l: number;
  y: number;
  h: number;
  skip?: boolean;
  code?: string;
};
type FlowBin = {
  t: number;
  list: FlowBar[];
  counts: number[];
  n: number;
  older: number;
  before: number;
  after: number;
};

function flowState(bar: FlowBar, t: number) {
  return bar.parts.find(part => part[0] <= t && t < part[1]);
}

function buildFlowModel(
  flows: readonly LiveDeliveryPrFlow[],
  openPrs: readonly OpenPrFlowInput[],
  data: LiveDeliveryHistoryReply,
  starts: readonly (number | null)[],
  unfold: boolean,
) {
  const start = data.fromMs / 1000;
  const end = start + data.buckets * (data.bucketMs / 1000);
  const span = Math.max(1, end - start);
  const x = (t: number) => (t - start) / span;

  const byId = new Map<number, LiveDeliveryPrFlow>();
  const openByPr = new Map<number, OpenPrFlowInput>();
  for (const flow of flows) byId.set(flow.pr, flow);
  for (const op of openPrs) {
    openByPr.set(op.number, op);
    if (!byId.has(op.number)) {
      byId.set(op.number, { pr: op.number, openedMs: op.openedMs });
    }
  }

  const bars: FlowBar[] = [];
  const missing: number[] = [];
  const groups = new Map<number, FlowBar[]>();
  for (const flow of byId.values()) {
    const o = flow.openedMs / 1000;
    if (!Number.isFinite(o) || o >= end) continue;
    const active = openByPr.get(flow.pr);
    const isReleasing = active?.stage === 'releasing';
    const isInstalling = active?.stage === 'installing';
    const isActivePostMerge = isReleasing || isInstalling;
    const c = flow.prCiDoneMs ? flow.prCiDoneMs / 1000 : 0;
    const q = flow.enqueuedMs ? flow.enqueuedMs / 1000 : 0;
    let m = flow.mergedMs ? flow.mergedMs / 1000 : 0;
    let b = flow.releasedMs ? flow.releasedMs / 1000 : 0;
    if (isReleasing && !m && active?.sinceMs) m = active.sinceMs / 1000;
    if (isInstalling && !b && active?.sinceMs) {
      b = active.sinceMs / 1000;
      if (!m) m = b;
    }
    const t = flow.installedMs ? flow.installedMs / 1000 : 0;
    const closed = flow.closedMs ? flow.closedMs / 1000 : 0;
    const unknown = Boolean(m && !t && !isActivePostMerge && (b || m) < end);
    const stop = t || closed || (isActivePostMerge ? end : unknown ? (b || m) : end);
    if (stop <= start) continue;
    if (unknown) missing.push(flow.pr);

    const parts: [number, number, number][] = [];
    let last = o;
    let stage = 0;
    const step = (v: number, next: number) => {
      if (!v || v < last || v >= Math.min(stop, end)) return;
      if (v > last) parts.push([last, v, stage]);
      last = v;
      stage = next;
    };
    if (c && (!q || c < q) && (!m || c < m)) step(c, 1);
    if (q && (!m || q < m)) step(q, 2);
    step(m, 3);
    step(b, 4);
    const z = Math.min(stop, end);
    if (z > last) parts.push([last, z, stage]);
    if (!parts.length) continue;

    const open = stop >= end && !unknown;
    const bar: FlowBar = {
      id: flow.pr, o, z, parts, open, stage, unknown,
      closed: Boolean(closed && closed < end),
      done: Boolean(t && t < end),
      retry: Boolean(m && m < end && flow.retried),
      l: 0, y: 132, h: 4,
      code: data.subjects[String(flow.pr)]?.taskCode ?? openPrs.find(p => p.number === flow.pr)?.taskCode,
    };
    bars.push(bar);
    if (bar.done) {
      const list = groups.get(t) ?? [];
      list.push(bar);
      groups.set(t, list);
    }
  }
  bars.sort((a, b) => a.o - b.o || a.id - b.id);

  const at = (t: number): FlowBin => {
    const list = bars.filter(a => a.o <= t && t < a.z);
    const counts = FLOW_STAGES.map(() => 0);
    let older = 0;
    for (const a of list) {
      const st = flowState(a, t);
      if (st) {
        counts[st[2]]++;
        if (t - a.o >= DAY_SEC && st[2] === 0) older++;
      }
    }
    const after = counts[3] + counts[4];
    const before = Math.max(0, list.length - after - older);
    return { t, list, counts, n: list.length, older, before, after };
  };

  const bucketSec = data.bucketMs / 1000;
  const bins: FlowBin[] = Array.from({ length: data.buckets }, (_, i) => {
    const s = start + i * bucketSec;
    let best = at(s);
    for (const a of bars) {
      if (a.o > s && a.o < s + bucketSec) {
        const b = at(a.o);
        if (b.n > best.n) best = b;
      }
    }
    return best;
  });
  const tip = at(end - 0.1);
  const batches = [...groups].toSorted((a, b) => a[0] - b[0]);
  const big = batches.toSorted((a, b) => b[1].length - a[1].length)[0];
  let gap = 0;
  let gapMid = start + span / 2;
  for (let i = 1; i < batches.length; i++) {
    const diff = batches[i][0] - batches[i - 1][0];
    if (diff > gap) {
      gap = diff;
      gapMid = batches[i][0] - diff / 2;
    }
  }

  const done = bars.filter(a => a.done);
  const lengths = done.map(a => a.z - a.o).sort((a, b) => a - b);
  const med = lengths.length ? (lengths[lengths.length >> 1] + lengths[(lengths.length - 1) >> 1]) / 2 : null;
  const inst = bins.map((_, i) => done.filter(a => Math.floor((a.z - start) / bucketSec) === i));
  const maxBin = Math.max(1, ...bins.map(b => b.before + b.after));
  const old = bars.filter(a => a.open && a.stage === 0 && a.o < start - DAY_SEC);

  const foldOld = data.buckets === 24 && old.length > 0 && !unfold;
  const lanes: number[] = [];
  for (const a of bars) {
    if (foldOld && old.includes(a)) {
      a.skip = true;
      continue;
    }
    const l = lanes.findIndex(z => z <= a.o);
    a.l = l < 0 ? lanes.length : l;
    lanes[a.l] = a.z;
  }
  const laneCount = Math.max(1, lanes.length);
  const step = Math.min(5, (foldOld ? 76 : 110) / laneCount);
  for (const a of bars) {
    a.y = 132 + a.l * step;
    a.h = step;
  }
  const bottom = Math.ceil(132 + step * laneCount);
  const h = bottom + (foldOld ? 44 : 28);
  const startsSeries = bins.map((_, i) => starts[i] ?? null);
  const maxStarts = Math.max(1, ...startsSeries.filter((v): v is number => v != null));

  return {
    x, start, end, bars, batches, big, gap, gapMid, bins, tip, at, missing,
    done, med, inst, maxBin, old, foldOld, bottom, h, starts: startsSeries, maxStarts,
  };
}

type FlowModel = ReturnType<typeof buildFlowModel>;

function paintFlowCanvas(
  canvas: HTMLCanvasElement,
  m: FlowModel,
  sel: FlowBar | null,
  pos: number | null,
) {
  const w = canvas.clientWidth || 420;
  const dpr = window.devicePixelRatio || 1;
  canvas.width = Math.round(w * dpr);
  canvas.height = Math.round(m.h * dpr);
  const c = canvas.getContext('2d');
  if (!c) return;
  c.scale(dpr, dpr);

  const probe = document.createElement('span');
  probe.style.display = 'none';
  canvas.parentElement?.appendChild(probe);
  const tok = (name: string, fb: string) => {
    probe.style.color = `var(${name})`;
    const resolved = getComputedStyle(probe).color;
    return resolved || fb;
  };
  const fg = tok('--fg', 'rgb(236, 236, 236)');
  const muted = tok('--fg-muted', 'rgb(154, 154, 159)');
  const line = tok('--line', 'rgb(42, 42, 45)');
  const violet = tok('--estimated-fg', fg);
  const blue = tok('--running-fg', fg);
  const amber = tok('--attention-fg', fg);
  const green = tok('--success-fg', fg);
  const teal = tok('--id-teal', green);
  const queueMid = tok('--data-2', muted);
  const oldOpen = tok('--line', muted);
  const amberWash = tok('--attention-bg', amber);
  const fontSans = getComputedStyle(canvas).fontFamily || 'system-ui';
  probe.remove();

  const left = w < 390 ? 71 : 82;
  const right = w - 6;
  const width = Math.max(20, right - left);
  const x = (t: number) => left + width * m.x(t);
  const step = width / Math.max(1, m.bins.length);
  const rect = (rx: number, ry: number, rw: number, rh: number, color: string) => {
    c.fillStyle = color;
    c.fillRect(rx, ry, rw, rh);
  };
  const txt = (s: string, tx: number, ty: number, col = fg, align: CanvasTextAlign = 'left', sz = 12) => {
    c.fillStyle = col;
    c.font = `${sz}px ${fontSans}`;
    c.textAlign = align;
    c.fillText(s, tx, ty);
  };

  c.clearRect(0, 0, w, m.h);
  const group = sel ? (sel.done ? m.batches.find(b => b[0] === sel.z)?.[1] ?? [sel] : [sel]) : null;
  for (const y of [35, 94, 126, m.bottom]) rect(left, y, width, 1, line);

  if (m.gap > 14_400) {
    const gl = x(m.gapMid - m.gap / 2);
    const gr = x(m.gapMid + m.gap / 2);
    c.globalAlpha = 0.25;
    rect(gl, 0, gr - gl, 126, amberWash);
    c.globalAlpha = 1;
    rect(gl, 126, gr - gl, 2, amber);
  }

  txt('Starts', 1, 25, violet);
  txt('Pre-merge', 1, 65, blue);
  txt('Post-merge', 1, 81, amber);
  txt('Older', 1, 97, muted);
  txt('Installed', 1, 119, green);
  txt('PR paths', 1, 146, muted);

  const topIdx = m.bins.findIndex(b => b.before + b.after === m.maxBin);
  const startScale = 31 / Math.max(10, m.maxStarts);
  const barScale = 41 / Math.max(10, m.maxBin);
  m.bins.forEach((b, i) => {
    const l = left + i * step;
    const g = Math.min(2, step * 0.17);
    const bw = Math.max(1, step - g);
    const sv = m.starts[i];
    const sh = sv != null ? sv * startScale : 0;
    if (sh > 0) {
      c.globalAlpha = group ? 0.5 : 1;
      rect(l + g / 2, 35 - Math.max(1, sh), bw, Math.max(1, sh), violet);
      c.globalAlpha = 1;
    }
    const a = b.before * barScale;
    const z = b.after * barScale;
    if (a > 0) rect(l + g / 2, 88 - a, bw, a, blue);
    if (z > 0) rect(l + g / 2, 88 - a - z, bw, z, amber);
    if (b.older > 0) {
      const oh = Math.min(5, b.older / 8 + 1);
      rect(l + g / 2, 94 - oh, bw, oh, muted);
    }
    if (i === topIdx && m.maxBin > 0) {
      txt(String(m.maxBin), Math.min(right - 8, l + step / 2), 84 - a - z, fg, 'center', 11);
    }
  });

  const big = m.big;
  for (const [t, g] of m.batches) {
    c.globalAlpha = group && t !== sel?.z ? 0.27 : 1;
    const h = Math.min(28, g.length * 1.65 + 2);
    rect(Math.min(right - 2, x(t)), 126 - h, Math.min(3, Math.max(1.5, step)), h, green);
    if (big && t === big[0] && g.length >= 4) {
      txt(String(g.length), Math.min(right - 8, x(t)), 123 - h, green, 'center', 11);
    }
  }
  c.globalAlpha = 1;

  if (m.gap >= 4 * 3600 && m.bins.length === 24) {
    txt(`${fmtSec(m.gap)} no installs`, Math.min(right - 60, Math.max(left + 60, x(m.gapMid))), 59, fg, 'center', 11);
  }

  const pal = [blue, muted, queueMid, amber, teal];
  for (const a of m.bars) {
    if (a.skip) continue;
    const y = a.y;
    const bh = Math.max(1.5, a.h * 0.76);
    c.globalAlpha = group ? (group.includes(a) ? 1 : 0.32) : sel && sel !== a ? 0.23 : 1;
    for (const [s, t, k] of a.parts) {
      const xx = Math.max(left, x(s));
      const ex = Math.min(right, x(t));
      if (ex <= xx) continue;
      rect(xx, y, Math.min(right - xx, Math.max(0.7, ex - xx)), bh, pal[k]);
      if (k === 0 && s + DAY_SEC < t) {
        const oldX = Math.max(left, x(s + DAY_SEC));
        if (oldX < ex) rect(oldX, y, ex - oldX, bh, oldOpen);
      }
    }
    if (a.retry && a.o >= m.start) rect(x(a.o), y, 1.2, bh, fg);
    if (a.open) rect(right - 2, y, 2, bh, fg);
    if (a.unknown || a.closed) rect(x(a.z) - 1, y, 1, bh, muted);
  }
  c.globalAlpha = 1;

  if (m.foldOld) {
    txt('Earlier', 1, m.bottom + 14, muted);
    txt(`${m.old.length} unchanged   ›`, left, m.bottom + 14, muted);
  }
  if (group && sel?.done) {
    const px = x(sel.z);
    rect(px, 101, 1, m.bottom - 101, green);
    for (const a of group) rect(px - 2, a.y, 3, Math.max(2, a.h * 0.8), green);
  }
  if (pos != null && !(group && sel?.done)) {
    rect(left + pos * width, 1, 1, m.bottom, fg);
  }
  const ticks = w < 405 ? 2 : 4;
  for (let i = 0; i <= ticks; i++) {
    const t = m.start + (m.end - m.start) * i / ticks;
    const label = m.bins.length === 24 ? clockSec(t) : stampSec(t).slice(0, 6);
    txt(label, x(t), m.h - 9, muted, i === 0 ? 'left' : i === ticks ? 'right' : 'center');
  }
}

export function DeliveryPace(p: {
  data: LiveDeliveryHistoryReply;
  passive?: boolean;
  updating?: boolean;
  cursor?: { previewHour?: number; keptHour?: number; preview: (hour?: number) => void; keep: (hour?: number) => void };
  details: (repo: string, sample: LiveDeliveryCell | LinkedDeliveryMeasurement) => JSX.Element;
  onRelatedTask?: (code?: string) => void;
  relatedTask?: string;
  selectionMount?: HTMLElement;
  starts?: readonly (number | null)[];
  openPrs?: readonly OpenPrFlowInput[];
}) {
  let chart!: HTMLDivElement;
  let flowCanvas!: HTMLCanvasElement;
  const [selection, select] = createSignal<Position>();
  const [hover, setHover] = createSignal<Position>();
  const [pinned, pin] = createSignal<Point>();
  const [linkedPin, pinLinked] = createSignal<LinkedPoint>();
  const [keptPr, keepPr] = createSignal<number>();

  // Delivery H+ state
  const [stageDurationsOpen, setStageDurationsOpen] = createSignal(false);
  const [unfoldOld, setUnfoldOld] = createSignal(false);
  const [evidenceOpen, setEvidenceOpen] = createSignal(false);
  const [flowPin, setFlowPin] = createSignal(false);
  const [flowSel, setFlowSel] = createSignal<FlowBar | null>(null);
  const [flowPos, setFlowPos] = createSignal<number | null>(null);
  const [flowIdx, setFlowIdx] = createSignal(-1);
  const [canvasWidth, setCanvasWidth] = createSignal(0);

  const flowModel = createMemo(() => buildFlowModel(
    p.data.prFlows ?? [],
    p.openPrs ?? [],
    p.data,
    p.starts ?? [],
    unfoldOld(),
  ));
  const hasFlow = () => (p.data.prFlows?.length ?? 0) > 0 || (p.openPrs?.length ?? 0) > 0;

  onSettled(() => {
    if (!flowCanvas) return;
    const obs = new ResizeObserver(() => setCanvasWidth(flowCanvas.clientWidth));
    obs.observe(flowCanvas);
    return () => obs.disconnect();
  });

  createEffect(
    () => [flowModel(), flowSel(), flowPos(), canvasWidth(), hasFlow()] as const,
    ([m, sel, pos, , active]) => {
      if (!flowCanvas || !active) return;
      paintFlowCanvas(flowCanvas, m, sel, pos);
    },
  );

  // Sync external hour cursor into flow canvas when not pinned
  createEffect(
    () => [p.cursor?.previewHour ?? p.cursor?.keptHour, flowModel()] as const,
    ([extHour, m]) => {
      if (flowPin()) return;
      if (extHour == null) {
        setFlowSel(null);
        setFlowIdx(-1);
        setFlowPos(null);
        return;
      }
      const i = Math.floor((extHour / 1000 - m.start) / (p.data.bucketMs / 1000));
      if (i >= 0 && i < m.bins.length) {
        setFlowIdx(i);
        setFlowPos((i + 0.5) / m.bins.length);
      }
    },
  );

  const flowInfo = createMemo(() => {
    const m = flowModel();
    const idx = flowIdx();
    const sel = flowSel();
    const pos = flowPos();
    const b = idx >= 0 ? m.bins[idx] : m.tip;
    const t = pos == null ? m.end - 0.1 : Math.round((m.start + pos * (m.end - m.start)) * 1000) / 1000;
    if (sel) {
      if (sel.done) {
        const batch = m.batches.find(g => g[0] === sel.z)?.[1] ?? [sel];
        const linked = batch.filter(item => item.code).length;
        return `#${sel.id} · ${stampSec(sel.z)} · ${batch.length} installed together\n${linked}/${batch.length} PRs linked`;
      }
      const part = flowState(sel, t);
      const stText = part ? `${FLOW_STAGES[part[2]]} · ${fmtSec(Math.max(0, Math.floor(t - part[0])))}` : '';
      return `#${sel.id}${stText ? ' · ' + stText : ''}${sel.retry ? ' · Retry' : ''}\n${stampSec(sel.o)} → ${stampSec(sel.z)} · ${sel.open ? 'In progress' : sel.closed ? 'Closed' : 'Unknown'}`;
    }
    if (idx >= 0 && b) {
      const sv = m.starts[idx];
      return `${stampSec(b.t)} · ${sv == null ? '–' : sv} starts · ${m.inst[idx].length} installed\nPeak ${b.n} · ${b.before} pre · ${b.after} post · ${b.older} open ≥24h`;
    }
    const gapPart = m.gap > 0 ? `Max gap ${fmtSec(m.gap)}` : 'No install gap';
    const batchPart = m.big ? `Max batch ${m.big[1].length} PR` : 'No batches';
    return `${gapPart} · ${batchPart}\n${m.tip.older} open ≥24h`;
  });

  const flowPicks = createMemo(() => {
    if (!flowPin()) return [];
    const m = flowModel();
    const sel = flowSel();
    const pos = flowPos();
    const idx = flowIdx();
    const slice = sel?.done
      ? { t: sel.z - 0.1, list: m.batches.find(g => g[0] === sel.z)?.[1] ?? [sel] }
      : sel
        ? m.at(m.start + (pos ?? 0.99) * (m.end - m.start))
        : (idx >= 0 ? m.bins[idx] : m.tip);
    return slice.list.toSorted((a, b) => (flowState(a, slice.t)?.[0] ?? 0) - (flowState(b, slice.t)?.[0] ?? 0))
      .map(bar => {
        const s = flowState(bar, slice.t);
        return {
          bar,
          label: `${bar.code ? bar.code + ' · ' : ''}${s ? FLOW_STAGES[s[2]] : 'Open'}`,
          age: s ? fmtSec(Math.max(0, Math.round(slice.t - s[0]))) : '–',
          t: slice.t,
        };
      });
  });

  const resetFlow = () => {
    if (flowPin()) p.cursor?.keep();
    setFlowPin(false);
    p.cursor?.preview();
    setFlowSel(null);
    setFlowPos(null);
    setFlowIdx(-1);
  };

  const pickFlow = (e: PointerEvent | MouseEvent) => {
    const m = flowModel();
    const r = flowCanvas.getBoundingClientRect();
    const left = r.width < 390 ? 71 : 82;
    const y = e.clientY - r.top;
    const pos = Math.max(0, Math.min(0.999999, (e.clientX - r.left - left) / Math.max(1, r.width - left - 6)));
    const t = m.start + pos * (m.end - m.start);
    let sel: FlowBar | null = null;
    let nextPos = pos;
    if (y >= 132 && y < m.bottom) {
      const candidates = m.bars.filter(a => !a.skip && y >= a.y && y < a.y + a.h);
      const score = (a: FlowBar) => Math.max(a.o - t, 0, t - a.z);
      const nearest = candidates.sort((a, b) => score(a) - score(b))[0];
      if (nearest && score(nearest) * (r.width - left - 6) / Math.max(1, m.end - m.start) <= 2) {
        sel = nearest;
        nextPos = m.x(Math.min(sel.z - 0.1, Math.max(t, sel.o)));
      }
    }
    if (y >= 98 && y <= 128 && m.batches.length) {
      const nearest = m.batches.reduce((a, b) => Math.abs(a[0] - t) < Math.abs(b[0] - t) ? a : b);
      if (Math.abs(m.x(nearest[0]) - pos) * (r.width - left - 6) < 6) {
        sel = nearest[1][0];
        nextPos = m.x(nearest[0]);
      }
    }
    const idx = Math.min(m.bins.length - 1, Math.max(0, Math.floor(nextPos * m.bins.length)));
    setFlowSel(sel);
    setFlowPos(nextPos);
    setFlowIdx(idx);
    p.cursor?.preview((m.start + idx * (p.data.bucketMs / 1000)) * 1000);
  };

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
        if (flowPin()) resetFlow();
        else if (selection() || keptPr()) clearSelection();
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
  // Finished checks per hour: failed at the bottom, passed above. An hour without an entry is unknown and stays empty.
  const checks = createMemo(() => {
    const hours = p.data.checks ?? [];
    const failed = hours.reduce((n, c) => n + c.failed, 0), total = hours.reduce((n, c) => n + c.failed + c.passed, 0);
    return {
      by: new Map(hours.map(c => [c.index, c])),
      stack: new Map(hours.map(c => [c.index, { values: [c.failed, c.passed] }])),
      max: 1.5 * Math.max(1, ...hours.map(c => c.failed + c.passed)), // room above the tallest bar for the peak label
      worst: hours.reduce<typeof hours[number] | undefined>((top, c) => c.failed > (top?.failed ?? 0) ? c : top, undefined),
      share: total ? Math.round(100 * failed / total) : undefined,
    };
  });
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
  const observedPr = () => flowSel()?.id ?? linkedPin()?.pr ?? visiblePin()?.cell.pr ?? retainedPr() ??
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

  return <section class={['dv-sync', hasFlow() && !stageDurationsOpen() ? 'duration-off' : ''].filter(Boolean)}
    aria-label="Fleet delivery history" aria-busy={p.updating ? 'true' : undefined}
    data-path-selected={selectedPr() ? '' : undefined}>
    <Show when={retainedPr() != null ? p.selectionMount : undefined} keyed>{mount => <Portal mount={mount}>
      <Button kind="quiet" cls="live-selection-clear mono" label={`PR #${retainedPr()}`}
        name={`Clear selection for PR #${retainedPr()}`}
        onClick={() => clearFromPage(mount)}>
        <span>PR #{retainedPr()}</span><span aria-hidden="true">×</span>
      </Button>
    </Portal>}</Show>

    <Show when={hasFlow()}>
      <section class="hp" onKeyDown={e => {
        if (e.key === 'Escape') { resetFlow(); return; }
        if (e.target !== flowCanvas || p.passive) return;
        const m = flowModel();
        if (e.key === 'Enter' || e.key === ' ') {
          e.preventDefault();
          if (flowPin()) { resetFlow(); return; }
          const idx = flowIdx() < 0 ? m.bins.length - 1 : flowIdx();
          setFlowIdx(idx);
          setFlowPos((idx + 0.5) / m.bins.length);
          setFlowPin(true);
          p.cursor?.keep((m.start + idx * (p.data.bucketMs / 1000)) * 1000);
        } else if (e.key === 'ArrowLeft' || e.key === 'ArrowRight') {
          e.preventDefault();
          setFlowSel(null);
          const cur = flowIdx() < 0 ? m.bins.length : flowIdx();
          const idx = Math.min(m.bins.length - 1, Math.max(0, cur + (e.key === 'ArrowRight' ? 1 : -1)));
          setFlowIdx(idx);
          setFlowPos(m.x(m.bins[idx].t));
          if (flowPin()) p.cursor?.keep((m.start + idx * (p.data.bucketMs / 1000)) * 1000);
          else p.cursor?.preview((m.start + idx * (p.data.bucketMs / 1000)) * 1000);
        }
      }}>
        <div class="hp-label">
          <strong>{flowModel().done.length} installed</strong>
          <span>· {flowModel().tip.n} in progress{flowModel().med != null ? ` · ${fmtSec(flowModel().med!)} median` : ''}<Show when={checks().share != null}> · <span class="dv-check-text">{checks().share}% checks failed</span></Show></span>
          <Show when={flowModel().missing.length > 0}>
            <button type="button" class="hp-count" aria-expanded={evidenceOpen() ? 'true' : 'false'}
              aria-label={`${flowModel().missing.length} PRs missing installation records`}
              onClick={() => setEvidenceOpen(!evidenceOpen())}>◐ {flowModel().missing.length}</button>
          </Show>
        </div>
        <canvas ref={flowCanvas} tabindex={p.passive ? undefined : 0}
          style={{ height: `${flowModel().h / 16}rem` }}
          aria-label="PR flow. Arrow keys to select an hour, Enter to pin"
          onPointerMove={e => { if (!p.passive && !flowPin() && e.pointerType !== 'touch') pickFlow(e); }}
          onPointerLeave={() => { if (!p.passive && !flowPin()) resetFlow(); }}
          onClick={e => {
            if (p.passive) return;
            const m = flowModel();
            if (m.foldOld && e.clientY - flowCanvas.getBoundingClientRect().top >= m.bottom) {
              setUnfoldOld(true);
              return;
            }
            pickFlow(e);
            setFlowPin(true);
            if (flowIdx() >= 0) p.cursor?.keep((m.start + flowIdx() * (p.data.bucketMs / 1000)) * 1000);
          }} />
        <Show when={unfoldOld() && flowModel().old.length > 0}>
          <button type="button" class="hp-fold" onClick={() => setUnfoldOld(false)}>− Collapse older PRs</button>
        </Show>
        <div class="hp-read">
          <span>{flowInfo()}</span>
          <Show when={flowPin()}><button type="button" aria-label="Close" onClick={resetFlow}>×</button></Show>
        </div>
        <Show when={evidenceOpen() && flowModel().missing.length > 0}>
          <div class="hp-evidence">Install time unavailable · {flowModel().missing.map(n => `#${n}`).join('  ')}</div>
        </Show>
        <Show when={flowPin() && flowPicks().length > 0}>
          <div class="hp-picks">
            <For each={flowPicks()} keyed={item => item.bar.id}>{item =>
              <button type="button" aria-pressed={flowSel()?.id === item().bar.id ? 'true' : 'false'}
                onClick={() => { setFlowSel(item().bar); setFlowPos(flowModel().x(item().t)); }}>
                <span class="mono">#{item().bar.id}</span>
                <span>{item().label}</span>
                <span class="mono">{item().age}</span>
              </button>
            }</For>
          </div>
        </Show>
        <button type="button" class="hp-toggle" aria-expanded={stageDurationsOpen() ? 'true' : 'false'}
          onClick={() => setStageDurationsOpen(!stageDurationsOpen())}>
          <LiveChevron />Stage durations
        </button>
      </section>
    </Show>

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
      <Show when={p.data.checks?.length}><div class="dv-stage">
        <strong class="dv-stage-name">Checks<small class="dv-check-text">Failed</small></strong>
        <div class="dv-graph" data-checks=""
          onPointerMove={event => {
            if (p.passive || isPinned() || event.pointerType === 'touch') return;
            const position = locate(event.currentTarget, selected()?.row ?? 0, event.clientX);
            p.cursor?.preview(position.at);
            setHover(position);
          }}
          onClick={event => { if (!p.passive && !isPinned()) selectHour(locate(event.currentTarget, selected()?.row ?? 0, event.clientX)); }}>
          <Plot mode="checks" hours={slots()} days={[]} max={checks().max} stack={checks().stack} />
          <Show when={checks().worst}>{worst => <span class="dv-check-max mono" aria-hidden="true" style={{ left: x(worst().index) + '%', bottom: 100 * (worst().failed + worst().passed) / checks().max + '%' }}>{worst().failed}</span>}</Show>
        </div>
        {(hour => <span class="dv-stage-value mono" title={hour() ? `${hour()!.failed} of ${hour()!.failed + hour()!.passed} checks failed` : 'No data for this hour'}>{hour() ? `${hour()!.failed}/${hour()!.failed + hour()!.passed}` : '–'}</span>)(() => checks().by.get(index()))}
      </div></Show>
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
