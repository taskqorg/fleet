import { For, Show } from 'solid-js';
import { currentLiveDisk } from '../live-history.ts';
import type { HostRow, LiveHostBucket, LiveHostHourly, LiveHostInterval } from '../../../contracts/generated/ops.ts';
import { Button, LiveHourlyBars, bytes, hostLabel, liveBarScales, utcClock, type LiveHourCursor } from '../../../packages/ui/src/index.ts';

const resources = ['CPU', 'RAM', 'Disk'] as const;
export type Resource = typeof resources[number];

const finite = (value: number | undefined | null): value is number => value != null && Number.isFinite(value);
function freeShare(free: number | undefined | null, total: number | undefined | null) {
  return finite(free) && finite(total) && total > 0 && free >= 0 && free <= total ? free / total : undefined;
}
export const percent = (value?: number) => value == null ? '–' : `${Math.round(value)}%`;
export const diskUsedPercent = (value?: number) => value != null && value > 0 && value < .5 ? '<1%' : percent(value);
const loadTone = (value?: number) => (value ?? 0) >= 95 ? 'danger' as const : (value ?? 0) >= 80 ? 'attention' as const : undefined;
/** The pressure of one hour: CPU and RAM by their peak, disk as the coordinator judged the reading (diskLevel). */
export const liveLevel = (column: Resource, point: LiveHostInterval) => column !== 'Disk' ? loadTone(selectedValue(column, point)?.value) :
  point.diskSeverity === 'danger' || point.diskSeverity === 'attention' ? point.diskSeverity : undefined;
export const selectedValue = (column: Resource, point: LiveHostInterval) => column === 'CPU' ? point.cpuLoadPct : column === 'RAM' ? point.ramUsedPct : point.diskFreeBytes;
export const liveDiskPercent = (point: LiveHostInterval) => diskUsed(point.diskFreeBytes?.value, point.diskTotalBytes);

function diskUsed(free?: number, total?: number) {
  const share = freeShare(free, total);
  return share == null ? undefined : 100 * (1 - share);
}

export function LiveHostResources(p: {
  info: boolean;
  onInspect?: (metric: Resource, hour: number, preview: boolean) => void;
  host: HostRow;
  hourly?: LiveHostHourly;
  legacy?: LiveHostBucket;
  cursor: LiveHourCursor;
  now: number;
  online: boolean;
}) {
  const currentDisk = () => {
    if (!p.online) return {};
    const load = p.host.load, inventory = p.host.disk;
    return currentLiveDisk(p.now,
      load && {at: load.diskSampleAt ?? load.at, free: load.diskFree, total: load.diskTotal},
      inventory && {at: inventory.at, free: inventory.disk.free, total: inventory.disk.total});
  };
  const currentValue = (name: Resource) => {
    if (!p.online) return undefined;
    const load = p.host.load;
    if (name === 'CPU') return finite(load?.load1) && load?.cpus ? 100 * load.load1 / load.cpus : undefined;
    if (name === 'RAM') {
      const share = freeShare(load?.memFree, load?.memTotal);
      return share == null ? undefined : 100 * (1 - share);
    }
    return currentDisk().free;
  };
  const diskText = () => {
    const { free, total } = currentDisk();
    return !finite(free) ? 'Disk space unavailable' :
      `${bytes(free).text} free${finite(total) ? ` / ${bytes(total).text}` : ''}`;
  };
  const diskTrend = () => p.host.diskCapacity?.stale ? undefined : p.host.diskCapacity?.burnBytesPerHour ?? undefined;
  const recentText = () => {
    const point = p.hourly?.recent15m;
    if (!point) return 'Recent host measurements unavailable';
    return [`15 min to ${utcClock(point.toMs)}`, `${point.starts} starts`,
      point.outsideStarts ? `${point.outsideStarts} outside Focus` : '',
      point.cpuLoadPct ? `CPU ${percent(point.cpuLoadPct.value)}` : '',
      point.ramUsedPct ? `RAM ${percent(point.ramUsedPct.value)}` : '',
      point.diskFreeBytes ? `${bytes(point.diskFreeBytes.value).text} free` : '',
    ].filter(Boolean).join(' · ');
  };
  const trendText = () => {
    const burn = diskTrend();
    const freeDelta = burn == null ? undefined : -burn;
    return freeDelta == null ? '–' : (freeDelta > 0 ? '+' : '') + (freeDelta / 1e9).toFixed(2) + ' GB/h';
  };
  if (p.info) return <>
    <span class="live-disk-free">
      <Show when={p.online && p.legacy?.swapPressure && finite(p.legacy.swapUsedBytes) && finite(p.legacy.swapTotalBytes)}>
        <span class="t-attention">Swap {bytes(p.legacy!.swapUsedBytes!).text} / {bytes(p.legacy!.swapTotalBytes!).text}
          {p.legacy?.swapPressure === 'growing' ? ', growing' : ''} · </span>
      </Show>{diskText()}
    </span>
    <div class="live-disk-trend"><strong>Free space trend</strong>
      <Button type="button" kind="quiet" cls="live-disk-recent mono" label={trendText()} tip={recentText()} activateTip
        name={`Free space trend ${diskTrend() == null ? 'unavailable' : trendText()}. ${recentText()}`} />
    </div>
  </>;
  return <div class="live-resources">
    <For each={resources}>{name => {
      const shown = () => currentValue(name);
      const formatted = () => {
        if (name !== 'Disk') return percent(shown());
        const { free, total } = currentDisk();
        // Without the capacity the used share is unknown; the free bytes stay in the tip and the expanded row.
        return diskUsedPercent(diskUsed(free, total));
      };
      const samples = () => p.hourly?.points.map(point => {
        const sample = selectedValue(name, point);
        const reading = name === 'Disk' ? liveDiskPercent(point) : sample?.value;
        return {
          value: reading ?? null,
          unplotted: name === 'Disk' && reading == null && sample ? bytes(sample.value).text + ' free · share unavailable' : undefined,
          level: liveLevel(name, point),
          reason: sample ? [name === 'Disk' && reading != null ? bytes(sample.value).text + ' free' : '',
            `${sample.observedMinutes} of ${point.expectedMinutes} observed minutes`].filter(Boolean).join(' · ') : undefined,
        };
      });
      const warning = () => name === 'Disk' ? p.host.diskCapacity?.stale ? undefined :
        p.host.diskCapacity?.warning === 'failure' ? 'danger' : p.host.diskCapacity?.warning === 'warning' ? 'attention' : undefined
        : loadTone(shown());
      return <div class="live-resource" data-tone={warning()}>
        <span class="live-resource-label">{name === 'Disk' ? 'Disk used' : name}</span>
        <LiveHourlyBars label={`${hostLabel(p.host)} ${name === 'Disk' ? 'disk used' : name}`} cursor={p.cursor}
          samples={samples()} onInspect={p.onInspect && ((hour, preview) => p.onInspect?.(name, hour, preview))}
          scale={liveBarScales[name]} markResourcePeaks format={name === 'Disk' ? diskUsedPercent : percent} />
        <strong class="mono" data-tip={name === 'Disk' ? diskText() : undefined}>{formatted()}</strong>
      </div>;
    }}</For>
  </div>;
}
