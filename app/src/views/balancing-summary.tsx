import { createMemo } from 'solid-js';
import { BalanceLine, plural, useTick } from '../../../packages/ui/src/index.ts';
import { useLocation } from '../router.ts';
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

export function BalanceSummary(props: { passive?: boolean }) {
  const [, go] = useLocation();
  const read = useView('balance_summary', {}, { quiet: 2000 });
  const tick = useTick(1000, () => read.data?.line?.quotaResetAt != null);
  const data = createMemo(() => {
    if (!read.data || read.state !== 'current' || read.stale || read.error) return undefined;
    const line = read.data.line;
    if (line?.quotaResetAt != null && line.quotaResetAt <= tick()) {
      return { ...line, now: 'Waiting for a fresh quota reading.' };
    }
    return line;
  });
  return <BalanceLine data={data()} passive={props.passive} loading={read.state === 'updating' && !read.data && !read.error} onOpen={event => {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) return;
    event.preventDefault();
    go('/system/balancing', { retainSource: true, opener: event.currentTarget as HTMLElement });
  }} />;
}
