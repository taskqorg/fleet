// Open question: one open question answered in place, the same way on every screen (controls/decision-block.md#open-question,
// OR-53). `answer.ts:useAnswer` owns the write state; `OpenQuestion` shows a `QuestionCard` and the answer's outcome under it.
import { onSettled, Show } from 'solid-js';
import { AcceptanceEvidence } from './acceptance-evidence.tsx';
import { ErrorBanner } from './primitives.tsx';
import { QuestionCard } from './question-card.tsx';
import { actor } from '../format.ts';
import { Markdown } from './thread.tsx';
import { answerChoices, deliveryAuthorityContent, keyConnection, machineEnrollmentContent, machineEnrollmentOutcome, isOwnerActionQuestion, reworkAnswer, type Answers, type OpenQuestionRow } from '../answer.ts';

/** The outcome of an answer written under a question that is not a card (a full decision block). */
export function AnswerNote(p: { answers: Answers<unknown>; id: string; readOnly?: boolean; retryOnly?: string; blockedAnswers?: readonly string[] }) {
  return <Show when={p.answers.note(p.id)} keyed>{t => <ErrorBanner text={t} onRetry={p.readOnly ? undefined : p.answers.retry(p.id, p.retryOnly, p.blockedAnswers)} />}</Show>;
}

/**
 * One open question as a card: its choices, a typed answer, or for a key request a password field with Add key and
 * decline. `title` replaces the question's text (a list names the asking session first).
 */
export function OpenQuestion(p: { q: OpenQuestionRow; answers: Answers<unknown>; title?: string; showImages?: boolean; evidenceAfterAnswer?: boolean; hideNote?: boolean }) {
  const authority = () => deliveryAuthorityContent(p.q);
  const machine = () => p.q.machineEnrollment ?? machineEnrollmentContent(p.q.options);
  const reworkOnly = () => p.q.answerEligibility === 'rework-only';
  const blocked = () => p.q.answerEligibility !== undefined && p.q.answerEligibility !== 'eligible' && !reworkOnly();
  const blockedAnswers = () => reworkOnly()
    ? p.q.choiceCard?.options.filter(option => option.value !== reworkAnswer(p.q.kind)).map(option => option.value)
    : p.q.blockedAnswers;
  const answered = () => {
    const receipt = p.answers.answered(p.q.id);
    return receipt ? { ...receipt, by: actor(receipt.by) } : p.q.machineAnswer;
  };
  let resolution: HTMLParagraphElement | undefined;
  const text = () => machine()?.title ?? (authority()
    ? (p.title?.split('\n\n', 1)[0] ?? authority()!.title)
    : (p.title ?? p.q.text ?? p.q.question ?? ''));
  return (
    <>
      <QuestionCard
        code={p.q.code}
        questionId={p.q.id}
        artifactIds={p.q.artifactIds}
        showImages={p.showImages}
        readOnly={blocked()}
        blockedAnswers={blockedAnswers()}
        allowTyped={!isOwnerActionQuestion(p.q) && p.q.kind !== 'acceptance' && (!reworkOnly() || !!p.q.choiceCard)}
        evidenceAfterAnswer={p.evidenceAfterAnswer}
        question={text()}
        choiceCard={p.q.choiceCard}
        context={
          <Show when={machine()} fallback={
            <Show when={p.q.kind === 'acceptance'} fallback={<Show when={authority()} keyed>{a => <Markdown text={a.evidence} />}</Show>}>
              <div class="type-sm"><AcceptanceEvidence q={p.q} /></div>
            </Show>
          }>{m => <div class="qcard-decision">
            <p><strong>{m().scope}</strong></p>
            <p>{m().authority}</p>
            <p>Fleet enrolls and renews access in Cloudflare for one year. Revocation blocks Fleet access immediately. Cloudflare cleanup follows.</p>
            <p>{m().reason}</p>
          </div>}</Show>
        }
        choices={answerChoices(p.q).filter(choice => (!machine() || choice.label !== 'Request changes') && (!reworkOnly() || choice.label === reworkAnswer(p.q.kind))).map(choice =>
          p.q.kind === 'acceptance' && choice.label === 'accepted' ? { ...choice, label: 'Accept result', value: 'accepted' }
            : p.q.kind === 'acceptance' && choice.label === 'rejected' ? { ...choice, label: 'Request rework', value: 'rejected' }
              : choice)}
        answering={p.answers.answering(p.q.id)}
        answered={answered()}
        onAnswer={a => void p.answers.send(p.q, a)}
        onTypedAnswer={(p.q.choiceCard || machine()) ? note => void p.answers.send(p.q, 'Request changes', note) : undefined}
        onSecret={keyConnection(p.q.options) ? v => void p.answers.addKey(p.q, v) : undefined}
        draftKey={'question:' + p.q.id}
      />
      <Show when={machine() && answered()}>{a => {
        onSettled(() => {
          if (p.answers.answered(p.q.id) && document.activeElement === document.body) resolution?.focus({ preventScroll: true });
        });
        return <p ref={resolution} role="status" tabindex={-1}>{machineEnrollmentOutcome(a().answer)}</p>;
      }}</Show>
      <Show when={(blocked() || reworkOnly()) && !answered()}>
        <p class="muted">{p.q.answerEligibility === 'unknown' ? 'Answer eligibility is unavailable.'
          : reworkOnly() ? (p.q.kind === 'acceptance' ? 'This result is unavailable for acceptance.' : 'The design evidence is unavailable for selection.')
          : p.q.answerEligibility === 'unavailable' ? 'This offer is no longer available.' : 'This decision is read-only for you.'}</p>
      </Show>
      <Show when={!p.hideNote}><AnswerNote answers={p.answers} id={p.q.id} readOnly={blocked()} retryOnly={reworkOnly() ? reworkAnswer(p.q.kind) : undefined} blockedAnswers={p.q.blockedAnswers} /></Show>
    </>
  );
}
