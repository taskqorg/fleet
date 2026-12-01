import { createEffect, createMemo, createSignal, createUniqueId, For, onCleanup, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { Ops } from '../../../../contracts/generated/ops.ts';
import { Button, ErrorBanner, Icon } from '../controls/primitives.tsx';
import { liveChartLabels, money, percent } from '../format.ts';

export type LiveIndicesData = Ops['analytics_live_indices']['reply'];
type Reply = LiveIndicesData;
type Flow = Reply['flow'][number];
type Cost = Reply['cost'][number];
const HOUR = 3_600_000;
const reasonKeys = ['blocked_problem', 'awaiting_acceptance', 'pending_wake', 'paused', 'preparing', 'no_run_or_wake', 'unknown'] as const;
const reasonNames: Record<string, string> = {
  blocked_problem: 'Blocked', awaiting_acceptance: 'Awaiting acceptance', pending_wake: 'Pending wake',
  paused: 'Paused or held', preparing: 'Preparing', no_run_or_wake: 'No run or wake', unknown: 'Unknown',
};
const share = (n: number | null | undefined) => n == null ? 'Unavailable' : percent(n, 1).text;
const usd = (n: number | null | undefined) => n == null ? 'Unavailable' : money(n).text;
const decimal = (n: number | null | undefined) => n == null ? 'Unavailable' : n.toLocaleString('en', {maximumFractionDigits: 1});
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
    if (p.baselineDaysKnown === 7 && !p.unpricedRuns) return 'Partial coverage · Some baseline runs lack complete prices.';
    return `Partial coverage · ${p.baselineDaysKnown} of 7 usable baseline days${p.unpricedRuns ? ` · ${p.unpricedRuns} runs with incomplete prices` : ''}`;
  }
  if (state === 'unpriced') return `${p.unpricedRuns} ${p.unpricedRuns === 1 ? 'run lacks' : 'runs lack'} complete pricing.`;
  if (state === 'baseline' && p.baselineMeanUsd === 0) return 'The known baseline cost per result is zero.';
  if (state === 'baseline') return p.baselineDaysKnown === 7 ? 'The baseline mean is unavailable or zero.' :
    `${p.baselineDaysKnown} of 7 baseline days can be priced with a result.`;
  if (state === 'no-results') return 'No completed results in this 24-hour window.';
  return state === 'missing' ? 'Cost per result is unavailable for this hour.' : '';
}

type Mode = 'flow' | 'reasons' | 'cost' | 'coverage';
function Plot(p: { mode: Mode; hours: number[]; flow: Map<number, Flow>; cost: Map<number, Cost>; max: number }) {
  let canvas!: HTMLCanvasElement;
  const paint = (data: [number[], Map<number, Flow>, Map<number, Cost>, number, Mode]) => {
    const [hours, flow, cost, max, mode] = data;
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
    if (mode === 'reasons' || mode === 'coverage') {
      hours.forEach((at, i) => {
        const point = flow.get(at);
        const x = Math.round(i * cell), width = Math.round((i + 1) * cell) - x;
        if (mode === 'coverage') {
          ctx.fillStyle = token('--li-' + costState(cost.get(at + HOUR)));
          ctx.fillRect(x, 0, width, h);
          return;
        }
        if (!point?.eligible) return;
        let y = h;
        for (const [j, key] of reasonKeys.entries()) {
          const size = h * sumReasons(point, key) / point.eligible;
          ctx.fillStyle = token('--li-reason-' + j);
          ctx.fillRect(x, Math.round(y - size), width, Math.round(y) - Math.round(y - size));
          y -= size;
        }
      });
      probe.remove();
      return;
    }
    const yAt = (v: number) => 2 + (h - 4) * (1 - v / max);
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
      if (value === 0) ctx.fillRect(x - 1, y - 1, 2, 2);
      last = [x, y];
    });
    probe.remove();
  };
  createEffect(() => [p.hours, p.flow, p.cost, p.max, p.mode] as Parameters<typeof paint>[0], data => {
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
  const [focus, setFocus] = createSignal(false);
  let restoreAfterRetry = false;
  let flowHeading: HTMLHeadingElement | undefined;
  const detailId = createUniqueId();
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
  const active = () => hover() != null || pickedIndex() >= 0 || focus();
  const preparing = () => f()?.reasons.flatMap(r => r.reason === 'preparing' && r.waitReason
    ? [`${r.tasks} ${preparingWait(r.waitReason)}`] : []).join(', ');
  const reasons = createMemo(() => reasonKeys.filter(key => [...flow().values()].some(pt => sumReasons(pt, key))));
  const states = createMemo(() => [...new Set(hours().map(at => costState(cost().get(at + HOUR))))]);
  // The axis follows the 95th percentile, so one outlier hour does not flatten the rest of the week.
  const costValues = createMemo(() => [...cost().values()].flatMap(p => p.index == null ? [] : [p.index]).sort((x, y) => x - y));
  const costMax = createMemo(() => Math.ceil(Math.max(150, costValues()[Math.ceil(costValues().length * .95) - 1] ?? 0) / 50) * 50);
  const costClipped = () => (costValues().at(-1) ?? 0) > costMax();
  const costHasIndex = () => states().includes('priced') || states().includes('partial');
  const formatHour = () => `${day(at())} · ${time(at())}–${time(at() + HOUR)}`;
  const atPointer = (e: MouseEvent & {currentTarget: HTMLElement}) => {
    const {left, width} = e.currentTarget.getBoundingClientRect();
    return Math.max(0, Math.min(hours().length - 1, Math.floor((e.clientX - left) / width * hours().length)));
  };
  const ticks = () => [0, .25, .5, .75, 1].map(n => day(hours()[Math.floor(n * (hours().length - 1))]));
  const axis = (mode: 'flow' | 'cost') => <div class="li-axis" aria-hidden="true">
    <For each={mode === 'flow' ? ['100%', '50%', '0%'] : [costClipped() ? costMax() + '+' : costMax(), 100, 0]}>{(v, i) => (
      <span style={mode === 'cost' && i() === 1 ? {position: 'absolute', top: ((1 - 100 / costMax()) * 100) + '%',
        right: 'var(--space-2)', transform: 'translateY(-50%)'} : undefined}>{v}</span>
    )}</For>
  </div>;
  const legend = (keys: readonly string[], label: (key: string) => string, attr: 'reason' | 'coverage') => (
    <ul class="li-legend"><For each={keys}>{key => <li data-reason={attr === 'reason' ? reasonKeys.indexOf(key as typeof reasonKeys[number]) : undefined}
      data-coverage={attr === 'coverage' ? key : undefined}><i aria-hidden="true" />{label(key)}</li>}</For></ul>
  );
  const plotArea = (selector: 'flow' | 'cost', children: JSX.Element) =>
    <div class="li-plot" data-plot={selector} onPointerMove={e => { if (e.pointerType === 'mouse') setHover(atPointer(e)); }}
      onPointerLeave={() => setHover(undefined)} onClick={e => { pick(hours()[atPointer(e)]); setHover(undefined); }}>
      {children}
      <i class="li-cursor" aria-hidden="true" style={{ left: ((index() + .5) / hours().length * 100) + '%' }} />
    </div>;
  const reset = () => { setHover(undefined); pick(); };
  const costSummary = () => c()?.index == null ? 'Index unavailable' : decimal(c()?.index) + (c()?.indexPartial ? ' · Partial' : '');
  const flowSummary = () => share(f()?.share);
  const pricedHours = () => p.data?.cost.filter(x => x.index !== null).length ?? 0;
  const baselineHours = () => p.data?.cost.filter(x => costState(x) === 'baseline').length ?? 0;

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
          <div><h2 ref={flowHeading} tabindex="-1">Flow</h2><p>Eligible tasks moving each hour</p></div>
          <div class="li-stat"><time>{formatHour()}</time><strong>{flowSummary()}</strong></div>
        </header>
        <div class="li-chart">
          {axis('flow')}
          {plotArea('flow', <>
            <div class="li-line"><Plot mode="flow" hours={hours()} flow={flow()} cost={cost()} max={1} /></div>
            <div class="li-band"><Plot mode="reasons" hours={hours()} flow={flow()} cost={cost()} max={1} /></div>
          </>)}
          <div class="li-dates" aria-hidden="true"><For each={ticks()}>{label => <span>{label}</span>}</For></div>
        </div>
        <div class="li-reasons"><span class="li-muted">Why tasks waited</span>{legend(reasons(), k => reasonNames[k], 'reason')}</div>
        <div class="li-inspect">
          <div class="li-scrub">
            <input type="range" aria-label="Inspect an hour in both charts" min="0" max={hours().length - 1} step="1" value={index()}
              aria-describedby={detailId} aria-valuetext={`${formatHour()}, flow ${flowSummary()}, cost ${costSummary()}`}
              onInput={e => { setHover(undefined); pick(hours()[e.currentTarget.valueAsNumber]); }}
              onFocus={() => setFocus(true)} onBlur={() => setFocus(false)} />
            <Button kind="quiet" label="Latest" cls="li-latest" tip="Return to the latest hour" onClick={reset} />
          </div>
          <div class="li-flow-detail" id={detailId}>
            <Show when={active()} fallback={<span>Hover or drag to inspect an hour.</span>}>
              <Show when={f()?.eligible} fallback={<span>{f() ? 'No eligible tasks in this hour.' : 'No flow data for this hour.'}</span>}>
                <strong>{f()?.moving} of {f()?.eligible} moving</strong>
                <For each={reasons().filter(k => sumReasons(f(), k))}>{k => (
                  <span>{sumReasons(f(), k)} {reasonNames[k].toLowerCase()}
                    <Show when={k === 'preparing' && preparing()} keyed>{detail => ` (${detail})`}</Show>
                  </span>
                )}</For>
                <Show when={f()?.inferredOpen}><span>{f()?.inferredOpen} inferred open</span></Show>
              </Show>
            </Show>
          </div>
        </div>
      </article>
      <article class="li-card">
        <header class="li-head">
          <div><h2>Cost per result</h2><p>Rolling 24h · prior 7 days = 100</p></div>
          <div class="li-stat" data-cost-status><strong>{costSummary()}</strong></div>
        </header>
        <div class="li-chart">
          <Show when={costHasIndex()}>{axis('cost')}</Show>
          {plotArea('cost', <>
            <Show when={costHasIndex()} fallback={<div class="li-gap">
              <Icon name="info" /><div><strong>No comparable hours</strong>
              <span>{baselineHours()} of {hours().length} hours have a dollar cost but lack a usable baseline.</span></div>
            </div>}>
              <div class="li-line"><Plot mode="cost" hours={hours()} flow={flow()} cost={cost()} max={costMax()} /></div>
            </Show>
            <div class="li-band"><Plot mode="coverage" hours={hours()} flow={flow()} cost={cost()} max={0} /></div>
          </>)}
          <div class="li-dates" aria-hidden="true"><For each={ticks()}>{label => <span>{label}</span>}</For></div>
        </div>
        {legend(states(), k => keyLabel[k as keyof typeof keyLabel], 'coverage')}
        <div class="li-cost-detail">
          <div class="li-cost-reason">
            <span>{costReason(c()) || `${pricedHours()} of ${hours().length} hours indexed`}</span>
            <Show when={c()?.costPerResultUsd != null}><strong>{usd(c()?.costPerResultUsd)} {c()?.unpricedRuns ? 'known ' : ''}per result</strong></Show>
          </div>
          <Show when={active()} fallback={<p class="li-muted">Cost factors appear when you inspect an hour.</p>}>
            <dl>
              <div><dt>Fixed-basket cost per turn</dt><dd>{usd(c()?.stepPriceUsd)}</dd></div>
              <div><dt>Turns per result</dt><dd>{decimal(c()?.turnsPerResult)}</dd></div>
              <div><dt>Bot spend share</dt><dd>{share(c()?.botSpendShare)}</dd></div>
            </dl>
          </Show>
        </div>
      </article>
    </Show>
  </section>;
}
