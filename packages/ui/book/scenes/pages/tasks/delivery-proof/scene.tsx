import { createSignal, For, Show } from 'solid-js';
import { Button, DetailSection, KvRow, StateBadge, StopWorkCard, taskOutcomeLabel } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { taskCases } from './fixture.ts';

export default function DeliveryProofScene(props: SceneProps) {
  const [confirm, setConfirm] = createSignal(false);
  const [stopped, setStopped] = createSignal(false);
  const selected = () => props.detail === 'late-delivery' ? taskCases[5] : props.detail === 'paused-stop' ? taskCases[0] : null;
  return <article class="detail stack" aria-label="Task delivery and proof">
    <Show when={selected()} fallback={
      <DetailSection title="Tasks">
        <For each={taskCases}>{item => {
          const [state, title, outcome, delivery, proof, proofReason, activeRuns] = item;
          return <KvRow label={title} value={
            <StateBadge family="task" state={outcome === 'delivered' ? 'completed' : state} label={taskOutcomeLabel(
              {state: outcome, delivery, proof, proofReason, activeRuns}, state === 'paused',
            )} />
          } />;
        }}</For>
      </DetailSection>
    } keyed>{item =>
      <>
        <h2 class="detail-title">{item[1]}</h2>
        <Show when={item[0] === 'paused'} fallback={
          <DetailSection title="Delivery and proof">
            <KvRow label="Delivery" value="Installed" />
            <KvRow label="Proof" value="Cannot be proven" />
            <p class="muted">{item[5]}</p>
            <KvRow label="Delivered, late error" value="Cleanup helper stopped responding" />
          </DetailSection>
        }>
          <StateBadge family="task" state={stopped() ? 'cancelled' : 'paused'}
            label={stopped() ? undefined : taskOutcomeLabel({
              state: item[2], delivery: item[3], proof: item[4], proofReason: item[5], activeRuns: item[6],
            }, true)} />
          <Show when={!stopped()}>
            <Button label="Stop" icon="circle-slash" kind="danger" onClick={() => setConfirm(true)} />
          </Show>
          <Show when={confirm()}>
            <StopWorkCard title={item[1]} count={item[6]} onKeep={() => setConfirm(false)} onStop={() => { setConfirm(false); setStopped(true); }} />
          </Show>
        </Show>
      </>
    }</Show>
  </article>;
}
