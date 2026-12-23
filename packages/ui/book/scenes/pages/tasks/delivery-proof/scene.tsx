import { StateBadge, TaskDeliveryFacts, taskOutcomeDisplay } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { gap, proven, waiting } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const outcome = () => props.path.endsWith('delivery-proven') ? proven : props.path.endsWith('delivery-waiting') ? waiting : gap;
  const display = () => taskOutcomeDisplay(outcome())!;
  return (
    <article class="detail" aria-label="Task delivery and proof">
      <h2 class="detail-title">Restore the release audit trail</h2>
      <div class="state-line"><StateBadge family="life" state={display().indicator} label={display().label} reason={outcome().reason} /></div>
      <TaskDeliveryFacts outcome={outcome()} />
    </article>
  );
}
