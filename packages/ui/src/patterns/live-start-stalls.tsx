import { For } from 'solid-js';
import { LiveRow, LiveStallAge, LiveStallReason } from '../controls/live-row.tsx';
import { WorkFacts } from '../controls/lists.tsx';

type StartStall = { taskId: string; code?: string | null; title: string; reason: string; host?: string | null; since: number };

export function LiveStartStalls(p: {
  rows: readonly StartStall[];
  offset?: number;
  passive?: boolean;
  stale?: boolean;
  onOpen?: (task: string, opener: HTMLButtonElement) => void;
}) {
  return <section class="live-starting" aria-label="Start stalls">
    <h2 class="live-h">Start stalls</h2>
    <ul class="live-list">
      <For each={p.rows} keyed={row => row.taskId}>{row => {
        const key = () => row().code ?? row().taskId;
        return <LiveRow kind="task" state="waiting" stateLabel="Start stalled" stale={p.stale} code={row().code ?? undefined} title={row().title}
          stallReturnKey={p.passive ? undefined : 'row:' + key()}
          onOpen={p.passive || !p.onOpen ? undefined : opener => p.onOpen?.(key(), opener)}
          facts={<WorkFacts before={<LiveStallReason reason={[row().host, row().reason].filter(Boolean).join(' · ')} tone="danger" />}
            time={<LiveStallAge since={row().since - (p.offset ?? 0)} />} />} />;
      }}</For>
    </ul>
  </section>;
}
