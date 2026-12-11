import type { ProductChoiceCard } from '../../../../contracts/generated/ops.ts';
import type { JSX } from '@solidjs/web';
// Question card: the card form of a decision (controls/decision-block.md#card, OR-53, board master `Question card`).
import { createEffect, createSignal, For, Show } from 'solid-js';
import { createDraft } from '../drafts.ts';
import { isSubmitEnter } from '../keys.ts';
import { Button, Ago } from './primitives.tsx';
import { EntityCode, linkCodes, QuestionImages } from './overlays.tsx';
import { answerReceiptText, type AnswerReceipt, type QuestionChoice } from '../answer.ts';

/**
 * Open: the question, its choices as buttons in the asker's order (the asker's default is primary), then a one-line
 * answer that sends on Enter. Failed: the recovery question in the danger tone (Retry, Open), with no typed answer.
 * Answered: one muted line; the card's owner then shows the next open question in its place.
 */
export function QuestionCard(p: {
  code?: string | null; questionId?: string | null; artifactIds?: unknown; showImages?: boolean;
  question: string; context?: JSX.Element; choiceCard?: ProductChoiceCard; choices: QuestionChoice[]; tone?: 'attention' | 'danger';
  /** The chosen label while its answer is on the way: that button is busy, the others wait. */
  answering?: string;
  answered?: { answer: string; at: number; by?: string } & AnswerReceipt;
  readOnly?: boolean;
  allowTyped?: boolean;
  blockedAnswers?: readonly string[];
  evidenceAfterAnswer?: boolean;
  onAnswer?: (answer: string) => void;
  answerPrompt?: string;
  reworkWithNoteLabel?: string;
  onTypedAnswer?: (answer: string) => void;
  /** A key request: the one-line field takes the key (write-only) and Add key sends it here, never to onAnswer. */
  onSecret?: (value: string) => void;
  /** Where the typed answer is kept (drafts.ts), e.g. `question:<id>`: a remount or reload keeps it. A key is never kept. */
  draftKey?: string;
}) {
  const [answer, setAnswer, clearAnswer] = createDraft(() => p.draftKey);
  const [secret, setSecret] = createSignal('');
  const decision = () => p.choiceCard?.decision ?? p.question;
  const buttons = (): QuestionChoice[] => {
    const card = p.choiceCard;
    if (!card) return p.choices;
    return [
      ...card.options.map(option => ({ label: option.label, value: option.value, primary: option.value === card.recommendation?.option })),
      ...p.choices.filter(choice => !card.options.some(option => option.value === (choice.value ?? choice.label))).map(choice => ({ ...choice, primary: false })),
    ];
  };
  const danger = () => p.tone === 'danger';
  const reworkValue = () => p.onTypedAnswer ? 'Request changes' : undefined;
  const noteEntered = () => !!reworkValue() && !!answer().trim();
  const hasReworkNote = (value: string) => value === reworkValue() && noteEntered();
  // Design cards already carry the recipient's localized rework label from productChoiceForWeb.
  const withNoteLabel = (label: string) => p.reworkWithNoteLabel ?? (label === 'Запросить доработку'
    ? 'Запросить доработку с комментарием' : 'Request changes with note');
  createEffect(() => p.answered, receipt => {
    if (receipt && (!noteEntered() || receipt.reworkNote === answer())) clearAnswer();
  });
  const send = (s: string) => { if (s.trim() && !p.answering) p.onAnswer?.(s); };
  const sendTyped = () => {
    const note = answer();
    if (note.trim() && !p.answering) (p.onTypedAnswer ?? send)(note);
  };
  const addKey = () => { const v = secret().trim(); if (v && !p.answering) p.onSecret?.(v); };
  const ref = () => (p.code || p.questionId)
    ? <div class="qcard-head"><EntityCode kind="question" code={p.code} id={p.questionId} form="code" /></div>
    : null;
  return (
    <Show
      when={p.answered}
      keyed
      fallback={
        <div class={['qcard', { danger: danger() }]} data-ui="question-card" data-structured-choice={!!p.choiceCard || buttons().some(c => (c.value ?? c.label) === reworkValue()) || undefined} role="group" aria-label={decision()} data-question-images={p.showImages || p.choiceCard ? p.questionId ?? '' : undefined} onClick={e => e.stopPropagation()}>
          {ref()}
          {/* Codes, Fleet links and UUIDs in the text are entity references (OR-38, OR-44), never raw ids or URLs. */}
          <p class="qcard-q">{linkCodes(decision(), 0)}</p>
          <Show when={p.showImages && !p.choiceCard}><QuestionImages text={p.question} questionId={p.questionId} artifactIds={p.artifactIds} /></Show>
          {p.context}
          <Show when={p.choiceCard}>
            {card => (
              <div class="qcard-decision">
                <Show when={card().unsealed}><p>Pictures taken by the designer</p></Show>
                <Show when={card().samePicturesAs} keyed>{code =>
                  <p>Same pictures as <EntityCode kind="question" code={code} form="code" /> (changes requested)</p>
                }</Show>
                <ul class="qcard-effects">
                  <For each={card().options} keyed={option => option.value}>
                    {option => (
                      <li>
                        <strong>{linkCodes(option().label, 0)}</strong>
                        <span>{linkCodes(option().effect, 0)}</span>
                        <Show when={card().recommendation?.option === option().value && card().recommendation?.reason}>
                          <span>{linkCodes(card().recommendation!.reason, 0)}</span>
                        </Show>
                        <Show when={option().imageArtifactIds?.length}>
                          <QuestionImages text="" questionId={p.questionId} artifactIds={option().imageArtifactIds} compact />
                        </Show>
                        <For each={option().draftArtifactIds?.filter(id => !option().imageArtifactIds?.includes(id))}>
                          {id => <EntityCode kind="result" id={id} form="full" />}
                        </For>
                      </li>
                    )}
                  </For>
                </ul>
                <p>{linkCodes(card().onSilence, 0)}</p>
              </div>
            )}
          </Show>
          <Show when={!p.readOnly}><div class="qcard-choices">
            <For each={buttons()} keyed={c => c.value ?? c.label}>
              {c => (
                <Button
                  label={hasReworkNote(c().value ?? c().label) ? withNoteLabel(c().label) : c().label}
                  kind={c().primary ? (danger() ? 'danger' : 'primary') : danger() ? 'default' : 'attention'}
                  busy={p.answering === (c().value ?? c().label)}
                  disabledReason={p.blockedAnswers?.includes(c().value ?? c().label) ? 'This choice is unavailable'
                    : p.answering && p.answering !== (c().value ?? c().label) ? 'Sending the answer'
                      : noteEntered() && !hasReworkNote(c().value ?? c().label) ? 'Clear the note to choose another option' : undefined}
                  onClick={() => {
                    const value = c().value ?? c().label;
                    if (hasReworkNote(value)) sendTyped();
                    else send(value);
                  }}
                />
              )}
            </For>
          </div></Show>
          <Show when={!p.readOnly && p.onSecret}>
            <div class="qcard-choices">
              <input
                class="qcard-answer"
                type="password"
                autocomplete="off"
                spellcheck={false}
                value={secret()}
                placeholder="Paste key…"
                aria-label={`Key: ${p.question}`}
                disabled={!!p.answering}
                onInput={e => setSecret(e.currentTarget.value)}
                onKeyDown={e => { if (isSubmitEnter(e)) { e.preventDefault(); addKey(); } }}
              />
              <Button label="Add key" icon="shield" kind="primary" busy={p.answering === 'key added'} disabledReason={secret().trim() ? undefined : 'Paste the key first'} onClick={addKey} />
            </div>
          </Show>
          <Show when={!p.readOnly && !danger() && !p.onSecret && p.allowTyped !== false}>
            <input
              class="qcard-answer"
              value={answer()}
              placeholder={p.answerPrompt ?? (p.onTypedAnswer ? "Request rework…" : "Answer…")}
              aria-label={p.answerPrompt ?? `${p.onTypedAnswer ? "Request rework" : "Answer"}: ${decision()}`}
              disabled={!!p.answering}
              onInput={e => setAnswer(e.currentTarget.value)}
              onKeyDown={e => { if (isSubmitEnter(e)) { e.preventDefault(); sendTyped(); } }}
            />
          </Show>
        </div>
      }
    >
      {a => <div class="qcard answered" data-ui="question-card">
        {ref()}
        <span role="status">Answered · {buttons().find(choice => choice.value === a.answer)?.label ?? a.answer}
          <Show when={a.answerDelivery !== undefined || a.reworkNote !== undefined}>{answerReceiptText(a)}</Show>
          <Show when={a.by}> · {a.by}</Show><Show when={Number.isFinite(a.at)}> · <Ago t={a.at} /></Show>
        </span>
        <Show when={p.evidenceAfterAnswer}>
          <p class="qcard-q">{linkCodes(decision(), 0)}</p>
          <QuestionImages text={p.question} questionId={p.questionId} artifactIds={p.artifactIds} />
          <For each={Array.isArray(p.artifactIds) ? [...new Set(p.artifactIds.filter((id): id is string => typeof id === 'string'))] : []}>
            {id => <EntityCode kind="result" id={id} form="full" />}
          </For>
        </Show>
      </div>}
    </Show>
  );
}
