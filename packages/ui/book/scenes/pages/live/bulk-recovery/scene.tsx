import { createSignal, For, Show } from 'solid-js';
import { Button, LiveRow, LiveStallAge, LiveStallCount, LiveStallReason, StallRecovery, WorkFacts,
  type RecoveryAction, type RecoveryResult } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { NOW } from '../../../../clock.ts';
import { items, mixed, passive } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const passiveMode = () => props.path.endsWith('passive');
  const [selected, setSelected] = createSignal<string>();
  const [writes, setWrites] = createSignal('');
  const [withdrawn, setWithdrawn] = createSignal<string[]>([]);
  let opening: HTMLElement | undefined;
  let scrollTop = 0;
  const open = (code: string) => {
    opening = document.activeElement instanceof HTMLElement ? document.activeElement : undefined;
    scrollTop = opening?.closest('.shell-main')?.scrollTop ?? 0;
    setSelected(code);
    requestAnimationFrame(() => document.querySelector<HTMLElement>('.recovery-preview-detail h2')?.focus());
  };
  const back = () => {
    setSelected(undefined);
    requestAnimationFrame(() => {
      opening?.focus({ preventScroll: true });
      const scroll = opening?.closest('.shell-main');
      if (scroll) scroll.scrollTop = scrollTop;
    });
  };
  const perform = async (action: RecoveryAction, ids: string[]): Promise<RecoveryResult[]> => {
    setWrites(action + ':' + ids.join(','));
    if (action !== 'cancel') {
      setWithdrawn(previous => [...previous, ...mixed.filter(result => result.status === 'refused' && ids.includes(result.decisionId))
        .map(result => result.decisionId)]);
    }
    return action === 'cancel' ? ids.map(decisionId => ({ decisionId, status: 'applied' })) :
      mixed.filter(result => ids.includes(result.decisionId));
  };
  const rows = [...items, passive];
  return <div class="live" data-bulk-recovery-preview data-write={writes()}>
    <div class="live-bar"><LiveStallCount count={rows.length} /></div>
    <section class="live-side" aria-label="In work" hidden={!!selected()}>
      <h2 class="live-h">In work <span class="mono">{rows.length}</span></h2>
      <StallRecovery items={passiveMode() ? [] : items.filter(row => !withdrawn().includes(row.decisionId))} apply={perform} />
      <ul class="live-list">
        <For each={rows}>{(row, index) => <LiveRow kind="task" code={row.taskCode} title={row.title} state="waiting"
          onOpen={() => open(row.taskCode)} returnKey={'/tasks/' + row.taskCode}
          facts={<WorkFacts before={<LiveStallReason reason={index() === 3 ? 'HAL0 is handling this stall' : 'Work blocked'} tone="danger" />}
            time={<LiveStallAge since={NOW - (4 - index()) * 600_000} />} />} />}
        </For>
      </ul>
    </section>
    <Show when={selected()} keyed>{code => <section class="recovery-preview-detail">
      <h2 tabindex={-1}>{rows.find(row => row.taskCode === code)?.title}</h2>
      <p class="recovery-detail">{code}</p>
      <Button label="Return to Live" icon="arrow-left" onClick={back} />
    </section>}</Show>
  </div>;
}
