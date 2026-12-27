import { createMemo, Show } from 'solid-js';
import { AgeChip, DetailSection, KvRow, ProblemRow, Sparkline, bytes, duration } from '../../../packages/ui/src/index.ts';
import type { HostDiskCapacity as Reading } from '../../../contracts/generated/ops.ts';

export function currentDiskCapacity(reading: Reading | undefined, now: number, online: boolean) {
  return online && reading != null && !reading.stale && now - reading.at < 180_000 ? reading : undefined;
}

export function HostDiskCapacity(p: { reading?: Reading; online: boolean; now: number; clockOffsetMs: number }) {
  const current = () => currentDiskCapacity(p.reading, p.now, p.online);
  const points = createMemo(() => (p.reading?.points ?? []).map(point => point.freeBytes ?? null));
  const readings = createMemo(() => points().filter(point => point !== null));
  const burn = () => current()?.burnBytesPerHour;
  const eta = () => current()?.hoursToRefusal;

  return <DetailSection title="Disk capacity" action={<Show when={p.reading}>{r =>
    <AgeChip t={r().at} clockOffsetMs={p.clockOffsetMs} />
  }</Show>}>
    <Show when={p.reading} fallback={<span class="muted">Disk readings unavailable</span>}>{r => <>
      <Show when={current()?.warning}>{severity =>
        <ProblemRow title={severity() === 'failure' ? 'Disk space critical' : 'Disk space running low'}
          facts="The Fleet data volume is low on space or is projected to reach the placement refusal floor soon." severity={severity()} actions={[]} />
      }</Show>
      <KvRow icon="save" label={current() ? 'Free space' : 'Last known free space'} value={bytes(r().freeBytes).text} />
      <KvRow icon="activity" label="Burn rate" value={burn() == null ? 'Unavailable'
        : burn()! > 0 ? bytes(burn()!).text + '/h' : 'Free space stable or rising'} />
      <KvRow icon="clock" label="Estimated time to placement refusal"
        value={eta() == null ? '—' : eta() === 0 ? 'Refused' : duration(eta()! * 3600).text} />
      <Show when={readings().length > 1}>
        <figure class="disk-head" style={{ margin: '0' }}>
          <Sparkline values={points()} label={`Available disk space over the last 24 hours, from ${bytes(readings()[0]!).text} to ${bytes(r().freeBytes).text}`} />
          <figcaption class="muted">Free space over the last 24 hours</figcaption>
        </figure>
      </Show>
    </>}</Show>
  </DetailSection>;
}
