import { createSignal, For, Show } from 'solid-js';
import {
  GroupHeader, PulseLine, SessionCard, QuestionCard, StallRecovery,
  type RecoveryAction, type RecoveryResult,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { NOW } from '../../../../clock.ts';
import { items, mixed } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const active = () => !props.path.endsWith('passive');
  const [expanded, setExpanded] = createSignal(true);
  const [answered, setAnswered] = createSignal<Record<string, string>>({});
  const [writes, setWrites] = createSignal('');
  const [withdrawn, setWithdrawn] = createSignal<string[]>([]);
  const perform = async (action: RecoveryAction, ids: string[]): Promise<RecoveryResult[]> => {
    setWrites(action + ':' + ids.join(','));
    if (action !== 'cancel') {
      setWithdrawn(previous => [...previous, ...mixed.filter(result => result.status === 'refused' && ids.includes(result.decisionId))
        .map(result => result.decisionId)]);
    }
    return action === 'cancel' ? ids.map(decisionId => ({ decisionId, status: 'applied' })) :
      mixed.filter(result => ids.includes(result.decisionId));
  };
  return <article class="home detail" data-ui="home" data-bulk-recovery-preview data-write={writes()}>
    <h1>Good evening, Fixture</h1>
    <PulseLine working={2} queued={1} done={5} countHref={() => "#/conversations"} liveHref="#/live" />
    <section class="home-group" aria-label="Waiting for you">
      <GroupHeader label="Waiting for you" tone="attention" icon="inbox" open={expanded()} onToggle={() => setExpanded(value => !value)} count={active() ? 4 : 1} />
      <Show when={expanded()}><StallRecovery items={active() ? items.filter(row => !answered()[row.decisionId] && !withdrawn().includes(row.decisionId)) : []} apply={perform} />
      <div class="home-cards">
        <SessionCard name="Release lead" project="fixture-project" state="waiting" avatar={{ letter: 'R' }}
          now="Asks you to decide."
          question={<QuestionCard question="Which release window should the project use?" code="Q-TST-4"
            choices={['Morning', 'Afternoon'].map(label => ({ label }))} onAnswer={choice => setAnswered(prev => ({ ...prev, unrelated: choice }))}
            answered={answered().unrelated ? { answer: answered().unrelated, at: NOW } : undefined} />}
        />
        <Show when={active()}><For each={items}>{item => (
          <SessionCard name="HAL0" project="fixture-project" state="waiting" avatar={{ letter: 'H' }}
            now="Asks you to decide."
            question={<QuestionCard question={'Choose recovery for ' + item.title + '.'}
              choices={item.actions.map(action => ({ label: action === 'retry' ? 'Retry' : action === 'diagnose' ? 'Diagnose' : action === 'master' ? 'Master investigates' : 'Cancel task' }))}
              onAnswer={choice => setAnswered(prev => ({ ...prev, [item.decisionId]: choice }))}
              answered={answered()[item.decisionId] ? { answer: answered()[item.decisionId], at: NOW } : undefined} />}
          />
        )}</For></Show>
      </div>
    </Show></section>
  </article>;
}
