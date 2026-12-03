import type { HostMetricsPoint } from '../../../contracts/generated/ops.ts';
import type { ChartPoint } from '../../../packages/ui/src/index.ts';

const share = (value: number | undefined, total: number | undefined) =>
  value != null && total != null && total > 0 ? value / total * 100 : undefined;

export const hostHistoryValue = {
  load: (p: HostMetricsPoint) => share(p.load1, p.cpus),
  ram: (p: HostMetricsPoint) => p.memFree == null || p.memTotal == null ? undefined : share(p.memTotal - p.memFree, p.memTotal),
  swap: (p: HostMetricsPoint) => share(p.swapUsed, p.swapTotal),
};

// The executor folds idle pulses into one heartbeat per minute. End a step at the next
// beat or one minute, whichever comes first, so a missing beat or value leaves a gap.
export function hostHistoryPoints(
  points: readonly HostMetricsPoint[],
  value: (p: HostMetricsPoint) => number | undefined,
): ChartPoint[] {
  return points.flatMap((point, index) => {
    const at = Date.parse(point.at);
    const v = value(point);
    const next = points[index + 1];
    const end = at + 60_000;
    return Number.isFinite(at) && v != null && Number.isFinite(v)
      ? [{ at, v, end: next ? Math.min(Date.parse(next.at) || end, end) : end }]
      : [];
  });
}
