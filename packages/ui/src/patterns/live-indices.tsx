import { createEffect, createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { Ops } from '../../../../contracts/generated/ops.ts';
import { Button, ErrorBanner, Icon } from '../controls/primitives.tsx';
import { liveChartLabels, money, percent } from '../format.ts';

export type LiveIndicesData = Ops['analytics_live_indices']['reply'];
type Reply = LiveIndicesData;
type Flow = Reply['flow'][number];
type Cost = Reply['cost'][number];
const HOUR = 3_600_000;
// Waiting groups in stack order, bottom to top, above the moving tasks: the machine acts next, then a person, then
// nobody (stuck), then work that is parked. Tones follow the state mapping (controls/state-badge.md, wait reasons).
const reasonKeys = ['preparing', 'pending_wake', 'awaiting_acceptance', 'blocked_problem', 'no_run_or_wake', 'paused', 'unknown'] as const;
const reasonNames: Record<string, string> = {
  blocked_problem: 'Blocked', awaiting_acceptance: 'Awaiting acceptance', pending_wake: 'Pending wake',
  paused: 'Paused or held', preparing: 'Preparing', no_run_or_wake: 'No run or wake', unknown: 'Unknown',
};
const share = (n: number | null | undefined) => n == null ? 'Unavailable' : percent(n, 1).text;
const usd = (n: number | null | undefined) => n == null ? 'Unavailable' : money(n).text;
const decimal = (n: number | null | undefined) => n == null ? 'Unavailable' : n.toLocaleString('en', {maximumFractionDigits: 1});
const stalled = (point: Flow | undefined) => Boolean(point?.eligible) && point!.moving === 0;
const lowFlow = (point: Flow | undefined) => point?.share != null && point.share <= 0.05;
const reasonKey = (reason: string) => reason === 'held' ? 'paused' : Object.hasOwn(reasonNames, reason) ? reason : 'unknown';
const sumReasons = (p: Flow | undefined, key: string) => p?.reasons.reduce((n, r) =>
  n + (reasonKey(r.reason) === key ? r.tasks : 0), 0) ?? 0;
const preparingWait = (reason: string) => reason === 'auth' ? 'authentication' : reason === 'placement' ? 'host placement' : reason;
const costState = (p: Cost | undefined) => !p ? 'missing' : p.index != null ? (p.indexPartial ? 'partial' : 'priced') :
  p.completedTasks + p.servedBotRequests === 0 ? 'no-results' :
  p.costPerResultUsd != null ? 'baseline' : p.unpricedRuns ? 'unpriced' : 'missing';

function costReason(p: Cost | undefined) {
  if (!p) return 'No cost data for this hour.';
  const state = costState(p);
  if (state === 'partial') {
    if (p.baselineDaysKnown === 7 && !p.unpricedRuns) return 'Partial · Some baseline runs lack prices.';
    return `Partial · ${p.baselineDaysKnown} of 7 baseline days${p.unpricedRuns ? ` · ${p.unpricedRuns} runs lack prices` : ''}`;
  }
  if (state === 'unpriced') return `${p.unpricedRuns} ${p.unpricedRuns === 1 ? 'run lacks' : 'runs lack'} complete pricing.`;
  if (state === 'baseline' && p.baselineMeanUsd === 0) return 'The known baseline cost per result is zero.';
  if (state === 'baseline') return p.baselineDaysKnown === 7 ? 'The baseline mean is unavailable or zero.' :
    `${p.baselineDaysKnown} of 7 baseline days can be priced with a result.`;
  if (state === 'no-results') return 'No completed results in this 24-hour window.';
  return state === 'missing' ? 'Cost per result is unavailable for this hour.' : '';
}

type Mode = 'flow' | 'reasons' | 'cost' | 'coverage';
/** One canvas layer. `max` is the top of the value axis; `days` are the hour indexes where a local day starts. */
function Plot(p: { mode: Mode; hours: number[]; flow: Map<number, Flow>; cost: Map<number, Cost>; max: number; days: number[] }) {
  let canvas!: HTMLCanvasElement;
  const paint = (data: [number[], Map<number, Flow>, Map<number, Cost>, number, Mode, number[]]) => {
    const [hours, flow, cost, max, mode, days] = data;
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
    const dayLines = () => {
      ctx.fillStyle = token('--line');
      days.forEach(i => { if (i) ctx.fillRect(Math.round(i * cell), 0, 1, h); });
    };
    if (mode === 'coverage') {
      hours.forEach((at, i) => {
        const x = Math.round(i * cell), width = Math.round((i + 1) * cell) - x;
        ctx.fillStyle = token('--li-' + costState(cost.get(at + HOUR)));
        ctx.fillRect(x, 0, width, h);
      });
      probe.remove();
      return;
    }
    if (mode === 'reasons') {
      // Absolute task counts on one scale for the whole window, so a growing backlog is a growing bar.
      dayLines();
      hours.forEach((at, i) => {
        const point = flow.get(at);
        if (!point?.eligible || !max) return;
        const x = Math.round(i * cell), width = Math.max(1, Math.round((i + 1) * cell) - x);
        let y = h;
        const bar = (tasks: number, key: string) => {
          const size = h * tasks / max;
          const top = Math.round(y - size), height = Math.round(y) - top;
          ctx.fillStyle = token('--li-' + key);
          // No run and no wake is the stall itself: the danger tone, hatched to tell it from a named blocker.
          if (key === 'no_run_or_wake') {
            ctx.globalAlpha = .4; ctx.fillRect(x, top, width, height); ctx.globalAlpha = 1;
            for (let row = top + ((x + top) % 4 + 4) % 4; row < top + height; row += 4) ctx.fillRect(x, row, width, 1);
          } else ctx.fillRect(x, top, width, height);
          y -= size;
        };
        bar(point.moving, 'moving');
        for (const key of reasonKeys) bar(sumReasons(point, key), key);
      });
      probe.remove();
      return;
    }
    const yAt = (v: number) => 2 + (h - 4) * (1 - v / max);
    dayLines();
    ctx.strokeStyle = token('--line');
    ctx.lineWidth = 1;
    const ticks = mode === 'cost' ? [0, max] : [0, max / 2, max];
    ticks.forEach(v => {
      const y = yAt(v);
      ctx.beginPath(); ctx.moveTo(0, y); ctx.lineTo(w, y); ctx.stroke();
    });
    if (mode === 'cost') {
      ctx.strokeStyle = token('--fg-muted');
      ctx.setLineDash([3, 4]);
      ctx.beginPath(); ctx.moveTo(0, yAt(100)); ctx.lineTo(w, yAt(100)); ctx.stroke();
      ctx.setLineDash([]);
    } else {
      // A stalled hour: tasks were open and none moved.
      ctx.fillStyle = token('--danger-fg');
      hours.forEach((at, i) => {
        if (!stalled(flow.get(at))) return;
        const x = Math.round(i * cell);
        ctx.fillRect(x, h - 4, Math.max(1, Math.round((i + 1) * cell) - x), 4);
      });
    }
    ctx.strokeStyle = token('--running-fg');
    ctx.fillStyle = ctx.strokeStyle;
    ctx.lineWidth = 1.6;
    let last: [number, number] | null = null;
    hours.forEach((at, i) => {
      const value = mode === 'flow' ? flow.get(at)?.share : cost.get(at + HOUR)?.index;
      if (value == null) { last = null; return; }
      const over = value > max;
      const x = (i + .5) * cell, y = yAt(over ? max : value);
      if (over) ctx.fillRect(x - 1, 0, 2, 4);
      if (last) {
        ctx.beginPath(); ctx.moveTo(...last); ctx.lineTo(x, y); ctx.stroke();
      } else {
        ctx.fillRect(x - 1, y - 1, 2, 2);
      }
      last = [x, y];
    });
    probe.remove();
  };
  createEffect(() => [p.hours, p.flow, p.cost, p.max, p.mode, p.days] as Parameters<typeof paint>[0], data => {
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

const keyLabel = {
  unpriced: 'Run pricing missing', baseline: 'Baseline unavailable', priced: 'Indexed', partial: 'Partial coverage',
  'no-results': 'No results', missing: 'Data unavailable',
};

export function LiveIndices(p: {
  data?: Reply | null; error?: boolean; retry?: () => void; timezone?: string;
  initialHour?: number; onPick?: (hour: number | undefined) => void;
}) {
  const [hover, setHover] = createSignal<number>();
  const [picked, setPicked] = createSignal<number | undefined>(p.initialHour);
  const pick = (hour?: number) => { setPicked(hour); p.onPick?.(hour); };
  let restoreAfterRetry = false;
  let flowHeading: HTMLHeadingElement | undefined;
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
    const start = Date.parse(data.from);
    return Array.from({ length: (Date.parse(data.to) - start) / HOUR }, (_, i) => start + i * HOUR);
  });
  const flow = createMemo(() => new Map(p.data?.flow.map(x => [Date.parse(x.from), x])));
  const cost = createMemo(() => new Map(p.data?.cost.map(x => [Date.parse(x.to), x])));
  const pickedIndex = () => hours().indexOf(picked() ?? NaN);
  const index = () => hover() ?? (pickedIndex() >= 0 ? pickedIndex() : hours().length - 1);
  const at = () => hours()[index()];
  const f = () => flow().get(at());
  const c = () => cost().get(at() + HOUR);
  const preparing = () => f()?.reasons.flatMap(r => r.reason === 'preparing' && r.waitReason
    ? [`${r.tasks} ${preparingWait(r.waitReason)}`] : []).join(', ');
  const reasons = createMemo(() => reasonKeys.filter(key => [...flow().values()].some(pt => sumReasons(pt, key))));
  const states = createMemo(() => [...new Set(hours().map(at => costState(cost().get(at + HOUR))))]);
  // Each axis follows the data, so the line uses the plot's height and one outlier hour does not flatten the week.
  const flowMax = createMemo(() => Math.min(1, Math.max(.2, Math.ceil(Math.max(0, ...[...flow().values()].map(x => x.share ?? 0)) * 10) / 10)));
  const openMax = createMemo(() => Math.max(0, ...[...flow().values()].map(x => x.eligible)));
  const costValues = createMemo(() => [...cost().values()].flatMap(p => p.index == null ? [] : [p.index]).sort((x, y) => x - y));
  const costMax = createMemo(() => Math.ceil(Math.max(150, costValues()[Math.ceil(costValues().length * .95) - 1] ?? 0) / 50) * 50);
  const costClipped = () => (costValues().at(-1) ?? 0) > costMax();
  const costHasIndex = () => states().includes('priced') || states().includes('partial');
  /** Hours in a row without movement, ending at the inspected hour. */
  const stallHours = () => {
    let n = 0;
    for (let i = index(); i >= 0 && stalled(flow().get(hours()[i])); i--) n++;
    return n;
  };
  const formatHour = () => `${day(at())} · ${time(at())}–${time(at() + HOUR)}`;
  const atPointer = (e: MouseEvent & {currentTarget: HTMLElement}) => {
    const {left, width} = e.currentTarget.getBoundingClientRect();
    return Math.max(0, Math.min(hours().length - 1, Math.floor((e.clientX - left) / width * hours().length)));
  };
  // One label per local day, at the hour where the day starts.
  const days = createMemo(() => hours().flatMap((h, i) => i && day(h) !== day(hours()[i - 1]) ? [i] : []));
  const dates = () => <div class="li-dates" aria-hidden="true">
    <For each={days().filter(i => i / hours().length < .93)}>{i => <span style={{ left: (i / hours().length * 100) + '%' }}>{day(hours()[i])}</span>}</For>
  </div>;
  const percentTick = (n: number) => Math.round(n * 100) + '%';
  const axis = (mode: 'flow' | 'cost') => <div class="li-axis" aria-hidden="true">
    <For each={mode === 'flow' ? [percentTick(flowMax()), percentTick(flowMax() / 2), '0%'] : [costClipped() ? costMax() + '+' : costMax(), 100]}>{(v, i) => (
      <span style={mode === 'cost' && i() === 1 ? {position: 'absolute', top: ((1 - 100 / costMax()) * 100) + '%',
        right: 'var(--space-2)', transform: 'translateY(-50%)'} : undefined}>{v}</span>
    )}</For>
  </div>;
  const reset = () => { setHover(undefined); pick(); };
  const step = (by: number) => pick(hours()[Math.max(0, Math.min(hours().length - 1, index() + by))]);
  const keys: Record<string, () => void> = {
    ArrowLeft: () => step(-1), ArrowRight: () => step(1), PageDown: () => step(-24), PageUp: () => step(24),
    Home: () => pick(hours()[0]), End: reset,
  };
  const costSummary = () => c()?.index == null ? 'Index unavailable' : decimal(c()?.index) + (c()?.indexPartial ? ' · Partial' : '');
  const flowSummary = () => share(f()?.share);
  // The plot is the hour control: pointer, touch and keyboard pick the hour that both charts and both side lists show.
  const plotArea = (selector: 'flow' | 'cost', children: JSX.Element) =>
    <div class="li-plot" data-plot={selector} tabindex="0" role="slider" aria-label={`Inspect an hour, ${selector === 'flow' ? 'flow' : 'cost per result'}`}
      aria-valuemin="0" aria-valuemax={hours().length - 1} aria-valuenow={index()}
      aria-valuetext={`${formatHour()}, flow ${flowSummary()}, cost ${costSummary()}`}
      onPointerMove={e => { if (e.pointerType === 'mouse') setHover(atPointer(e)); else if (e.buttons) pick(hours()[atPointer(e)]); }}
      onPointerLeave={() => setHover(undefined)} onClick={e => { pick(hours()[atPointer(e)]); setHover(undefined); }}
      onKeyDown={e => { const act = keys[e.key]; if (act) { e.preventDefault(); setHover(undefined); act(); } }}>
      {children}
      <i class="li-cursor" aria-hidden="true" style={{ left: ((index() + .5) / hours().length * 100) + '%' }} />
    </div>;
  const stat = (value: () => string, cost?: boolean) => <div class="li-stat" data-cost-status={cost ? '' : undefined}>
    <span class="li-when" data-kept={pickedIndex() >= 0 ? '' : undefined}>
      <Button kind="quiet" label="Latest" cls="li-latest" tip="Return to the latest hour" onClick={reset} /><time>{formatHour()}</time>
    </span>
    <strong>{value()}</strong>
  </div>;
  const costNote = () => costReason(c()) || `${pricedHours()} of ${hours().length} hours indexed`;
  const pricedHours = () => p.data?.cost.filter(x => x.index !== null).length ?? 0;
  const baselineHours = () => p.data?.cost.filter(x => costState(x) === 'baseline').length ?? 0;
  // Values are accessors: a row inside <For> is built once and must still follow the inspected hour.
  // The set of rows is fixed for the window, so inspecting an hour changes numbers and never moves the layout.
  const row = (label: () => string, value: () => JSX.Element, reason?: string | number, total?: boolean, tip?: () => string | undefined) =>
    <div data-reason={reason} data-total={total ? '' : undefined} data-zero={value() === 0 || value() === '–' ? '' : undefined}
      data-alert={reason === 'stall' && value() !== '–' ? '' : undefined} title={tip?.()}>
      <dt><i aria-hidden="true" />{label()}</dt><dd>{value()}</dd></div>;
  const anyFlow = (has: (x: Flow) => unknown) => createMemo(() => [...flow().values()].some(x => Boolean(has(x))));
  const anyCost = (has: (x: Cost) => unknown) => createMemo(() => [...cost().values()].some(x => has(x) != null));
  const hasInferred = anyFlow(x => x.inferredOpen), hasStall = anyFlow(x => stalled(x));
  const hasStep = anyCost(x => x.stepPriceUsd), hasTurns = anyCost(x => x.turnsPerResult), hasBot = anyCost(x => x.botSpendShare);
  const orDash = (n: number | null | undefined, text: (n: number) => string) => n == null ? '–' : text(n);

  return <section class="li" aria-label="Live work indices" data-low-flow={lowFlow(f()) || lowFlow(p.data?.flow.at(-1)) ? '' : undefined}
    onKeyDown={e => { if (e.key === 'Escape') reset(); }}>
    <Show when={hours().length} fallback={<div class="li-card">
      <h2 ref={flowHeading} tabindex="-1">Flow and cost per result</h2>
      <Show when={p.error} fallback={<p class="li-muted">{p.data ? 'No completed hours in this window.' : 'Loading hourly data…'}</p>}>
        <ErrorBanner text="Hourly flow and cost data are unavailable." onRetry={p.retry ? retry : undefined} />
      </Show>
    </div>}>
      <Show when={p.error}>
        <ErrorBanner text="Hourly data could not be refreshed. Showing the last received hours." onRetry={p.retry ? retry : undefined} />
      </Show>
      <article class="li-card">
        <header class="li-head">
          <div><h2 ref={flowHeading} tabindex="-1">Flow</h2><p>Share of open tasks that moved in the hour</p></div>
          {stat(flowSummary)}
        </header>
        <div class="li-body">
          <div class="li-chart">
            {axis('flow')}
            {plotArea('flow', <>
              <div class="li-line"><Plot mode="flow" hours={hours()} flow={flow()} cost={cost()} max={flowMax()} days={days()} /></div>
              <div class="li-band"><Plot mode="reasons" hours={hours()} flow={flow()} cost={cost()} max={openMax()} days={days()} /></div>
            </>)}
            <span class="li-axis-note" aria-hidden="true">{openMax()}</span>
            {dates()}
          </div>
          <dl class="li-side">
            <For each={reasons().toReversed()}>{k => row(() => reasonNames[k], () => sumReasons(f(), k), k, false,
              () => k === 'preparing' && preparing() ? preparing() : undefined)}</For>
            {row(() => 'Moving', () => f()?.moving ?? '–', 'moving')}
            <Show when={hasInferred()}>{row(() => 'Inferred open', () => f()?.inferredOpen ?? 0)}</Show>
            {row(() => 'Open', () => f()?.eligible ?? '–', undefined, true)}
            <Show when={hasStall()}>{row(() => 'No task moved for', () => stallHours() ? stallHours() + ' h' : '–', 'stall')}</Show>
          </dl>
        </div>
      </article>
      <article class="li-card">
        <header class="li-head">
          <div><h2>Cost per result</h2><p>Rolling 24 h against the prior 7 days, which are 100</p></div>
          {stat(costSummary, true)}
        </header>
        <div class="li-body">
          <div class="li-chart">
            <Show when={costHasIndex()}>{axis('cost')}</Show>
            {plotArea('cost', <>
              <Show when={costHasIndex()} fallback={<div class="li-gap">
                <Icon name="info" /><div><strong>No comparable hours</strong>
                <span>{baselineHours()} of {hours().length} hours have a dollar cost but lack a usable baseline.</span></div>
              </div>}>
                <div class="li-line"><Plot mode="cost" hours={hours()} flow={flow()} cost={cost()} max={costMax()} days={days()} /></div>
              </Show>
              <Show when={states().length > 1}>
                <div class="li-band"><Plot mode="coverage" hours={hours()} flow={flow()} cost={cost()} max={0} days={days()} /></div>
              </Show>
            </>)}
            {dates()}
          </div>
          <dl class="li-side">
            {row(() => c()?.unpricedRuns ? 'Known cost per result' : 'Cost per result', () => usd(c()?.costPerResultUsd))}
            {row(() => 'Baseline', () => usd(c()?.baselineMeanUsd))}
            {row(() => 'Results in 24 h', () => c() ? c()!.completedTasks + c()!.servedBotRequests : '–')}
            {row(() => 'Known spend in 24 h', () => usd(c()?.knownUsd))}
            <Show when={hasStep()}>{row(() => 'Fixed-basket cost per turn', () => orDash(c()?.stepPriceUsd, n => usd(n)))}</Show>
            <Show when={hasTurns()}>{row(() => 'Turns per result', () => orDash(c()?.turnsPerResult, n => decimal(n)))}</Show>
            <Show when={hasBot()}>{row(() => 'Bot spend share', () => orDash(c()?.botSpendShare, n => share(n)))}</Show>
            <p class="li-muted li-note" title={costNote()}>{costNote()}</p>
          </dl>
        </div>
        <Show when={states().length > 1}>
          <ul class="li-legend"><For each={states()}>{key => <li data-coverage={key}><i aria-hidden="true" />{keyLabel[key as keyof typeof keyLabel]}</li>}</For></ul>
        </Show>
      </article>
    </Show>
  </section>;
}
