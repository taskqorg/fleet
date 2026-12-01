import { Show } from 'solid-js';
import { DetailSection, ErrorBanner, KvRow } from '../../../../../../src/index.ts';
import { SwarmPanel, type FixtureBoard } from './swarm-panel.tsx';
import { ConfigureLink } from './links.tsx';
import { taskCode } from './model.ts';

export function TaskSwarmScene(p: { path: string; board: FixtureBoard; mode: string }) {
  const mode = () => p.mode;
  const owner = '/projects/TST/tasks/' + taskCode;
  return <section class="stack fixture-scene" aria-label="Task Swarm" data-scene="DB-SWARM-BOARD">
    <DetailSection title="Task Swarm">
      <KvRow label="Task owner" value={<ConfigureLink to={owner} label="Verify harbor delivery receipts" />} />
      <KvRow label="Scope" value="This task's shared board" />
    </DetailSection>
    <Show when={mode() !== 'denied'} fallback={<ErrorBanner text="The role fixture cannot read this task board." />}>
      <SwarmPanel path={p.path} board={p.board} />
    </Show>
  </section>;
}
