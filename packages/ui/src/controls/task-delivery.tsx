import type { TaskOutcomeFacts } from '../../../../contracts/generated/ops.ts';
import { onSettled } from 'solid-js';
import { Button, ProblemRow } from './primitives.tsx';

export function StopWorkCard(props: {
  title: string;
  count: number;
  pending?: boolean;
  onKeep: () => void;
  onStop: () => void;
}) {
  let card: HTMLDivElement | undefined;
  onSettled(() => { card?.querySelector<HTMLElement>('[data-return-key=keep-running]')?.focus({ preventScroll: true }); });
  const scope = () => props.count === 1 ? '1 run' : `${props.count} runs`;
  return (
    <div ref={card} class="task-stop-card" onKeyDown={event => {
      if (event.key === 'Escape' && !props.pending) {
        event.preventDefault();
        event.stopPropagation();
        props.onKeep();
      }
    }}>
      <ProblemRow severity="warning"
        title={`Stop work on “${props.title}”?`}
        facts={`Fleet will cancel this task and ask ${scope()} to stop. The task cannot resume. Published changes stay in place.`}
        actions={[]}
        extraAction={<>
          <Button label="Keep running" returnKey="keep-running" onClick={props.onKeep} disabledReason={props.pending ? 'Stopping work' : undefined} />
          <Button label="Stop and cancel" kind="danger" busy={props.pending} onClick={props.onStop} />
        </>} />
    </div>
  );
}

export function taskOutcomeLabel(facts: TaskOutcomeFacts | undefined, paused: boolean) {
  if (paused && !facts?.activeRuns) return 'Paused';
  if (paused && facts?.activeRuns) {
    return `Paused; ${facts.activeRuns} ${facts.activeRuns === 1 ? 'run still working' : 'runs still working'}`;
  }
  switch (facts?.state) {
    case 'moving': return 'Moving';
    case 'waiting_for_you': return paused ? 'Paused' : 'Waiting for you';
    case 'delivered': return facts.proof === 'proven' ? 'Delivered' : 'Delivered · unproven';
    case 'lost': return 'Lost';
  }
}
