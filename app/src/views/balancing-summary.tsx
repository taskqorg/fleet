import { Show } from 'solid-js';
import { plural } from '../../../packages/ui/src/index.ts';
import { useView } from '../store.ts';
import type { BalanceViewReply } from '../../../contracts/generated/ops-people.ts';

export function balanceSummary(data: BalanceViewReply) {
  const running = data.hosts.reduce((n, host) => n + host.running, 0);
  const out = data.hosts.filter(host => host.intake === 'out').length;
  return `${running} running · ${data.queue?.length ?? 'Unknown'} queued · ${plural(out, 'host')} out`;
}

export function BalanceSummary() {
  const read = useView('balance_view', { window: 'now' });
  return <span class="muted" role="status">
    <Show when={read.data && read.state === 'current' && !read.stale && !read.error && read.data}>
      {data => balanceSummary(data())}
    </Show>
    <Show when={!read.data || read.state !== 'current' || read.stale || read.error}>Balance unknown</Show>
  </span>;
}
