import { createSignal, onSettled, Show } from 'solid-js';
import { QuestionCard } from '../../../../../src/index.ts';
import { NOW } from '../../../../clock.ts';
import { approval } from './fixture.ts';

export default function Scene(props: { path: string }) {
  const initial = props.path.endsWith('-answered') ? 'approve'
    : props.path.endsWith('-declined') ? 'decline'
    : props.path.endsWith('-rework') ? 'Rework requested'
    : undefined;
  const [answered, setAnswered] = createSignal(initial ? { answer: initial, at: NOW } : undefined);
  let heading: HTMLHeadingElement | undefined;

  function record(answer: string) {
    setAnswered({ answer, at: NOW });
    onSettled(() => heading?.focus({ preventScroll: true }));
  }

  return (
    <section aria-label="Owner approval draft" style={{ margin: '0 auto', 'inline-size': 'min(100%, 44rem)', padding: 'var(--space-5)' }}>
      <p class="muted">Conversation · Standalone draft</p>
      <h1 ref={heading} tabindex={-1}>Machine enrollment</h1>
      <p class="muted">Fleet PM · {answered() ? 'Owner decision recorded' : 'Waiting for the Fleet owner'}</p>
      <QuestionCard
        question={`Enroll ${approval.machine} as ${approval.role}?`}
        context={
          <div>
            <p><strong>{approval.scope}</strong></p>
            <p>Manage scoped tasks, message task sessions, answer technical questions and accept eligible results.</p>
            <p>Owner-only operations, human-only answers and design decisions stay with people.</p>
            <p>Fleet enrolls and renews access in Cloudflare for one year. Revocation blocks Fleet access in one step. Cloudflare cleanup follows.</p>
          </div>
        }
        choices={approval.choices}
        answered={answered()}
        onAnswer={record}
        onTypedAnswer={() => record('Rework requested')}
      />
      <Show when={answered()?.answer === 'approve'}><p role="status">Owner approval recorded in the draft. Cloudflare enrollment pending.</p></Show>
      <Show when={answered()?.answer === 'decline'}><p role="status">Enrollment declined in the draft.</p></Show>
      <Show when={answered()?.answer === 'Rework requested'}><p role="status">Rework requested. Enrollment needs a new owner decision.</p></Show>
    </section>
  );
}
