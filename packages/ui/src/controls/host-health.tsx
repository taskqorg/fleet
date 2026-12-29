import { createMemo, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { HostHealthPoint, HostHealthReply, HostPressureSignal, HostPressureWindow } from '../../../../contracts/generated/ops.ts';
import { bytes, healthRange, stamp, type Measured } from '../format.ts';
import { FigureTile, Sparkline } from './figure-tile.tsx';
import { DetailSection, KvRow, Num } from './primitives.tsx';
import { MarkedStatus } from './status-line.tsx';
import { Disclosure } from './tables.tsx';

const labels: Record<HostPressureSignal, string> = {
  memory: 'Host under memory pressure',
  swap: 'Host swap use was high',
  consumer: 'Host had a large memory consumer',
};

const grid = {
  display: 'grid',
  'grid-template-columns': 'repeat(auto-fit, minmax(min(100%, 22rem), 1fr))',
  'column-gap': 'var(--space-5)',
} as const;
const valueAndTrend = {
  display: 'inline-flex', 'align-items': 'center', gap: 'var(--space-3)',
  'flex-wrap': 'wrap', 'justify-content': 'flex-end',
} as const;
const triggerStyle = {
  display: 'inline-flex', 'min-block-size': '44px', 'align-items': 'center',
  gap: 'var(--space-1)', 'vertical-align': 'middle',
} as const;
const metrics = [
  { label: 'Swap used', key: 'swapUsed', unit: 'bytes' },
  { label: 'Memory pressure', key: 'memorySomeAvg10', unit: 'percent' },
  { label: 'CPU pressure', key: 'cpuSomeAvg10', unit: 'percent' },
  { label: 'I/O pressure', key: 'ioSomeAvg10', unit: 'percent' },
  { label: 'Work disk free', key: 'workDiskFree', unit: 'bytes' },
] as const;

const measured = (value: number | undefined): Measured => value === undefined
  ? { value: null, basis: 'unavailable', reason: 'No reading' } : { value, basis: 'measured' };
const size = (value: number | undefined) => <Num m={measured(value)} kind="bytes" />;
const pctText = (value: number) => `${value.toFixed(1)}%`;
const percent = (value: number) => <span class="num">{pctText(value)}</span>;
const pressureLevels: Record<string, string> = { normal: 'Normal', warning: 'Warning', critical: 'Critical' };
const levelName = (level: string | undefined) => pressureLevels[level ?? ''];

type Metric = 'memFree' | typeof metrics[number]['key'];

export function HostHealthReadings(p: { health?: HostHealthReply | null; now: number; timeZone?: string }) {
  const latest = () => p.health?.points.at(-1);
  const stale = () => !!latest() && p.now - Date.parse(latest()!.at) > 90_000;
  const showWorkDisk = () => p.health?.points.some(point => point.workDiskFree !== undefined);
  const displayPoints = createMemo(() => {
    const points: (HostHealthPoint | null)[] = [];
    const health = p.health;
    if (!health) return points;
    const addGaps = (from: number, to: number) => {
      for (let at = from + 60_000; at + 30_000 < to; at += 60_000) points.push(null);
    };
    let previous = health.fromMs;
    for (const point of health.points) {
      const at = Date.parse(point.at);
      addGaps(previous, at);
      points.push(point);
      previous = at;
    }
    addGaps(previous, health.toMs);
    return points;
  });
  const read = (point: HostHealthPoint, metric: Metric) =>
    metric === 'workDiskFree' && !showWorkDisk() ? point.diskFree : point[metric];
  const trend = (metric: Metric) => displayPoints().map(point => point ? read(point, metric) ?? null : null);
  const trendLabel = (label: string, values: (number | null)[], format: (v: number) => string) => {
    const observed = values.filter(v => v !== null);
    const summary = observed.length > 1 ? `, ${format(observed[0])} to ${format(observed.at(-1)!)}` :
      observed.length ? `, ${format(observed[0])}` : ', no readings';
    return `${label}${summary}.${observed.length < values.length ? ' Some readings are missing.' : ''}`;
  };
  const memorySub = () => {
    if (stale()) return 'Last known';
    const first = p.health?.points.find(point => point.memFree !== undefined);
    const last = latest();
    if (first?.memFree !== undefined && last?.memFree !== undefined && first.memFree !== last.memFree) {
      const minutes = Math.round((Date.parse(last.at) - Date.parse(first.at)) / 60_000);
      if (minutes > 0) return `${last.memFree < first.memFree ? 'Down' : 'Up'} from ${bytes(first.memFree).text} over ${minutes} min`;
    }
    return undefined;
  };
  return <>
    <DetailSection title="Host health">
      <Show when={p.health && latest()} fallback={<p class="muted">Host readings unavailable.</p>}>
        <KvRow label="Last 10 minutes" value={<span class="num">{healthRange(p.health!.fromMs, p.health!.toMs, p.timeZone)}</span>} />
        <Show when={stale()}><KvRow label="Last known readings" value={<time datetime={latest()!.at}>{stamp(Date.parse(latest()!.at), p.now)}</time>} /></Show>
        <div style={{ ...grid, 'align-items': 'center' }}>
          <FigureTile label="Memory available" value={measured(latest()?.memFree)} kind="bytes" stale={stale()}
            sub={memorySub()} trend={trend('memFree')} trendLabel={trendLabel('Available memory', trend('memFree'), value => bytes(value).text)} />
          <For each={p.health!.pressure}>{window =>
            <KvRow icon="triangle-alert" label={labels[window.signal]}
              value={<span class="num">{healthRange(window.fromMs, window.toMs, p.timeZone)}</span>} />
          }</For>
        </div>
        <div style={grid}><For each={metrics}>{metric => {
          const label = () => metric.key === 'workDiskFree' && !showWorkDisk() ? 'Data disk free' : metric.label;
          const value = () => read(latest()!, metric.key);
          const values = () => trend(metric.key);
          const asNumber = () => metric.unit === 'bytes' ? size(value()) :
            value() !== undefined ? percent(value()!) :
            <span class="muted">{metric.key === 'memorySomeAvg10' ? levelName(latest()?.memoryPressureLevel) ?? 'Unavailable' : 'Unavailable'}</span>;
          return <KvRow label={label()} value={<span style={valueAndTrend}>
            <span>{asNumber()}<Show when={metric.key === 'swapUsed' && latest()?.swapTotal !== undefined}>
              {' '}<span class="muted">/</span>{' '}{size(latest()?.swapTotal)}
            </Show></span>
            <Show when={values().some(v => v !== null)}>
              <Sparkline values={values()} label={trendLabel(label(), values(), metric.unit === 'bytes' ? value => bytes(value).text : pctText)} />
            </Show>
          </span>} />;
        }}</For></div>
        <Show when={metrics.some(metric => metric.unit === 'percent' && trend(metric.key).some(v => v !== null))}>
          <p class="muted">Pressure shows time stalled over 10 seconds (PSI some).</p>
        </Show>
      </Show>
    </DetailSection>
    <Show when={latest()?.topRss?.length}>
      <DetailSection title={stale() ? 'Last known top memory consumers' : 'Top memory consumers'}>
        <For each={latest()?.topRss}>{consumer => <KvRow label={consumer.command} value={size(consumer.residentBytes)} />}</For>
      </DetailSection>
    </Show>
  </>;
}

export function HostPressureDisclosure(p: { host?: string; window: HostPressureWindow; open?: boolean; summaryClass?: string; onToggle?: (open: boolean) => void; timeZone?: string; children?: JSX.Element }) {
  return <Disclosure open={p.open} summaryClass={p.summaryClass} onToggle={p.onToggle} summary={<span style={triggerStyle}>
    <span style={{ color: 'var(--attention-fg)' }}><MarkedStatus icon="triangle-alert">{labels[p.window.signal]}</MarkedStatus></span>
  </span>}>
    <Show when={p.host}><KvRow label="Host" value={p.host} /></Show>
    <KvRow label="Overlapped" value={<span class="num">{healthRange(p.window.fromMs, p.window.toMs, p.timeZone)}</span>} />
    {p.children}
  </Disclosure>;
}

export function HostPressureReadings(p: { points: readonly HostHealthPoint[]; signal: HostPressureSignal }) {
  const values = (key: keyof HostHealthPoint) => p.points.flatMap(point => {
    const value = point[key];
    return typeof value === 'number' ? [value] : [];
  });
  const peak = (key: keyof HostHealthPoint) => {
    const observed = values(key);
    return observed.length ? Math.max(...observed) : undefined;
  };
  const lowestMemory = () => {
    const observed = values('memFree');
    return observed.length ? Math.min(...observed) : undefined;
  };
  const memoryLevel = () => ['critical', 'warning', 'normal'].find(level => p.points.some(point => point.memoryPressureLevel === level));
  const largestConsumer = () => {
    const consumers = p.points.flatMap(point => point.topRss ?? []);
    return consumers.reduce<(typeof consumers)[number] | undefined>((largest, consumer) =>
      !largest || consumer.residentBytes > largest.residentBytes ? consumer : largest, undefined);
  };
  return <>
    <Show when={peak('memorySomeAvg10') !== undefined} fallback={<Show when={memoryLevel()}>
      <KvRow label="Peak memory pressure" value={levelName(memoryLevel())} />
    </Show>}>
      <KvRow label="Peak memory PSI (10s)" value={percent(peak('memorySomeAvg10')!)} />
    </Show>
    <Show when={lowestMemory() !== undefined}><KvRow label="Lowest memory available" value={size(lowestMemory())} /></Show>
    <Show when={peak('swapUsed') !== undefined}><KvRow label="Peak swap used" value={size(peak('swapUsed'))} /></Show>
    <Show when={p.signal === 'consumer' ? largestConsumer() : undefined} keyed>{consumer =>
      <KvRow label="Largest memory consumer" meta={consumer.command} value={size(consumer.residentBytes)} />
    }</Show>
  </>;
}
