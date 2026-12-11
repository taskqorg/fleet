import { createSignal, Show } from 'solid-js';
import { AnswerNote, DecisionBlock, ErrorBanner, OpenQuestion, QuestionCard, useAnswer } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { answeredAt, prompt, refusal, sampleAnswer } from './fixture.ts';

export default function Scene(p: SceneProps) {
  const route = p.detail ?? '';
  const [answering, setAnswering] = createSignal(route.endsWith('-sending') ? sampleAnswer : '');
  const [error, setError] = createSignal(route.endsWith('-error'));
  const receipt = (answer: string) => ({ answer, at: Date.parse(answeredAt), by: 'Alex' });
  const [answered, setAnswered] = createSignal(route.endsWith('-answered') ? receipt(sampleAnswer) : undefined);
  const send = (answer: string) => {
    if (answering()) return;
    setError(false);
    setAnswering(answer);
    setTimeout(() => { setAnswered(receipt(answer)); setAnswering(''); }, 400);
  };
  return <Show when={route.endsWith('-interactive')} fallback={<section style={{ padding: 'var(--space-4)', 'max-inline-size': '44rem' }}>
    <QuestionCard code="Q-TST-42" question={prompt} choices={[]} onAnswer={send}
      answering={answering()} answered={answered()} initialDraft={answering() || (route.endsWith('-error') ? sampleAnswer : '')}
      feedback={error() && <ErrorBanner text={refusal} onRetry={() => send(sampleAnswer)} />} />
  </section>}><Interactive /></Show>;
}

function Interactive() {
  const surface = () => new URLSearchParams(location.search).get('surface') ?? 'questions';
  const task = () => surface() === 'task';
  const options = new URLSearchParams(location.search).has('options') ? ['Ready', 'Needs context'] : [];
  const q = { id: 'preview-question', code: 'Q-TST-42', text: prompt, options, answerEligibility: 'eligible' };
  const receipt = (answer: string) => ({ answer, answeredAt, answeredBy: 'alex@example.invalid' });
  const calls: string[] = [];
  let release: ((success: boolean) => void) | undefined;
  const answers = useAnswer({
    online: () => true,
    answer: async (_id, answer) => {
      calls.push(answer);
      return new Promise<ReturnType<typeof receipt>>((resolve, reject) => {
        release = success => success ? resolve(receipt(answer)) : reject(new Error(refusal));
      });
    },
    addKey: async () => undefined,
  });
  Object.assign(window, { answerPreview: { calls, settle: (ok: boolean) => release?.(ok) } });
  const result = () => answers.answered(q.id);
  return <section style={{ padding: 'var(--space-4)', 'max-inline-size': '44rem' }}>
    <Show when={task()} fallback={<OpenQuestion q={q} answers={answers} evidenceAfterAnswer={surface() === 'questions'} />}>
      <DecisionBlock question={prompt} askedBy="Review coordinator" addressedTo="you" now={Date.parse(answeredAt)}
        since={Date.parse(answeredAt)} options={options.map(label => ({ label }))}
        answering={answers.answering(q.id)}
        answered={result() && { ...result()!, by: 'Alex', delivered: true }}
        feedback={<AnswerNote answers={answers} id={q.id} />}
        onAnswer={answer => answers.send(q, answer)} />
    </Show>
  </section>;
}
