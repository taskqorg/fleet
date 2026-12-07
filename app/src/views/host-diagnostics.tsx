import { createMemo, createSignal, For, Match, Show, Switch } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  AgeChip, AreaChart, Choice, DataTable, DetailSection, ErrorBanner, bytes, percent,
  type ChartSeries,
} from '../../../packages/ui/src/index.ts';
import type { HostMetricsPoint, HostMetricsSeriesReply, HostMetricsWindow, HostRow } from '../../../contracts/generated/ops.ts';
import { useOp } from '../store.ts';
import { hostHistoryPoints, hostHistoryValue } from './host-history.ts';

const columns: JSX.CSSProperties = {
  display: 'grid',
  'grid-template-columns': 'repeat(auto-fit, minmax(min(100%, 17rem), 1fr))',
  gap: 'var(--space-3)',
};

const windows = [{ id: '1h', label: '1h' }, { id: '6h', label: '6h' }, { id: '24h', label: '24h' }] as const;
const windowMs: Record<HostMetricsWindow, number> = { '1h': 3_600_000, '6h': 21_600_000, '24h': 86_400_000 };
const metrics = [
  { label: 'CPU load', tone: 'd1', value: hostHistoryValue.load },
  { label: 'RAM used', tone: 'd2', value: hostHistoryValue.ram },
  { label: 'Swap used', tone: 'd3', value: hostHistoryValue.swap },
] as const;

const pct = (n: number) => percent(n, 100).text;
const pages = (n: number) => n.toLocaleString() + ' pages';
const formatReading = (n: number | undefined, format: (v: number) => string) => n == null ? '—' : format(n);

function Trend(p: {
  label: string;
  history: HostMetricsSeriesReply;
  readings: { label: string; tone: ChartSeries['tone']; value: (p: HostMetricsPoint) => number | undefined }[];
  paging?: boolean;
}) {
  const latest = () => p.history.points.at(-1);
  const value = (read: (point: HostMetricsPoint) => number | undefined) => {
    const point = latest();
    return point && read(point);
  };
  const series = createMemo<ChartSeries[]>(() => p.readings.map(read => ({
    label: read.label, tone: read.tone, step: true, points: hostHistoryPoints(p.history.points, read.value),
  })));
  const max = createMemo(() => {
    const highest = series().reduce((top, s) => s.points.reduce((n, point) => Math.max(n, point.v), top), p.paging ? 1 : 100);
    if (!p.paging) return highest;
    const unit = 10 ** Math.floor(Math.log10(highest));
    return Math.ceil(highest / unit) * unit;
  });
  const available = () => series().some(s => s.points.length > 0);
  return <section aria-label={p.label} style={{ 'min-width': '0' }}>
    <header style={{
      display: 'flex', 'align-items': 'baseline', 'justify-content': 'space-between',
      'flex-wrap': 'wrap', gap: 'var(--space-2)', 'margin-block': 'var(--space-1)',
    }}>
      <h4 style={{ margin: '0', 'font-size': 'var(--font-size-sm)' }}>{p.label}</h4>
      <Show when={p.paging} fallback={<span class="num">{formatReading(value(p.readings[0].value), pct)}</span>}>
        <span style={{ display: 'inline-flex', gap: 'var(--space-2)' }}>
          <For each={p.readings.toReversed()}>{read => <span>
            <i class={['ac-key', read.tone]} aria-hidden="true" /> {read.label} <b class="num">{value(read.value)?.toLocaleString() ?? '—'}</b>
          </span>}</For>
        </span>
      </Show>
    </header>
    <Show when={available()} fallback={<span class="muted">
      {p.label === 'Swap used' && latest()?.swapTotal === 0 ? 'No swap configured.' : 'Readings unavailable.'}
    </span>}>
      <AreaChart label={p.paging ? 'Swap activity, pages per reading interval' : p.label}
        series={series()} from={p.history.to - windowMs[p.history.window]} to={p.history.to} now={p.history.to}
        max={max()} value={p.paging ? pages : pct} />
    </Show>
  </section>;
}

const paging = [
  { label: 'Out', tone: 'd4', value: (p: HostMetricsPoint) => p.swapOutPages },
  { label: 'In', tone: 'd2', value: (p: HostMetricsPoint) => p.swapInPages },
] satisfies Parameters<typeof Trend>[0]['readings'];

type Consumer = { command: string; fleet?: boolean; cpuPct?: number; memBytes: number };
function Consumers(p: { label: string; metric: 'CPU' | 'RAM'; rows?: Consumer[]; restricted?: boolean }) {
  return <DetailSection title={p.label}>
    <Show when={p.rows?.length} fallback={<span class="muted">
      {p.restricted ? 'Full system access required.' : 'Current process readings unavailable.'}
    </span>}>
      <DataTable label={p.label} head={<tr><th scope="col">Process</th><th scope="col">Source</th>
        <th scope="col">{p.metric}</th></tr>}>
        <For each={p.rows}>{row => <tr>
          <th scope="row" style={{ 'white-space': 'normal', 'overflow-wrap': 'anywhere' }}>{row.command}</th>
          <td data-label="Source"><span class="chip" style={{ 'padding-inline': 'var(--space-2)' }}>
            {row.fleet == null ? 'Unknown' : row.fleet ? 'Fleet' : 'External'}
          </span></td>
          <td data-label={p.metric} class="num">{p.metric === 'CPU' ? formatReading(row.cpuPct, pct) : bytes(row.memBytes).text}</td>
        </tr>}</For>
      </DataTable>
    </Show>
  </DetailSection>;
}

export function HostDiagnostics(p: {
  hostId: string; load?: HostRow['load']; fullAccess: boolean; clockOffsetMs: number;
}) {
  const [window, setWindow] = createSignal<HostMetricsWindow>('1h');
  // A bounded detail read on entry or window change. The chart needs no refresh timer.
  const history = useOp('host_metrics_series', () => p.fullAccess ? { hostId: p.hostId, window: window() } : null);
  const latest = () => history.data?.points.at(-1);
  return <div data-host-diagnostics="overview">
    <DetailSection title="Resource history" action={p.fullAccess ?
      <Choice label="History window" options={[...windows]} value={window()} onChange={id => setWindow(id as HostMetricsWindow)} />
      : undefined}>
      <Switch>
        <Match when={!p.fullAccess}><span class="muted">Full system access required.</span></Match>
        <Match when={history.error}>{error =>
          <ErrorBanner text={'History unavailable. ' + error()} onRetry={history.reload} />
        }</Match>
        <Match when={!history.data}><span class="muted" role="status">Loading history…</span></Match>
        <Match when={!history.data?.points.length}><span class="muted">No readings in this window.</span></Match>
        <Match when={history.data}>{data => <>
          <div style={columns}>
            <For each={metrics}>{metric =>
              <Trend label={metric.label} history={data()} readings={[metric]} />
            }</For>
            <Trend label="Swap activity" history={data()} readings={paging} paging />
          </div>
          <Show when={latest()}>{reading =>
            <span class="muted">Latest heartbeat <AgeChip t={Date.parse(reading().at)} clockOffsetMs={p.clockOffsetMs} /></span>
          }</Show>
        </>}</Match>
      </Switch>
    </DetailSection>
    <div style={columns}>
      <Consumers label="Top CPU" metric="CPU" rows={p.load?.topCpu} restricted={!p.fullAccess} />
      <Consumers label="Top RAM" metric="RAM" rows={p.load?.top} />
    </div>
  </div>;
}
