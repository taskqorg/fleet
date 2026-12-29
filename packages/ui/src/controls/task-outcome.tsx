import type { TaskOutcomeFacts } from '../../../../contracts/generated/ops.ts';
import { Show } from 'solid-js';
import { states, type Life } from '../states.ts';
import { DetailSection, KvRow } from './primitives.tsx';

export type { TaskOutcomeFacts };

const outcomes: Record<TaskOutcomeFacts['state'], { label: string; indicator: Life }> = {
  moving: { label: 'Moving', indicator: 'working' },
  waiting: { label: 'Waiting', indicator: 'waiting' },
  waiting_for_you: { label: 'Waiting for you', indicator: 'waiting' },
  delivered: { label: 'Delivered', indicator: 'done' },
  lost: { label: 'Lost', indicator: 'failed' },
};

export function taskOutcomeDisplay(facts: TaskOutcomeFacts | undefined) {
  if (!facts) return undefined;
  // A tab older than the server can get a state that it does not know: it says so instead of failing.
  const display = (outcomes as Partial<typeof outcomes>)[facts.state] ?? { label: states.trial.unknown.label, indicator: 'asleep' as const };
  const details = [facts.delivery === 'merged' ? 'Merged · installation pending' : undefined, facts.proofReason]
    .filter((fact): fact is string => !!fact);
  const label = facts.state === 'delivered' && facts.proof !== 'proven' ? facts.proof === 'not_checked' ? 'Delivered · not checked' : 'Delivered · unproven' : display.label;
  return { label, indicator: display.indicator, details };
}

const deliveryLabels = { not_delivered: 'Not delivered', merged: 'Merged', installed: 'Installed' };
const proofLabels = { proven: 'Proven', not_yet_proven: 'Not yet proven', cannot_be_proven: 'Cannot be proven', not_checked: 'Not checked' };

export function TaskDeliveryFacts(props: { outcome: TaskOutcomeFacts }) {
  return (
    <DetailSection title="Delivery and proof">
      <KvRow label="Delivery" value={deliveryLabels[props.outcome.delivery]} />
      <Show when={props.outcome.proof}>{proof => <KvRow label="Proof" value={proofLabels[proof()]} />}</Show>
      <Show when={props.outcome.proofReason}>{reason => <p class="muted">{reason()}</p>}</Show>
    </DetailSection>
  );
}
