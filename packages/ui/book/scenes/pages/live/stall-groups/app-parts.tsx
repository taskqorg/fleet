// COPY of app/src/views/live-observations.tsx (origin/main + the fdesign intake proposal) and currentLiveDisk from app/src/live-history.ts.
// The book may not import app code, and Live intake and host resources live only in the app (not in packages/ui).
import { createSignal, For, Show } from 'solid-js';

import type { HostRow, LiveHostBucket, LiveHostHistoryReply } from './types.ts';
import {
  Button, HarnessMark, LiveHistoryPlot, bytes, clock, harnesses, type Harness,
} from '../../../../../src/index.ts';

const noHistory = Array<null>(12).fill(null);
const resources = ['CPU', 'RAM', 'Disk'] as const;
type Resource = typeof resources[number];
type Cursor = ReturnType<typeof createHistoryCursor>;

export const hostNames = new Map([
  ['owner-mac', 'Mac'],
  ['windows', 'Windows'],
  ['pds18-native', 'PDS-18'],
]);

export function createHistoryCursor() {
  const [kept, keep] = createSignal<number>();
  const [hover, preview] = createSignal<number>();
  return { selected: () => hover() ?? kept(), keep, preview };
}

export function historyInterval(history: LiveHostHistoryReply | null, index?: number) {
  if (index === undefined || !history) return 'Now';
  const from = history.fromMs + index * history.bucketMs;
  return `${clock(from).slice(0, 5)}–${clock(from + history.bucketMs).slice(0, 5)}`;
}

function intake(host: HostRow | undefined, online: boolean) {
  if (!host || !host.lastSeenAt) return { text: 'No data', tone: 'neutral' };
  if (!online) return { text: 'Offline', tone: 'danger' };
  if (host.pollError) return { text: 'Polls failing', tone: 'danger' };
  if (host.problems.some(p => p.kind === 'updating')) return { text: 'Updating', tone: 'attention' };
  // fdesign r2 proposal: a host that refuses every start says so where intake is read (target: a typed host refusal).
  if (host.problems.some(p => p.kind === 'refuses_starts')) return { text: 'Refuses starts', tone: 'danger' };
  if (!host.intake || !host.executes) return { text: 'Intake unavailable', tone: 'neutral' };
  if (host.intake === 'out') return { text: 'Paused', tone: 'attention' };
  if (host.intake === 'spare') return { text: 'Reserve', tone: 'neutral' };
  if (host.slotLimit == null) return { text: 'Capacity unavailable', tone: 'neutral' };
  if (host.running >= host.slotLimit) return { text: 'Full', tone: 'attention' };
  if (host.concurrencyCap != null) return { text: `Limit ${host.concurrencyCap}`, tone: 'neutral' };
  return { text: host.running === 0 ? 'Available' : 'Accepting', tone: 'success' };
}

export function LiveIntake(p: {
  hosts: readonly HostRow[] | undefined;
  history: LiveHostHistoryReply | null;
  fresh: (host: HostRow) => boolean;
  stale: boolean;
  historyStale: boolean;
  passive: boolean;
  onHost: (id: string) => void;
}) {
  const cursor = createHistoryCursor();
  return <section class="live-intake" aria-label="Intake and launches in the last hour" data-stale={p.stale ? '' : undefined}>
    <For each={[...hostNames]}>{([id, name]) => {
      const host = () => p.hosts?.find(h => h.id === id);
      const online = () => !!host() && !p.stale && p.fresh(host()!);
      const state = () => p.stale ? {text: 'Status unconfirmed', tone: 'neutral'} : intake(host(), online());
      const runs = () => p.history?.hosts.find(h => h.hostId === id)?.buckets;
      const count = (index?: number) => index == null ? runs()?.reduce((total, b) => total + b.starts, 0) : runs()?.[index]?.starts;
      const describe = (index?: number) => {
        const value = count(index);
        return `${index == null ? 'Last hour' : historyInterval(p.history, index)}: ${value == null ? 'launches unavailable' : `${value} ${value === 1 ? 'launch' : 'launches'}`}${p.historyStale ? ', stale' : ''}`;
      };
      const marks = () => [...new Set((host()?.harnessVersions ?? []).map(entry => entry.harness))]
        .filter((h): h is Harness => h in harnesses);
      return <div class="live-machine" data-tone={state().tone} aria-label={name}>
        <div class="live-machine-head">
          <Show when={!p.passive && host()} fallback={<b>{name}</b>}>
            <Button kind="quiet" cls="live-machine-name" label={name} returnKey={`intake:${id}`} onClick={() => p.onHost(id)} />
          </Show>
          <For each={marks()}>{h => <HarnessMark h={h} />}</For>
          <span class="mono live-machine-slots" aria-label="Occupied / effective slots">
            {online() ? `${host()!.running} / ${host()!.slotLimit ?? '–'}` : '–'}
          </span>
        </div>
        <div class="live-machine-facts">
          <span class="live-machine-state">{state().text}</span>
          <span class="live-machine-launches" data-stale={p.historyStale ? '' : undefined}>
            <span class="mono" data-tip={describe(cursor.selected())}>{count(cursor.selected()) ?? '–'}</span>
            <LiveHistoryPlot label={`${name} launches, five-minute buckets`} values={runs()?.map(b => b.starts) ?? noHistory}
              describe={describe} selected={cursor.selected()} onPreview={p.passive ? undefined : cursor.preview}
              onSelect={p.passive || !runs() ? undefined : cursor.keep} />
          </span>
        </div>
      </div>;
    }}</For>
  </section>;
}

const percentText = (value?: number) => value == null ? '–' : `${Math.round(value)}%`;
const finite = (value: number | undefined | null): value is number => value != null && Number.isFinite(value);
function utilization(free: number | undefined | null, total: number | undefined | null) {
  return finite(free) && finite(total) && total > 0 && free >= 0 && free <= total ? 100 * (1 - free / total) : undefined;
}
const tone = (value?: number) => value == null ? undefined : value >= 95 ? 'danger' as const : value >= 80 ? 'attention' as const : undefined;

export function LiveHostResources(p: {
  host: HostRow;
  history: LiveHostHistoryReply | null;
  cursor: Cursor;
  historyStale: boolean;
  now: number;
  online: boolean;
  passive: boolean;
}) {
  const buckets = () => p.history?.hosts.find(h => h.hostId === p.host.id)?.buckets;
  const selected = () => p.cursor.selected();
  const sample = () => selected() == null ? undefined : buckets()?.[selected()!];
  const current = (): Omit<LiveHostBucket, 'starts'> => {
    if (!p.online) return {};
    const load = p.host.load, inventory = p.host.disk;
    const disk = currentLiveDisk(p.now,
      load && {at: load.diskSampleAt ?? load.at, free: load.diskFree, total: load.diskTotal},
      inventory && {at: inventory.at, free: inventory.disk.free, total: inventory.disk.total});
    return {
      cpuLoadPct: finite(load?.load1) && load?.cpus ? 100 * load.load1 / load.cpus : undefined,
      ramUsedPct: utilization(load?.memFree, load?.memTotal),
      diskFreeBytes: disk.free,
      diskTotalBytes: disk.total,
      diskSeverity: p.host.diskCapacity?.stale ? undefined :
        p.host.diskCapacity?.warning === 'failure' ? 'danger' : p.host.diskCapacity?.warning === 'warning' ? 'attention' : undefined,
    };
  };
  const row = () => selected() == null ? current() : sample();
  const percent = (resource: Resource, point = row()) => resource === 'CPU' ? point?.cpuLoadPct :
    resource === 'RAM' ? point?.ramUsedPct : utilization(point?.diskFreeBytes, point?.diskTotalBytes);
  const severity = (resource: Resource, point = row()) => resource === 'Disk' ?
    (point?.diskSeverity === 'danger' || point?.diskSeverity === 'attention' ? point.diskSeverity : undefined) :
    tone(percent(resource, point));
  const diskText = () => {
    const point = row();
    return !finite(point?.diskFreeBytes) ? 'Disk space unavailable' :
      `${bytes(point.diskFreeBytes).text} free${finite(point.diskTotalBytes) ? ` / ${bytes(point.diskTotalBytes).text}` : ''}`;
  };
  // Swap only while it is trouble (pages/live.md, Projects and Hosts): in the open five minutes, else the newest complete ones.
  const swap = () => {
    const point = selected() == null ? (p.online ? buckets()?.at(-1) : undefined) : sample();
    return point?.swapPressure && finite(point.swapUsedBytes) && finite(point.swapTotalBytes) ?
      `Swap ${bytes(point.swapUsedBytes).text} / ${bytes(point.swapTotalBytes).text}${point.swapPressure === 'growing' ? ', growing' : ''}` : undefined;
  };
  return <div class="live-resources" data-stale={p.historyStale ? '' : undefined}>
    <For each={resources}>{name => {
      // Disk keeps one unit across all five-minute buckets. Unpaired historical free bytes are still useful.
      const values = () => buckets()?.map(point => name === 'Disk' ? point.diskFreeBytes ?? null : percent(name, point) ?? null) ?? noHistory;
      const describe = (index?: number) => {
        const point = index === undefined ? current() : buckets()?.[index];
        const reading = name === 'Disk' ? (finite(point?.diskFreeBytes) ? `${bytes(point.diskFreeBytes).text} free` : 'Unavailable') :
          (percent(name, point) == null ? 'Unavailable' : percentText(percent(name, point)));
        const warning = point ? severity(name, point) : undefined;
        const stale = index != null && p.historyStale ? ', stale' : '';
        return `${name}, ${historyInterval(p.history, index)}: ${reading}${warning ? `, ${warning === 'danger' ? 'critical' : 'warning'}` : ''}${stale}`;
      };
      return <div class="live-resource" data-tone={severity(name)}>
        <span class="live-resource-label">{name}</span>
        <LiveHistoryPlot label={`${p.host.id} ${name}, five-minute buckets`} values={values()}
          describe={describe} toneFor={index => {
            const point = buckets()?.[index];
            return point ? severity(name, point) : undefined;
          }}
          ceiling={name === 'Disk' ? undefined : 100} selected={selected()} onPreview={p.passive ? undefined : p.cursor.preview}
          onSelect={p.passive || !buckets() ? undefined : p.cursor.keep} />
        <strong class="mono" data-tip={describe(selected())}>{percentText(percent(name))}</strong>
      </div>;
    }}</For>
    <span class="live-disk-free"><Show when={swap()}>{text => <><span class="t-attention">{text()}</span> · </>}</Show>{diskText()}</span>
  </div>;
}

type DiskSample = {at: number; free?: number | null; total?: number | null};
export function currentLiveDisk(now: number, ...samples: (DiskSample | undefined)[]): {free?: number; total?: number} {
  const fresh = samples
    .filter((s): s is DiskSample & {free: number} => !!s && now >= s.at && now - s.at < 120_000 &&
      typeof s.free === 'number' && Number.isFinite(s.free) && s.free >= 0)
    .toSorted((a, b) => b.at - a.at);
  const paired = fresh.find(s => typeof s.total === 'number' && Number.isFinite(s.total) && s.total > 0 && s.total >= s.free);
  return paired ? {free: paired.free, total: paired.total!} : {free: fresh[0]?.free};
}
