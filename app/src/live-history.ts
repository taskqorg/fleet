import type { HostRow } from '../../contracts/generated/ops.ts';

/** Known values over a moving time window. A missing read or an unobserved bucket in a truncated read is a gap.
 * Positive observations in a partial bucket remain lower bounds. A confirmed zero remains zero. */
export function liveBuckets<T>(
  items: readonly T[] | null,
  now: number,
  size: number,
  at: (item: T) => number | null | undefined,
  value: (item: T) => number | null | undefined = () => 1,
  truncated = false,
): (number | null)[] {
  const buckets = 12;
  if (!items) return Array<null>(buckets).fill(null);
  const totals = Array<number>(buckets).fill(0);
  const partial = Array<boolean>(buckets).fill(truncated);
  const from = now - buckets * size;
  for (const item of items) {
    const timestamp = at(item);
    if (timestamp == null || !Number.isFinite(timestamp) || timestamp < from || timestamp > now) continue;
    const index = Math.min(buckets - 1, Math.floor((timestamp - from) / size));
    const measured = value(item);
    if (measured == null || !Number.isFinite(measured)) partial[index] = true;
    else totals[index] += measured;
  }
  return totals.map((sum, index) => sum === 0 && partial[index] ? null : sum);
}

/** Live counts a run as failed work unless it is a readiness check that finished and reported a gap: the executor ends
 * that host job `failed`, and the Problem "Host is not ready" owns the gap. A check that could not run (`project`,
 * `project-readiness`: an unreadable project, a deadline) still counts, as does a run that failed for any other cause. */
export function failedWork(run: { kind: string; state: string; problem?: string | null }): boolean {
  if (run.state !== 'failed') return false;
  const report = 'preparation failed: readiness-check-failed: ';
  return !(run.kind === 'host_job' && run.problem?.startsWith(report) && !/^project(-readiness)? /.test(run.problem.slice(report.length)));
}

type DiskSample = { at: number; free?: number | null; total?: number | null };

/** Pair a volume's capacity with its own fresh free-space reading. Prefer a newer coherent poll over an older inventory. */
export function currentLiveDisk(now: number, ...samples: (DiskSample | undefined)[]): {free?: number; total?: number} {
  const fresh = samples
    .filter((s): s is DiskSample & {free: number} => !!s && now >= s.at && now - s.at < 120_000 &&
      typeof s.free === 'number' && Number.isFinite(s.free) && s.free >= 0)
    .toSorted((a, b) => b.at - a.at);
  const paired = fresh.find(s => typeof s.total === 'number' && Number.isFinite(s.total) && s.total > 0 && s.total >= s.free);
  return paired ? {free: paired.free, total: paired.total!} : {free: fresh[0]?.free};
}

/** Placement refuses the host for low disk. The floor is the coordinator's own (placementDiskFloor in
 * go/coordinator/rules_disk_capacity.go); without its reading, contract.HostDiskFloorBytes. */
export function hostDiskLow(free?: number, total?: number, floor = 30_000_000_000): boolean {
  return free != null && total != null && free >= 0 && total > 0 && free <= total && free < floor;
}

/** The Live intake state of a host. A host placement refuses for low disk (rules_disk_capacity.go diskBudgetWait, the poll
 * sample at server-adjusted `now`) shows the refusal, not Available or Reserve; a paused host stays Paused. */
export function liveIntake(host: HostRow | undefined, online: boolean, now: number): {text: string; tone: string} {
  if (!host || !host.lastSeenAt) return { text: 'No data', tone: 'neutral' };
  if (!online) return { text: 'Offline', tone: 'danger' };
  if (host.pollError) return { text: 'Polls failing', tone: 'danger' };
  if (host.problems.some(p => p.kind === 'updating')) return { text: 'Updating', tone: 'attention' };
  if (!host.intake || !host.executes) return { text: 'Intake unavailable', tone: 'neutral' };
  // The poll sample placement refuses on (rules_disk_capacity.go diskBudgetWait), read at server-adjusted time.
  const load = host.load;
  const disk = currentLiveDisk(now, load && {at: load.diskSampleAt ?? load.at, free: load.diskFree, total: load.diskTotal});
  if (host.intake !== 'out' && hostDiskLow(disk.free, disk.total, host.diskCapacity?.refusalFloorBytes)) return { text: 'Refused: low disk', tone: 'danger' };
  // A host that refuses every waiting start for a fault (hosts.go refusingHosts) says so where intake is read; a host
  // that is only full or at its limit never carries refuses_starts and stays Full or Limit below.
  if (host.problems.some(p => p.kind === 'refuses_starts')) return { text: 'Refuses starts', tone: 'danger' };
  if (host.intake === 'out') return { text: 'Paused', tone: 'attention' };
  if (host.intake === 'spare') return { text: 'Reserve', tone: 'neutral' };
  if (host.slotLimit == null) return { text: 'Capacity unavailable', tone: 'neutral' };
  if (host.running >= host.slotLimit) return { text: 'Full', tone: 'attention' };
  if (host.concurrencyCap != null) return { text: `Limit ${host.concurrencyCap}`, tone: 'neutral' };
  return { text: host.running === 0 ? 'Available' : 'Accepting', tone: 'success' };
}
