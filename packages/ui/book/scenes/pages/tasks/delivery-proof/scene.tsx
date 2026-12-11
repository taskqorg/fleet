import { StateBadge, TaskDeliveryFacts, taskOutcomeDisplay } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { gap, proven } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const outcome = () => props.path.endsWith('delivery-proven') ? proven : gap;
  const display = () => taskOutcomeDisplay(outcome())!;
  return (
    <article class="detail" aria-label="Task delivery and proof">
      <h2 class="detail-title">Restore the release audit trail</h2>
      <StateBadge family="life" state={display().indicator} label={display().label} />
      <TaskDeliveryFacts outcome={outcome()} />
    </article>
  );
}
