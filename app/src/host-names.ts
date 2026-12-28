// Views that hold only a host id show the host's one label (hostLabel) from hosts_list; an unknown host shows its id.
import { hostLabel } from '../../packages/ui/src/index.ts';
import { useOp } from './store.ts';

export function useHostName() {
  const hosts = useOp('hosts_list', {}, { quiet: 30_000 });
  return (id: string) => hostLabel(hosts.data?.hosts.find(h => h.id === id) ?? { id });
}
