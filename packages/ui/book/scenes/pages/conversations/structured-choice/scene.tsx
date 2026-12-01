import { createSignal } from 'solid-js';
import { EntityCards, EntityCardLayer, QuestionCard } from '../../../../../src/index.ts';
import { choice } from './fixture.ts';
import { NOW } from '../../../../clock.ts';
import { image } from './image.ts';

export default function Scene() {
  const [answered, setAnswered] = createSignal<{ answer: string; at: number }>();
  return (
    <EntityCards value={{
      useCard: () => ({ data: null, error: null }),
      src: () => image,
      live: ref => ({
        read: () => ref.id === 'sample'
          ? { kind: 'result', id: 'sample', code: null, state: 'stored', title: 'sample image', mediaType: 'image/png' }
          : null,
        release: () => {},
      }),
    }}>
      <section style={{ "max-inline-size": "42rem", "margin-inline": "auto", padding: "var(--space-5)" }} aria-label="Conversation">
        <h2>Fleet PM</h2>
        <p class="muted">Waiting for your decision about the weekly project digest.</p>
        <QuestionCard code="Q-TST-17" questionId="sample-question" question={choice.decision} choiceCard={choice}
          choices={[]} answered={answered()}
          onAnswer={value => setAnswered({ answer: choice.options.find(option => option.value === value)?.label ?? value, at: NOW })}
        />
      </section>
      <EntityCardLayer />
    </EntityCards>
  );
}
