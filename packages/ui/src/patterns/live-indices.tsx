import { createEffect, createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { Ops } from '../../../../contracts/generated/ops.ts';
import { Button, ErrorBanner, Icon } from '../controls/primitives.tsx';
import { duration, liveChartLabels, money, percent } from '../format.ts';
import { capOf } from '../charts.tsx';

export type LiveIndicesData = Ops['analytics_live_indices']['reply'];
type Reply = LiveIndicesData;
type Flow = Reply['flow'][number];
type Lead = NonNullable<Reply['lead']>[number];
type Waste = NonNullable<Reply['waste']>[number];
type WindowHours = 24 | 168;
type ChartKind = 'flow' | 'lead' | 'cost';
export type LiveIndicesSelection = { hour?: number; window?: WindowHours; excludeHuman?: boolean; releasesOnly?: boolean; details?: boolean };
const HOUR = 3_600_000;
// Waiting groups in stack order, bottom to top, above the moving tasks: the machine acts next, then a person, then
// nobody (stuck), then work that is parked. Tones follow the state mapping (controls/state-badge.md, wait reasons).
const reasonKeys = ['preparing', 'pending_wake', 'awaiting_acceptance', 'blocked_problem', 'no_run_or_wake', 'paused', 'unknown'] as const;
const reasonNames: Record<string, string> = {
  blocked_problem: 'Blocked', awaiting_acceptance: 'Awaiting acceptance', pending_wake: 'Pending wake',
  paused: 'Paused or held', preparing: 'Preparing', no_run_or_wake: 'No run or wake', unknown: 'Unknown',
};
const share = (n: number | null | undefined) => n == null ? '–' : percent(n, 1).text;
const usd = (n: number | null | undefined) => n == null ? '–' : money(n).text;
const stalled = (point: Flow | undefined) => Boolean(point?.eligible) && point!.moving === 0;
const lowFlow = (point: Flow | undefined) => point?.share != null && point.share <= 0.05;
const reasonKey = (reason: string) => reason === 'held' ? 'paused' : Object.hasOwn(reasonNames, reason) ? reason : 'unknown';
const sumReasons = (p: Flow | undefined, key: string) => p?.reasons.reduce((n, r) =>
  n + (reasonKey(r.reason) === key ? r.tasks : 0), 0) ?? 0;
const preparingWait = (reason: string) => reason === 'auth' ? 'authentication' : reason === 'placement' ? 'host placement' : reason;
const stageKeys = ['queuedMs', 'agentMs', 'humanMs', 'deliveryMs'] as const;
const stageNames = ['Queued', 'Agent work', 'Human wait', 'Delivery'];
const spendKeys = ['deliveredUsd', 'inProgressUsd', 'failedUsd', 'unattributedUsd'] as const;
const spendNames = ['Delivered in releases', 'In progress', 'Failed / retries', 'Unattributed spend'];
const ms = (value?: number | null) => value == null ? '–' : duration(value / 1000).text;
const leadCap = 24 * HOUR;
const leadScaleOffset = 5 * 60_000;
const diagnosticLeadTicks = [
  { value: 15 * 60_000, label: '15m' }, { value: HOUR, label: '1h' },
  { value: 4 * HOUR, label: '4h' }, { value: leadCap, label: '1d' },
];
const stackTop = .10, stackBottom = .92;
const leadY = (value: number, cap: number) => stackBottom - (stackBottom - stackTop) *
  Math.log1p(Math.min(value, cap) / leadScaleOffset) / Math.log1p(cap / leadScaleOffset);

type StackPoint = { values: (number | null)[]; tail?: number; burn?: boolean };
type Mode = 'delivery' | 'checks' | 'flow' | 'reasons' | 'lead' | 'cost';
const sum = (values: (number | null | undefined)[]) => values.reduce<number>((total, value) => total + (value ?? 0), 0);
const knownSpend = (point?: Waste) => {
  if (!point) return null;
  const values = spendKeys.map(key => point[key]);
  const total = sum(values);
  if (point.incompleteRuns && total === 0) return null;
  return values.some(value => value != null) ? total : null;
};
const burn = (point?: Waste) => point?.releases === 0 && ((knownSpend(point) ?? 0) > 0 || (point.billedUsd ?? 0) > 0);
/** One canvas layer. `max` is the top of the value axis; `days` are the hour indexes where a local day starts. */
export function Plot(p: { mode: Mode; hours: number[]; flow?: Map<number, Flow>; stack?: Map<number, StackPoint>; max: number; days: number[] }) {
  let canvas!: HTMLCanvasElement;
  const paint = (data: [number[], Map<number, Flow> | undefined, Map<number, StackPoint> | undefined, number, Mode, number[]]) => {
    const [hours, flow, stack, max, mode, days] = data;
    const w = canvas.clientWidth, h = canvas.clientHeight, dpr = window.devicePixelRatio;
    if (!w || !h || !hours.length) return;
    canvas.width = Math.round(w * dpr);
    canvas.height = Math.round(h * dpr);
    const ctx = canvas.getContext('2d');
    if (!ctx) return;
    ctx.scale(dpr, dpr);
    const probe = document.createElement('i');
    probe.hidden = true;
    canvas.parentElement!.append(probe);
    const colors = new Map<string, string>();
    const token = (key: string) => {
      const cached = colors.get(key);
      if (cached) return cached;
      probe.style.color = 'var(' + key + ')';
      const color = getComputedStyle(probe).color;
      colors.set(key, color);
      return color;
    };
    const cell = w / hours.length;
    const barWidth = cell - Math.min(2, Math.floor(cell / 3));
    const pitch = parseFloat(getComputedStyle(document.documentElement).fontSize) * .375 * Math.SQRT2;
    const gaps = (missing: (at: number) => boolean) => {
      ctx.save();
      ctx.beginPath();
      hours.forEach((at, i) => {
        if (missing(at)) ctx.rect(i * cell, h - 8, cell, 8);
      });
      ctx.clip();
      ctx.strokeStyle = token('--fg-faint');
      ctx.lineWidth = 1;
      ctx.beginPath();
      for (let x = 0; x < w + 8; x += pitch) {
        ctx.moveTo(x, h - 8);
        ctx.lineTo(x - 8, h);
      }
      ctx.stroke();
      ctx.restore();
    };
    const dayLines = () => {
      ctx.fillStyle = token('--line');
      days.forEach(i => { if (i) ctx.fillRect(Math.round(i * cell), 0, 1, h); });
    };
    if (mode === 'reasons') {
      // Absolute task counts on one scale for the whole window, so a growing backlog is a growing bar.
      dayLines();
      gaps(at => flow?.get(at)?.eligible == null);
      hours.forEach((at, i) => {
        const point = flow?.get(at);
        if (!point?.eligible || !max) return;
        const x = (i + .5) * cell - barWidth / 2, width = barWidth;
        let y = h;
        const bar = (tasks: number, key: string) => {
          const size = Math.min(y, h * tasks / max);
          const top = Math.round(y - size), height = Math.round(y) - top;
          ctx.fillStyle = token('--li-' + key);
          // No run and no wake is the stall itself: the danger tone, hatched to tell it from a named blocker.
          if (key === 'no_run_or_wake') {
            ctx.globalAlpha = .4; ctx.fillRect(x, top, width, height); ctx.globalAlpha = 1;
            if (height > 0) {
              ctx.save();
              ctx.beginPath();
              ctx.rect(x, top, width, height);
              ctx.clip();
              ctx.strokeStyle = ctx.fillStyle;
              ctx.lineWidth = 1.4;
              // Match the legend: 45-degree strokes, four CSS pixels apart.
              const step = 4 * Math.SQRT2;
              ctx.beginPath();
              for (let k = Math.floor((x + top) / step) * step; k <= x + width + top + height; k += step) {
                ctx.moveTo(k - top, top);
                ctx.lineTo(k - top - height, top + height);
              }
              ctx.stroke();
              ctx.restore();
            }
          } else ctx.fillRect(x, top, width, height);
          y -= size;
        };
        bar(point.moving, 'moving');
        for (const key of reasonKeys) bar(sumReasons(point, key), key);
      });
      probe.remove();
      return;
    }
    const bars = mode === 'delivery' || mode === 'checks'; // plain bars: no guides, no hatched gaps, never thinner than a pixel
    const stackPlot = bars || mode === 'lead' || mode === 'cost';
    const top = stackPlot ? h * stackTop : 2;
    const bottom = stackPlot ? h * stackBottom : h - 2;
    const yAt = mode === 'lead' ? (v: number) => h * leadY(v, max)
      : (v: number) => bottom - (bottom - top) * Math.min(v, max) / max;
    dayLines();
    if (!bars) gaps(at => stackPlot ? !stack?.has(at) : flow?.get(at)?.share == null);
    ctx.strokeStyle = token('--line');
    ctx.lineWidth = 1;
    const guides = mode === 'lead' ? [...diagnosticLeadTicks.map(tick => tick.value), max] : [max / 2, max];
    if (!bars) [0, ...guides].forEach(v => {
      const y = yAt(v);
      ctx.beginPath(); ctx.moveTo(0, y); ctx.lineTo(w, y); ctx.stroke();
    });
    if (stackPlot) {
      const keys = mode === 'delivery' ? ['peak','spike'] : mode === 'checks' ? ['spike','peak'] : mode === 'lead' ? stageKeys : spendKeys;
      const width = barWidth;
      hours.forEach((at, i) => {
        const point = stack?.get(at);
        if (!point) return;
        const center = (i + .5) * cell, x = center - width / 2;
        let total = 0;
        point.values.forEach((value, k) => {
          const bottom = yAt(total);
          total += value ?? 0;
          ctx.fillStyle = token('--li-' + keys[k]);
          if (value != null && value > 0) {
            const size = bottom - yAt(total);
            const painted = bars ? Math.max(1, size) : size;
            ctx.fillRect(x, bottom - painted, width, painted);
          }
        });
        if (total === 0 && point.values.some(value => value === 0)) {
          ctx.fillStyle = token('--fg-muted');
          ctx.fillRect(x, bottom - 1, width, 1);
        }
        if (total > max || (point.tail ?? 0) > max) {
          ctx.fillStyle = token('--fg-muted');
          ctx.fillRect(center - 2, 0, 4, 2);
        }
        if (point.burn) {
          ctx.fillStyle = token('--attention-fg');
          ctx.beginPath(); ctx.moveTo(center, h - 7); ctx.lineTo(center - 2.5, h - 1);
          ctx.lineTo(center + 2.5, h - 1); ctx.fill();
        }
      });
    } else {
      ctx.fillStyle = token('--danger-fg');
      hours.forEach((at, i) => {
        if (!stalled(flow?.get(at))) return;
        const x = Math.round(i * cell);
        ctx.fillRect(x, h - 4, Math.max(1, Math.round((i + 1) * cell) - x), 4);
      });
    }
    ctx.strokeStyle = token(mode === 'flow' ? '--running-fg' : mode==='delivery'?'--fg':'--fg-muted');
    ctx.fillStyle = ctx.strokeStyle;
    ctx.lineWidth = mode === 'delivery' ? 1.8 : mode === 'flow' ? 1.6 : 1.25;
    let last: [number, number] | null = null;
    hours.forEach((at, i) => {
      const value = mode === 'flow' ? flow?.get(at)?.share : stack?.get(at)?.tail;
      if (value == null) { last = null; return; }
      const x = (i + .5) * cell, y = yAt(value);
      if (last) {
        ctx.beginPath(); ctx.moveTo(...last); ctx.lineTo(x, y);
        if(mode==='delivery'){ctx.save();ctx.lineWidth=3.5;ctx.strokeStyle=token('--surface');ctx.stroke();ctx.restore()}
        ctx.stroke();
      } else {
        ctx.fillRect(x - 1, y - 1, 2, 2);
      }
      last = [x, y];
    });
    probe.remove();
  };
  createEffect(() => [p.hours, p.flow, p.stack, p.max, p.mode, p.days] as Parameters<typeof paint>[0], data => {
    const draw = () => paint(data);
    const resize = new ResizeObserver(draw);
    const theme = new MutationObserver(draw);
    resize.observe(canvas);
    theme.observe(document.documentElement, { attributes: true });
    const scheme = matchMedia('(prefers-color-scheme: dark)');
    scheme.addEventListener('change', draw);
    draw();
    onCleanup(() => { resize.disconnect(); theme.disconnect(); scheme.removeEventListener('change', draw); });
  });
  return <canvas ref={canvas} aria-hidden="true" />;
}

export function LiveIndices(p: {
  data?: Reply | null; error?: boolean; stale?: boolean;
  recentWorkExpired?: boolean; retry?: () => void; timezone?: string; wall?: boolean;
  composition?: { intake: JSX.Element; figures: JSX.Element; diagnostics: JSX.Element };
  initial?: LiveIndicesSelection; selection?: LiveIndicesSelection;
  cursor?: {hour?: number; preview: (hour?: number) => void};
  onSelection?: (selection: LiveIndicesSelection) => void;
}) {
  const [localHover, setLocalHover] = createSignal<number>();
  const hover = () => p.cursor ? p.cursor.hour : localHover();
  const setHover = (hour?: number) => p.cursor ? p.cursor.preview(hour) : setLocalHover(hour);
  const [localSelection, setSelection] = createSignal<LiveIndicesSelection>(p.initial ?? {});
  const selection = () => p.selection ?? localSelection();
  const details = () => Boolean(selection().details);
  const size = () => p.wall ? 24 : selection().window ?? 24;
  const withoutHuman = () => !p.wall && Boolean(selection().excludeHuman);
  const select = (next: LiveIndicesSelection) => {
    setSelection(next);
    p.onSelection?.(next);
  };
  const pick = (hour?: number) => select({ ...selection(), hour });
  let restoreAfterRetry = false;
  let flowHeading: HTMLHeadingElement | undefined;
  let flowPlot: HTMLDivElement | undefined;
  const retry = () => { restoreAfterRetry = true; p.retry?.(); };
  createEffect(() => Boolean(p.data) && !p.error, ready => {
    if (!ready || !restoreAfterRetry) return;
    restoreAfterRetry = false;
    requestAnimationFrame(() => {
      if (document.activeElement === document.body) flowHeading?.focus({preventScroll: true});
    });
  });
  const labels = createMemo(() => liveChartLabels(p.timezone));
  const day = (n: number) => labels().day(n);
  const time = (n: number) => labels().hour(n);
  const hours = createMemo(() => {
    const data = p.data;
    if (!data) return [];
    const end = Date.parse(data.to);
    const start = Math.max(Date.parse(data.from), end - size() * HOUR);
    return Array.from({length: (end - start) / HOUR}, (_, i) => start + i * HOUR);
  });
  const flow = createMemo(() => new Map<number, Flow>(p.data?.flow.map(x => [Date.parse(x.from), x])));
  const lead = createMemo(() => new Map<number, Lead>(p.data?.lead?.map(x => [Date.parse(x.from), x])));
  const waste = createMemo(() => new Map<number, Waste>(p.data?.waste?.map(x => [Date.parse(x.from), x])));
  const hasReleases = createMemo(() => hours().some(hour => (lead().get(hour)?.milestones?.onSite ?? 0) > 0));
  const releasesOnly = () => !p.wall && hasReleases() && Boolean(selection().releasesOnly);
  const leadCohort = (point?: Lead) => releasesOnly() ? point?.releasesOnly : point;
  const leadStats = (point?: Lead) => {
    const cohort = leadCohort(point);
    return withoutHuman() ? cohort?.cycle : cohort?.lead;
  };
  const pickedIndex = () => p.wall ? -1 : hours().indexOf(selection().hour ?? NaN);
  const index = () => {
    const preview = p.wall ? -1 : hours().indexOf(hover() ?? NaN);
    const kept = pickedIndex();
    return preview >= 0 ? preview : kept >= 0 ? kept : hours().length - 1;
  };
  const at = () => hours()[index()];
  const f = () => flow().get(at());
  const leadPoint = () => lead().get(at());
  const l = () => leadStats(leadPoint());
  const firstPass = () => leadCohort(leadPoint())?.firstPass;
  const w = () => waste().get(at());
  const preparing = () => f()?.reasons.flatMap(r => r.reason === 'preparing' && r.waitReason
    ? [`${r.tasks} ${preparingWait(r.waitReason)}`] : []).join(', ');
  const visibleFlow = createMemo(() => hours().flatMap(h => {
    const point = flow().get(h);
    return point ? [point] : [];
  }));
  const reasons = createMemo(() => reasonKeys.filter(key => visibleFlow().some(pt => sumReasons(pt, key))));
  const compact = () => !!p.composition && !p.wall && !details();
  const flowMax = createMemo(() => compact() ? 1 : Math.min(1, Math.max(.2, Math.ceil(Math.max(0, ...visibleFlow().map(x => x.share ?? 0)) * 10) / 10)));
  const openMax = createMemo(() => compact() ? 50 : Math.max(0, ...visibleFlow().map(x => x.eligible)));
  const leadAxisMax = () => compact() ? 14 * leadCap : leadCap;
  const leadTicks = () => compact() ? [...diagnosticLeadTicks, { value: leadAxisMax(), label: '14d' }] : diagnosticLeadTicks;
  const leadStack = createMemo(() => new Map(hours().flatMap(h => {
    const value = leadStats(lead().get(h));
    return value ? [[h, {values: stageKeys.map(key => value[key]), tail: value.p90Ms}]] as const : [];
  })));
  const costStack = createMemo(() => new Map(hours().flatMap(h => {
    const value = waste().get(h);
    return value ? [[h, {values: spendKeys.map(key => value[key]), burn: burn(value)}]] as const : [];
  })));
  const costMax = createMemo(() => compact() ? 60 : capOf([...costStack().values()].map(x => sum(x.values)), {fence: Infinity}));
  const stallHours = () => {
    let n = 0;
    for (let i = index(); i >= 0 && stalled(flow().get(hours()[i])); i--) n++;
    return n;
  };
  const hourOnly = () => `${time(at())}–${time(at() + HOUR)}`;
  const formatHour = () => `${day(at())} · ${time(at())}–${time(at() + HOUR)}`;
  const atPointer = (e: MouseEvent & {currentTarget: HTMLElement}) => {
    const {left, width} = e.currentTarget.getBoundingClientRect();
    const offset = Math.floor((e.clientX - left) / width * hours().length);
    return hours()[Math.max(0, Math.min(hours().length - 1, offset))];
  };
  const days = createMemo(() => hours().flatMap((h, i) => i && day(h) !== day(hours()[i - 1]) ? [i] : []));
  const reset = () => { setHover(undefined); pick(); };
  const changeWindow = (value: WindowHours) => {
    setHover(undefined);
    const current = selection(), end = Date.parse(p.data?.to ?? '');
    const start = Math.max(Date.parse(p.data?.from ?? ''), end - value * HOUR);
    const hour = current.hour;
    select({ ...current, window: value, hour: hour != null && hour >= start && hour < end ? hour : undefined });
  };
  const step = (by: number) => {
    const kept = pickedIndex(), latest = hours().length - 1;
    pick(hours()[Math.max(0, Math.min(latest, (kept < 0 ? latest : kept) + by))]);
  };
  const keys: Record<string, () => void> = {
    ArrowLeft: () => step(-1), ArrowDown: () => step(-1), ArrowRight: () => step(1), ArrowUp: () => step(1),
    PageDown: () => step(-24), PageUp: () => step(24), Home: () => pick(hours()[0]), End: reset, Escape: reset,
  };
  const flowSummary = () => share(f()?.share);
  const leadTitle = () => withoutHuman() ? 'Cycle Time' : 'Lead Time';
  const leadSummary = () => ms(l()?.p50Ms);
  const closes = () => {
    const n = f()?.closedTasks;
    return n == null ? '' : `${n} closed this hour`;
  };
  const leadSamples = () => {
    const point = leadPoint();
    const timed = leadCohort(point)?.sampleCount;
    const milestones = point?.milestones;
    const composition = milestones ? [
      [milestones.onSite, 'on site'],
      [releasesOnly() ? 0 : milestones.merged, 'merged'],
      [releasesOnly() ? 0 : milestones.done, 'done'],
    ] as const : [];
    const count = milestones ? composition.reduce((total, [n]) => total + n, 0) : timed ?? (p.data?.lead ? 0 : undefined);
    if (count == null) return '';
    const details = composition.flatMap(([n, label]) => n ? [`${n} ${label}`] : []).join(', ');
    return [`${count} ${count === 1 ? 'milestone' : 'milestones'}`, details,
      timed != null && timed !== count ? `${timed} timed` : ''].filter(Boolean).join(' · ');
  };
  // The chart and its categories are the subscription list value; what was billed is its own figure, never added.
  const spendSummary = () => usd(knownSpend(w()));
  const billedSummary = () => usd(w()?.billedUsd);
  const chartName = {flow: 'Flow', lead: 'Lead Time', cost: 'Cost & Waste'};
  const plotArea = (kind: ChartKind, children: JSX.Element) =>
    <div class="li-plot" ref={element => { if (kind === 'flow') flowPlot = element; }} data-plot={kind}
      tabindex={p.wall ? undefined : 0} role={p.wall ? undefined : 'slider'}
      aria-label={p.wall ? undefined : `Inspect an hour, ${chartName[kind]}`}
      aria-valuemin={p.wall ? undefined : 0} aria-valuemax={p.wall ? undefined : hours().length - 1}
      aria-valuenow={p.wall ? undefined : index()}
      aria-valuetext={p.wall ? undefined : [formatHour(), `flow ${flowSummary()}`,
        `${leadTitle()} ${leadSummary()}`, closes(), leadSamples(), `subscription value ${spendSummary()}, not billed`, `billed ${billedSummary()}`].filter(Boolean).join(', ')}
      onPointerDown={p.wall ? undefined : e => { if (e.pointerType !== 'mouse') pick(atPointer(e)); }}
      onPointerMove={p.wall ? undefined : e => {
        if (e.pointerType === 'mouse') setHover(atPointer(e));
        else if (e.buttons) pick(atPointer(e));
      }}
      onPointerLeave={p.wall ? undefined : () => setHover(undefined)}
      onClick={p.wall ? undefined : e => { pick(atPointer(e)); setHover(undefined); }}
      onKeyDown={p.wall ? undefined : e => {
        const act = keys[e.key];
        if (!act) return;
        e.preventDefault();
        setHover(undefined);
        act();
      }}>
      {children}
      <i class="li-cursor" aria-hidden="true" style={{left: ((index() + .5) / hours().length * 100) + '%'}} />
    </div>;
  const row = (label: () => JSX.Element, value: () => JSX.Element, reason?: string, total?: boolean, tip?: () => string | undefined) =>
    <div data-reason={reason} data-total={total ? '' : undefined} data-zero={['0','0s','0%','$0.00','–'].includes(String(value())) ? '' : undefined}
      data-alert={reason === 'stall' && value() !== '–' ? '' : undefined} title={tip?.()}>
      <dt title={typeof label()==='string'?String(label()):undefined}><i aria-hidden="true" />{label()}</dt><dd>{value()}</dd>
    </div>;
  const ticks = () => size() === 24 ? [0, 6, 12, 18, 24] : [0, ...days().filter(i => i >= 14 && i < hours().length - 14)];
  const hasInferred = () => visibleFlow().some(x => x.inferredOpen);
  const hasStall = () => visibleFlow().some(x => stalled(x));
  const coverage = () => [
    w()?.incompleteRuns ? 'Spend or attribution incomplete' : '',
    w()?.releaseCoverageReason || (!w() ? 'Release data unavailable' : ''),
  ].filter(Boolean).join(' · ');
  const axis = () => <div class="li-axis li-body" aria-hidden="true">
    <div class="li-dates">
      <For each={compact() ? [...new Set([0, Math.floor(hours().length / 2), hours().length])] : ticks()}>{i =>
        <span style={{left: i / hours().length * 100 + '%'}}>
          {size() === 24 ? time(hours()[0] + i * HOUR) : day(hours()[0] + i * HOUR)}
        </span>}
      </For>
    </div>
  </div>;
  const dataFailed = () => p.error || p.stale;
  // Loading for more than 10 s says what is happening instead of waiting silently (T-FLT-1039).
  const [slow, setSlow] = createSignal(false);
  createEffect(() => !p.data && !dataFailed(), waiting => {
    setSlow(false);
    if (!waiting) return;
    const timer = setTimeout(() => setSlow(true), 10_000);
    return () => clearTimeout(timer);
  });
  const retryAction = () => p.retry && !p.wall ? retry : undefined;

  return <section class="li" aria-label="Live charts" data-wall={p.wall ? '' : undefined}
    data-composition={p.composition ? '' : undefined} data-details={!compact() ? '' : undefined}
    data-low-flow={lowFlow(f()) || lowFlow(p.data?.flow.at(-1)) ? '' : undefined}
    onKeyDown={e => { if (!p.wall && e.key === 'Escape' && !e.defaultPrevented) reset(); }}>
    <div class="li-top">
      {p.composition?.intake}
      <div class="li-toolbar">
        <Show when={p.composition && !p.wall}>
          <Button kind="quiet" label="Details" cls="li-details" expanded={details()} controls="live-chart-diagnostics"
            onClick={() => select({...selection(), details: !details()})} />
        </Show>
        <div class="li-when" data-kept={pickedIndex() >= 0 ? '' : undefined}>
          <Show when={!p.wall && (!p.composition || pickedIndex() >= 0)}>
            <Button kind="quiet" label="Latest" cls="li-latest" onClick={() => { reset(); flowPlot?.focus({preventScroll: true}); }} />
          </Show>
          <Show when={hours().length}><time datetime={new Date(at()).toISOString()}
            aria-label={p.composition && p.timezone === 'UTC' ? (pickedIndex() >= 0 || hover() != null ? formatHour() : day(at())) + ' · UTC' : formatHour()}
            data-tip={p.composition && p.timezone === 'UTC' ? (pickedIndex() >= 0 || hover() != null ? formatHour() : day(at())) + ' · UTC' : undefined}>
            {p.composition && p.timezone === 'UTC' ? (pickedIndex() >= 0 || hover() != null ? formatHour() : day(at())) : formatHour()}
          </time></Show>
        </div>
        <Show when={!p.wall} fallback={<span class="li-window-label">24 h</span>}>
          <div role="group" aria-label="Chart time window" class="li-window">
            <Button cls="li-window-day" kind="quiet" label="24 h" pressed={size() === 24} onClick={() => changeWindow(24)} />
            <Button cls="li-window-week" kind="quiet" label="7 d" pressed={size() === 168} onClick={() => changeWindow(168)} />
          </div>
        </Show>
      </div>
    </div>
    {p.composition?.figures}
    {p.composition?.diagnostics}
    <Show when={hours().length} fallback={<div class="li-card">
      <h2 ref={flowHeading} tabindex="-1">Hourly charts</h2>
      <Show when={dataFailed() || (!p.data && slow())} fallback={<p class="li-muted">{p.data ? 'No completed hours in this window.' : 'Loading hourly data…'}</p>}>
        <ErrorBanner text={dataFailed() ? 'Hourly data request failed.' : 'Hourly data is taking longer than 10 seconds; the request is still running.'} onRetry={retryAction()} />
      </Show>
    </div>}>
      <Show when={dataFailed()}>
        <ErrorBanner text="Hourly charts show the last confirmed data." onRetry={retryAction()} />
      </Show>
      <div class="li-cards" id={p.composition ? "live-chart-diagnostics" : undefined}>
      <article class="li-card">
        <header class="li-head">
          <div><h2 ref={flowHeading} tabindex="-1">Flow</h2><p>Share of open tasks that moved in the hour</p></div>
          <div class="li-stat"><strong>{flowSummary()}</strong><span class="li-hour">{hourOnly()}</span></div>
        </header>
        <div class="li-body">
          <div class="li-chart">
            {plotArea('flow', <>
              <div class="li-line"><Plot mode="flow" hours={hours()} flow={flow()} max={flowMax()} days={days()} /></div>
              <div class="li-band"><Plot mode="reasons" hours={hours()} flow={flow()} max={openMax()} days={days()} /></div>
            </>)}
          </div>
          <Show when={compact()}>
            {axis()}
            <dl class="li-compact-facts">
              {row(() => 'Moving', () => f() ? `${f()!.moving} / ${f()!.eligible}` : '–', 'moving')}
              <For each={reasons()}>{key =>
                row(() => reasonNames[key], () => f()?sumReasons(f(), key):'–', key)}
              </For>
              <Show when={hasStall()}>{row(() => 'Stalled', () => stallHours()?stallHours()+' h':'–', 'stall')}</Show>
            </dl>
          </Show>
          <dl class="li-side" hidden={compact()}>
            <For each={reasons().toReversed()}>{k => row(() => reasonNames[k], () => sumReasons(f(), k), k, false,
              () => k === 'preparing' && preparing() ? preparing() : undefined)}</For>
            {row(() => 'Moving', () => f()?.moving ?? '–', 'moving')}
            <Show when={hasInferred()}>{row(() => 'Inferred open', () => f()?.inferredOpen ?? 0)}</Show>
            {row(() => 'Open', () => f()?.eligible ?? '–', undefined, true)}
            <Show when={p.data?.recentAgentWorkMs != null}>
              {row(() => 'Agent work · latest 3h', () => p.error || p.stale || p.recentWorkExpired ? 'Unknown' : ms(p.data?.recentAgentWorkMs))}
            </Show>
            <Show when={hasStall()}>{row(() => 'No task moved for', () => stallHours() ? stallHours() + ' h' : '–', 'stall')}</Show>
          </dl>
        </div>
      </article>
      <article class="li-card">
        <header class="li-head">
          <div><h2>{leadTitle()}<Show when={compact()}><span class="li-quantile"> · median</span></Show></h2><p>{releasesOnly() ? 'Task creation to release on site' : 'Task creation to milestone'} · Log scale</p></div>
          <div class="li-stat"><strong>{leadSummary()}</strong><span>Total p50</span><span class="li-hour">{hourOnly()}</span>
            <span class="li-closed" title={closes()}>{closes()||'–'}</span>
            <span class="li-samples" title={leadSamples()}>{leadSamples()||'–'}</span>
          </div>
        </header>
        <div class="li-body">
          <div class="li-chart">{plotArea('lead',
            <div class="li-stack">
              <Plot mode="lead" hours={hours()} stack={leadStack()} max={leadAxisMax()} days={days()} />
              <div class="li-y-axis" aria-hidden="true"><For each={leadTicks()}>{tick =>
                <span style={{top: leadY(tick.value, leadAxisMax()) * 100 + '%'}}>{tick.label}</span>
              }</For></div>
            </div>)}</div>
          <Show when={compact()}>
            {axis()}
            <dl class="li-compact-facts">
              <For each={stageKeys}>{(key,i)=>row(()=>stageNames[i()],()=>key==='humanMs'&&withoutHuman()?'–':ms(l()?.[key]),key)}</For>
              {row(() => 'p90', () => ms(l()?.p90Ms), 'tail')}
              {row(() => 'First pass', () => firstPass() == null ? '–' : share(firstPass()))}
            </dl>
          </Show>
          <dl class="li-side" hidden={compact()}>
            <For each={stageKeys}>{(key, i) => row(
              () => key === 'humanMs' && !p.wall
                ? <span class="li-lead-controls">
                    <Button label="Human wait" kind="quiet" cls="li-wait-toggle"
                      tip={withoutHuman() ? 'Include Human wait to see Lead Time' : 'Exclude Human wait to see Cycle Time'} icon={withoutHuman() ? 'circle-slash' : 'circle-check'}
                      name="Exclude human wait" pressed={withoutHuman()} onClick={() => select({ ...selection(), excludeHuman: !withoutHuman() })} />
                    <Show when={hasReleases()}>
                      <Button label="Releases only" kind="quiet" cls="li-release-toggle" pressed={releasesOnly()}
                        onClick={() => select({ ...selection(), releasesOnly: !releasesOnly() })} />
                    </Show>
                  </span>
                : key === 'queuedMs' && l()?.milestone === 'merged' && l()?.deliveryMs == null
                  ? 'Queued / unallocated' : stageNames[i()],
              () => key === 'humanMs' && withoutHuman() ? 'Excluded' : ms(l()?.[key]), key)}</For>
            {row(() => 'p90 · Total', () => ms(l()?.p90Ms), 'tail')}
            {row(() => 'First-pass rate', () => firstPass() == null ? '–' : share(firstPass()), undefined, true)}
          </dl>
        </div>
      </article>
      <article class="li-card">
        <header class="li-head">
          <div><h2>Cost &amp; Waste</h2><p>Subscription estimate at list price</p></div>
          <div class="li-stat"><strong title={coverage()||'Subscription estimate'}><Show when={coverage()}><button class="partial" type="button" aria-label={coverage()+'. Show details'} data-tip={coverage()} onClick={()=>select({...selection(),details:!details()})}>◐</button></Show>{knownSpend(w())==null?'–':'≈'+spendSummary()}</strong><span class="li-hour">{hourOnly()}</span></div>
        </header>
        <div class="li-body">
          <div class="li-chart">{plotArea('cost',
            <div class="li-stack"><Plot mode="cost" hours={hours()} stack={costStack()} max={costMax()} days={days()} /></div>)}</div>
          <Show when={compact()}>
            {axis()}
            <dl class="li-compact-facts">
              <For each={spendKeys}>{(key,i)=>row(()=>['Delivered','In progress','Failed / retries','Unattributed'][i()],()=>usd(w()?.[key]),key)}</For>
              {row(()=> 'Billed',billedSummary)}
              {row(()=> 'Releases',()=>w()?.releases??(w()?.confirmedReleases?`≥${w()!.confirmedReleases}`:'–'))}
            </dl>
          </Show>
          <dl class="li-side" hidden={compact()}>
            <For each={spendKeys.slice(0, 3)}>{(key, i) => row(() => spendNames[i()], () => usd(w()?.[key]), key)}</For>
            <Show when={hours().some(hour => waste().get(hour)?.unattributedUsd != null)}>
              {row(() => spendNames[3], () => usd(w()?.unattributedUsd), 'unattributedUsd')}
            </Show>
            {row(() => 'Billed by key', billedSummary)}
            {row(() => 'Releases on site', () => {
              const point = w();
              return point?.releases ?? (point?.confirmedReleases ? `≥${point.confirmedReleases}` : '–');
            }, undefined, true)}
            <div class="li-burn" data-burn={burn(w()) ? '' : undefined}>
              <dt><Icon name="triangle-alert" /> 0 releases (burn without output)</dt>
              <dd>{burn(w()) ? spendSummary() : '–'}</dd>
            </div>
            <Show when={[...waste().values()].some(point => point.incompleteRuns || point.releaseCoverageReason) || !p.data?.waste}>
              <div class="li-coverage"><dt title={coverage()}>{coverage()?'Partial data':'Complete'}</dt></div>
            </Show>
          </dl>
        </div>
      </article>
      </div>
      <Show when={!compact()}>{axis()}</Show>
    </Show>
  </section>;
}
