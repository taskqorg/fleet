import { createMemo } from 'solid-js';
import { plural } from '../../../packages/ui/src/index.ts';
import { useView } from '../store.ts';
import type { BalanceViewReply } from '../../../contracts/generated/ops-people.ts';

export function balanceSummary(data: BalanceViewReply) {
  const running = data.hosts.reduce((n, host) => n + host.running, 0);
  const hostsOut = data.hosts.filter(host => host.intake === 'out').length;
  return formatBalanceCounts(running, data.queue?.length ?? 'Unknown', hostsOut);
}

function formatBalanceCounts(running: number, queued: number | 'Unknown', hostsOut: number) {
  return `${running} running · ${queued} queued · ${plural(hostsOut, 'host')} out`;
}

export function BalanceSummary() {
  const read = useView('balance_summary', {}, { quiet: 2000 });
  const text = createMemo(() => {
    const data = read.data;
    if (!data || read.state !== 'current' || read.stale || read.error) return 'Balance unknown';
    return formatBalanceCounts(data.running, data.queued, data.hostsOut);
  });
  return <span class="muted" role="status">{text()}</span>;
}
