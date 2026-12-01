import { createMemo, createSignal, createUniqueId, For, Show } from 'solid-js';
import { duration, utcHourLabel, utcTimeLabel } from '../format.ts';
import { Button } from './primitives.tsx';
import { HostBand, type HostBandProps } from './host-band.tsx';
import { Choice } from './forms.tsx';
import { DataTable, Disclosure } from './tables.tsx';
import { compareBins, history, labels, outcomes, terminalOutcomes, type HostGraphRun, type RunCoverage, type Sample } from './host-graphs-model.ts';

type PackedRun = ReturnType<typeof history>[number];
type Bin = ReturnType<typeof compareBins>[number];
type Reading = Bin['load'];

const interval = (r: HostGraphRun, now: number) => utcTimeLabel(r.from) + ' – ' + (r.to === null ? 'now' : utcTimeLabel(r.to)) +
  ' UTC · ' + duration(((r.to ?? now) - r.from) / 1000).text;
const rounded = (value: number) => new Intl.NumberFormat('en', { maximumFractionDigits: 1 }).format(value);
const readingText = (reading: Reading) => {
  const value = reading.value === null ? 'No sample' : rounded(reading.value) + '%';
  return reading.quality === 'offline' ? 'Offline' : reading.quality === 'stale' ? 'Stale · ' + value : value;
};
const binsModes = [{ id: 'stacked', label: 'Stacked' }, { id: 'grouped', label: 'Side by side' }];

export type HostGraphMode = 'stacked' | 'grouped';
export type HostGraphOptions = {
  now: number;
  runs: readonly HostGraphRun[];
  samples: readonly Sample[];
  coverage?: readonly RunCoverage[];
  mode: HostGraphMode;
  onMode: (mode: HostGraphMode) => void;
  selected?: string;
  onSelect: (id?: string) => void;
  onInspect: (id: string) => void;
};

export function HostGraphRunFacts(p: { run: HostGraphRun; now: number }) {
  return <>
    <span class="hg-detail-name">
      <span data-outcome={p.run.outcome} class="hg-state"><i aria-hidden="true" />{labels[p.run.outcome]}</span>
      <span>{p.run.name}</span>
    </span>
    <span class="hg-detail-time">{interval(p.run, p.now)}</span>
  </>;
}

function Timeline(p: HostGraphOptions & { marks: readonly PackedRun[] }) {
  const [preview, setPreview] = createSignal<string>();
  const heading = createUniqueId();
  const shown = createMemo(() => p.marks.find(r => r.id === (preview() ?? p.selected)));
  const count = createMemo(() => Math.max(0, ...p.marks.map(r => r.lane + 1)));
  const step = (direction: -1 | 1) => {
    const i = p.marks.findIndex(r => r.id === p.selected);
    const n = p.marks.length;
    if (n > 0) p.onSelect(p.marks[(i < 0 ? (direction === 1 ? 0 : n - 1) : (i + direction + n) % n)].id);
    setPreview(undefined);
  };

  return <section class="hg-zone" aria-labelledby={heading}>
    <div class="hg-heading">
      <h3 id={heading}>Run history</h3>
      <span class="hg-scale">{p.marks.length} intervals · {p.coverage ? 'partial coverage' : 'peak overlap ' + count()}</span>
    </div>
    <Show when={p.marks.length} fallback={<p class="hg-empty">No runs in this window</p>}>
      <div class="hg-timeline hg-grid" style={{ '--lanes': String(count()) }}
        onPointerLeave={() => setPreview(undefined)}
        onKeyDown={e => { if (e.key === 'Escape') { setPreview(undefined); p.onSelect(); } }}>
        <Show when={p.coverage}>{coverage =>
          <div class="hg-timeline-coverage" aria-hidden="true">
            <For each={coverage()}>{bin => <span class="hg-bin" data-coverage={bin.active ? 'known' : 'unknown'} />}</For>
          </div>
        }</Show>
        <For each={p.marks} keyed={r => r.id}>{r => (
          <span class="hg-mark" data-run={r().id} data-outcome={r().outcome} data-active={shown()?.id === r().id ? '' : undefined}
            style={{ '--x': r().left + '%', '--w': r().width + '%', '--lane': String(r().lane) }}
            onPointerEnter={e => { if (e.pointerType === 'mouse') setPreview(r().id); }}
            onFocusIn={() => setPreview(r().id)} onFocusOut={() => setPreview(undefined)}>
            <Button cls="hg-run" kind="quiet" label={r().name}
              name={labels[r().outcome] + ' · ' + r().name + (r().taskCode ? ' · ' + r().taskCode : '') + ' · ' + interval(r(), p.now)}
              pressed={p.selected === r().id} onClick={() => { p.onSelect(r().id); setPreview(undefined); }} />
          </span>
        )}</For>
      </div>
      <div class="hg-axis mono" aria-hidden="true"><span>−24h</span><span>−18h</span><span>−12h</span><span>−6h</span><span>Now</span></div>
      <div class="hg-inspector">
        <div class="hg-run-details" role="status" aria-atomic="true">
          <Show when={shown()} fallback={<span class="muted">Select a run to inspect</span>}>{entry =>
            <HostGraphRunFacts run={entry()} now={p.now} />
          }</Show>
        </div>
        <div class="hg-step" role="group" aria-label="Browse runs in start order">
          <Button label="Previous run" icon="arrow-left" iconOnly kind="quiet" onClick={() => step(-1)} />
          <Button label="Next run" icon="arrow-right" iconOnly kind="quiet" onClick={() => step(1)} />
          <span data-book-focus="host-graph-inspect">
            <Button label="Open selected run inspector" icon="file-text" iconOnly kind="quiet"
              disabledReason={p.selected ? undefined : 'Select a run first'} onClick={() => p.selected && p.onInspect(p.selected)} />
          </span>
        </div>
      </div>
    </Show>
    <ul class="hg-legend" aria-label="Run states">
      <For each={outcomes}>{key => <li data-outcome={key}><i aria-hidden="true" />{labels[key]}</li>}</For>
    </ul>
  </section>;
}

function Readings(p: { label: string; metric: 'load' | 'memory'; scale: number; values: readonly Reading[]; guide?: number }) {
  const latest = () => p.values.at(-1)!;
  const lastValid = () => p.values.findLast(r => r.quality === 'sampled' && r.value !== null);
  return <div class="hg-reading-card" data-metric={p.metric}>
    <div class="hg-reading-head">
      <span class="hg-reading-label">{p.label}</span>
      <strong class="mono" data-latest={p.metric} data-quality={latest().quality}>{readingText(latest())}</strong>
    </div>
    <Show when={lastValid()}>{r =>
      <span class="hg-scale hg-reading-time">
        {latest() === r() ? '' : 'Last valid ' + readingText(r()) + ' · '}{utcTimeLabel(r().at!)} UTC
      </span>
    }</Show>
    <div class="hg-bins hg-grid" data-metric={p.metric} aria-hidden="true" data-scale={p.scale}>
      <Show when={p.guide}><i class="hg-guide" style={{ bottom: p.guide! / p.scale * 100 + '%' }} /></Show>
      <For each={p.values}>{r => <span class="hg-bin hg-reading" data-quality={r.quality}
        data-zero={r.quality === 'sampled' && r.value === 0 ? '' : undefined} data-tip={readingText(r)}>
        <Show when={r.quality === 'sampled' && r.value !== null}>
          <i style={{ '--h': r.value! / p.scale * 100 + '%' }} />
        </Show>
      </span>}</For>
    </div>
  </div>;
}

function Outcomes(p: { bins: readonly Bin[]; mode: HostGraphMode; onMode: HostGraphOptions['onMode'] }) {
  const max = createMemo(() => Math.max(1, ...p.bins.map(b => b.terminal ? terminalOutcomes.reduce((n, k) => n + b.terminal![k], 0) : 0)));
  return <section class="hg-zone" aria-label="Terminal outcomes">
    <div class="hg-heading">
      <h3>Terminal outcomes</h3><span class="hg-scale">0–{max()} endings per hour</span>
      <Choice label="Terminal outcome layout" options={binsModes} value={p.mode} onChange={mode => p.onMode(mode === 'grouped' ? 'grouped' : 'stacked')} />
    </div>
    <div class="hg-bins hg-grid hg-outcomes" data-mode={p.mode} data-scale={max()} aria-hidden="true">
      <For each={p.bins}>{(bin, i) => <span class="hg-bin hg-outcome-bin" data-hour={i()}
        data-coverage={bin.terminal ? 'known' : 'unknown'}
        data-zero={bin.terminal && terminalOutcomes.every(k => bin.terminal![k] === 0) ? '' : undefined}
        data-tip={utcHourLabel(bin.from) + ' · ' + (bin.terminal ? terminalOutcomes.map(k => bin.terminal![k] +' '+labels[k].toLowerCase()).join(' · ') : 'Unknown outcomes')}>
        <Show when={bin.terminal}>{counts =>
          <For each={terminalOutcomes}>{k => <i data-outcome={k} data-count={counts()[k]} style={{ '--h': counts()[k] / max() * 100 + '%' }} />}</For>
        }</Show>
      </span>}</For>
    </div>
  </section>;
}

function Concurrency(p: { bins: readonly Bin[] }) {
  const max = createMemo(() => Math.max(1, ...p.bins.map(b => b.active ?? 0)));
  return <section class="hg-zone" aria-label="Concurrency at hour end">
    <div class="hg-heading">
      <h3>Running before hour end</h3><span class="hg-scale">0–{max()} concurrent</span>
    </div>
    <div class="hg-bins hg-grid hg-active" data-scale={max()} aria-hidden="true">
      <For each={p.bins}>{(bin, i) => <span class="hg-bin hg-active-bin" data-hour={i()}
        data-coverage={bin.active === null ? 'unknown' : 'known'} data-zero={bin.active === 0 ? '' : undefined}
        data-tip={utcHourLabel(bin.to) + ' · ' + (bin.active === null ? 'Unknown concurrency' : bin.active + ' running just before')}>
        <Show when={bin.active !== null}><i data-count={bin.active!} style={{ '--y': bin.active! / max() * 100 + '%' }} /></Show>
      </span>}</For>
    </div>
    <div class="hg-axis mono" aria-hidden="true"><span>−24h</span><span>−18h</span><span>−12h</span><span>−6h</span><span>Now</span></div>
    <Show when={p.bins.some(b => b.terminal === null || b.active === null)}>
      <p class="hg-notes">Hatching shows unknown coverage. The lanes still show sampled intervals. Baseline marks show measured zero.</p>
    </Show>
  </section>;
}

function HostGraphs(p: HostGraphOptions & { bins: readonly Bin[] }) {
  const marks = createMemo(() => history(p.runs, p.now));
  return <div class="hg" data-ui="host-graphs">
    <div class="hg-window">
      <b>Last 24 hours · synthetic fixture</b><span>1-hour bins · UTC</span>
    </div>
    <Timeline {...p} marks={marks()} />
    <Outcomes bins={p.bins} mode={p.mode} onMode={p.onMode} />
    <Concurrency bins={p.bins} />
    <Disclosure summary="Hourly values" summaryClass="hg-values">
      <p class="hg-notes">Normalized load is the 1-minute load average divided by logical CPUs. The guide marks 100%. Readings use the latest valid sample within each hour. Gaps carry no reading.</p>
      <p class="hg-notes">Ends are counted once in their hour. Running measures concurrency just before the next boundary. An unknown interval contributes no count to the plots.</p>
      <DataTable label="Host readings, terminal outcomes and concurrency by hour (UTC)" head={<tr>
        <th scope="col">Hour UTC</th><th scope="col">Normalized load</th><th scope="col">Memory used</th>
        <For each={terminalOutcomes}>{k => <th scope="col">{labels[k]}</th>}</For>
        <th scope="col">Running before hour end</th>
      </tr>}>
        <For each={p.bins}>{bin => <tr>
          <th scope="row">{utcHourLabel(bin.from)}–{utcHourLabel(bin.to)}</th>
          <td>{readingText(bin.load)}</td><td>{readingText(bin.memory)}</td>
          <For each={terminalOutcomes}>{k => <td>{bin.terminal?.[k] ?? 'Unknown'}</td>}</For>
          <td>{bin.active ?? 'Unknown'}</td>
        </tr>}</For>
      </DataTable>
    </Disclosure>
  </div>;
}

export function HostBandWithGraphs(p: HostGraphOptions & { band: HostBandProps }) {
  const bins = createMemo(() => compareBins(p.runs, p.samples, p.now, p.coverage));
  const loadScale = createMemo(() => Math.max(100, Math.ceil(Math.max(0, ...bins().map(b => b.load.quality === 'sampled' ? b.load.value ?? 0 : 0)) / 50) * 50));
  return <HostBand {...p.band}
    headerMetrics={<section class="hg-header" aria-label="Latest host readings and hourly history">
      <div class="hg-header-charts">
        <Readings label="Normalized load" metric="load" scale={loadScale()} guide={100} values={bins().map(b => b.load)} />
        <Readings label="Memory used" metric="memory" scale={100} values={bins().map(b => b.memory)} />
      </div>
      <ul class="hg-legend" aria-label="Reading states">
        <li data-key="missing"><i aria-hidden="true" />No sample</li>
        <li data-key="stale"><i aria-hidden="true" />Stale</li>
        <li data-key="offline"><i aria-hidden="true" />Offline</li>
        <li data-key="zero"><i aria-hidden="true" />Zero</li>
      </ul>
    </section>}
    graphs={<HostGraphs {...p} bins={bins()} />} />;
}
