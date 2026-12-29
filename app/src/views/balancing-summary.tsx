import { createMemo } from 'solid-js';
import { BalanceLine, plural, type BalanceLineData } from '../../../packages/ui/src/index.ts';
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
  // Every sign of life of a run touches this read, but the counts change only when a run starts, ends or waits.
  const read = useView('balance_summary', {}, { quiet: 10_000, afterCurrent: true });
  const data = createMemo(() => {
    if (!read.data || read.state !== 'current' || read.stale || read.error) return undefined;
    // Preview contract. T-FLT-748 supplies the actual computed placement sentence.
    return (read.data as typeof read.data & { line?: BalanceLineData }).line;
  });
  // Without a reading the line says why, not "Balance unknown".
  const reason = () => read.error ? `Balance could not be read: ${String(read.error)}` : read.data && (read.stale || read.state !== 'current') ? 'Balance reading is out of date, waiting for a fresh one' : undefined;
  return <BalanceLine data={data()} reason={reason()} passive={props.passive} loading={!read.data && !read.error} onOpen={event => {
    if (event.button !== 0 || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) return;
    event.preventDefault();
    go('/system/balancing', { retainSource: true, opener: event.currentTarget as HTMLElement });
  }} />;
}
