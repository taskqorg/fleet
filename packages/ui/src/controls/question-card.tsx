import type { ProductChoiceCard } from '../../../../contracts/generated/ops.ts';
import type { JSX } from '@solidjs/web';
// Question card: the card form of a decision (controls/decision-block.md#card, OR-53, board master `Question card`).
import { createEffect, createSignal, For, Show } from 'solid-js';
import { createDraft } from '../drafts.ts';
import { isSubmitEnter } from '../keys.ts';
import { Button } from './primitives.tsx';
import { Disclosure } from './tables.tsx';
import { utcClock, exact, zonedClock, zonedTime } from '../format.ts';
import { EntityCode, linkCodes, QuestionImages } from './overlays.tsx';
import { QuestionDesignComparison } from './question-design-comparison.tsx';
import { answerReceiptText, reworkAnswer, type AnswerReceipt, type QuestionChoice } from '../answer.ts';

/**
 * Open: the question, its choices as buttons in the asker's order (the asker's default is primary), then a one-line
 * answer that sends on Enter. Failed: the recovery question in the danger tone (Retry, Open), with no typed answer.
 * Answered: the recorded decision, authorship, delivery and full remark disclosure.
 */
export function QuestionCard(p: {
  code?: string | null; questionId?: string | null; artifactIds?: unknown; showImages?: boolean;
  question: string; context?: JSX.Element; feedback?: JSX.Element; choiceCard?: ProductChoiceCard; choices: QuestionChoice[]; tone?: 'attention' | 'danger';
  /** The chosen label while its answer is on the way: that button is busy, the others wait. */
  answering?: string;
  answered?: { answer: string; at: number; by?: string } & AnswerReceipt;
  receiptTimeZone?: string;
  detailTitle?: string;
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
  initialDraft?: string;
}) {
  const [answer, setAnswer, clearAnswer] = createDraft(() => p.draftKey, p.initialDraft);
  const [secret, setSecret] = createSignal('');
  const [fromField, setFromField] = createSignal(false);
  let card: HTMLDivElement | undefined;
  let receiptElement: HTMLDivElement | undefined;
  let submittedFromCard = false;
  const rememberFocus = () => { submittedFromCard = !!card?.contains(document.activeElement); };
  const decision = () => p.choiceCard?.decision ?? p.question;
  const standaloneComparison = () => {
    const card = p.choiceCard;
    const offers = card?.unsealed ? card.options.filter(option => option.value !== reworkAnswer()) : [];
    return offers.length === 1 && offers[0]?.comparison ? offers[0] : undefined;
  };
  const selectedComparison = () => {
    const option = p.choiceCard?.options.find(option => option.value === p.answered?.answer);
    return option?.comparison ? option : undefined;
  };
  const questionArtifactIds = () => Array.isArray(p.artifactIds)
    ? p.artifactIds.filter((id): id is string => typeof id === 'string') : [];
  const answeredPictures = () => [...questionArtifactIds(), ...(selectedComparison()?.imageArtifactIds ?? [])];
  const answeredArtifacts = () => [...new Set([...answeredPictures(), ...(selectedComparison()?.draftArtifactIds ?? [])])];
  const buttons = (): QuestionChoice[] => {
    const card = p.choiceCard;
    if (!card) return p.choices;
    const primary = standaloneComparison()?.value ?? card.recommendation?.option;
    return [
      ...card.options.map(option => ({ label: option.label, value: option.value,
        primary: option.value === primary })),
      ...p.choices.filter(choice => !card.options.some(option => option.value === (choice.value ?? choice.label))).map(choice => ({ ...choice, primary: false })),
    ];
  };
  const danger = () => p.tone === 'danger';
  const reworkValue = () => p.onTypedAnswer ? reworkAnswer() : undefined;
  const noteEntered = () => !!reworkValue() && !!answer().trim();
  const hasReworkNote = (value: string) => value === reworkValue() && noteEntered();
  // Design cards already carry the recipient's localized rework label from productChoiceForWeb.
  const withNoteLabel = (label: string) => p.reworkWithNoteLabel ?? (label === 'Запросить доработку'
    ? 'Запросить доработку с комментарием' : 'Request changes with note');
  createEffect(() => p.answered, receipt => {
    if (receipt && (!noteEntered() || receipt.reworkNote === answer())) clearAnswer();
  });
  createEffect(() => p.answered, receipt => {
    if (receipt && submittedFromCard) queueMicrotask(() => {
      if (document.activeElement === document.body) receiptElement?.focus({ preventScroll: true });
      submittedFromCard = false;
    });
  });
  const send = (s: string, typed = false) => {
    if (!s.trim() || p.answering) return;
    rememberFocus();
    setFromField(typed);
    p.onAnswer?.(s);
  };
  const sendTyped = () => {
    const note = answer();
    if (!note.trim() || p.answering) return;
    rememberFocus();
    if (p.onTypedAnswer) p.onTypedAnswer(note);
    else send(note, true);
  };
  const addKey = () => { const v = secret().trim(); if (v && !p.answering) p.onSecret?.(v); };
  const ref = () => (p.code || p.questionId)
    ? <div class="qcard-head"><EntityCode kind="question" code={p.code} id={p.questionId} form="code" /></div>
    : null;
  return (
    <Show
      when={p.answered}
      fallback={
        <div ref={card} class={['qcard', { danger: danger() }]} data-ui="question-card" data-structured-choice={!!p.choiceCard || buttons().some(c => (c.value ?? c.label) === reworkValue()) || undefined} role="group" aria-label={decision()} data-question-images={p.showImages || p.choiceCard ? p.questionId ?? '' : undefined} onClick={e => e.stopPropagation()}>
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
                  <For each={standaloneComparison() ? card().options.filter(option => option.value !== reworkAnswer()) : card().options} keyed={option => option.value}>
                    {option => (
                      <li>
                        <strong>{linkCodes(option().label, 0)}</strong>
                        <span>{linkCodes(option().effect, 0)}</span>
                        <Show when={card().recommendation?.option === option().value && card().recommendation?.reason}>
                          <span>{linkCodes(card().recommendation!.reason, 0)}</span>
                        </Show>
                        <Show when={option().comparison}>{comparison =>
                          <QuestionDesignComparison comparison={comparison()} />
                        }</Show>
                        <Show when={!option().comparison && option().imageArtifactIds?.length}>
                          <QuestionImages text="" questionId={p.questionId} artifactIds={option().imageArtifactIds} compact />
                        </Show>
                        <Show when={option().comparison && option().imageArtifactIds?.length}>
                          <Disclosure summary="Pictures of this option">
                            <QuestionImages text="" questionId={p.questionId} artifactIds={option().imageArtifactIds} compact />
                          </Disclosure>
                        </Show>
                        <For each={option().draftArtifactIds?.filter(id => !option().imageArtifactIds?.includes(id) &&
                          id !== option().comparison?.behavior?.artifactId && id !== option().comparison?.handoffArtifactId)}>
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
          <Show when={!p.readOnly && buttons().length > 0}><div class="qcard-choices qcard-options" data-comparison-options={standaloneComparison() ? true : undefined}>
            <For each={buttons()} keyed={c => c.value ?? c.label}>
              {c => (
                <Button
                  label={hasReworkNote(c().value ?? c().label) ? withNoteLabel(c().label) : c().label}
                  kind={c().primary ? (danger() ? 'danger' : 'primary') : danger() ? 'default' : 'attention'}
                  busyLabel="Sending…"
                  busy={!fromField() && p.answering === (c().value ?? c().label)}
                  disabledReason={p.blockedAnswers?.includes(c().value ?? c().label) ? 'This choice is unavailable'
                    : p.answering && (fromField() || p.answering !== (c().value ?? c().label)) ? 'Sending the answer'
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
              <Button label="Add key" icon="shield" kind="primary" busy={p.answering === 'key added'} disabledReason={p.answering ? 'Sending the answer' : secret().trim() ? undefined : 'Paste the key first'} onClick={addKey} />
            </div>
          </Show>
          <Show when={!p.readOnly && !danger() && !p.onSecret && p.allowTyped !== false}>
            <Show when={!p.onTypedAnswer} fallback={
              <input
                class="qcard-answer"
                value={answer()}
                placeholder={p.answerPrompt ?? "Request rework…"}
                aria-label={p.answerPrompt ?? `Request rework: ${decision()}`}
                disabled={!!p.answering}
                onInput={e => setAnswer(e.currentTarget.value)}
                onKeyDown={e => { if (isSubmitEnter(e)) { e.preventDefault(); sendTyped(); } }}
              />
            }>
              <QuestionAnswerField value={answer()} onInput={setAnswer} onSubmit={sendTyped}
                name={p.answerPrompt ?? `Answer: ${decision()}`} placeholder={p.answerPrompt}
                pending={!!p.answering}
                sending={!!p.answering && (fromField() || buttons().length === 0)} />
            </Show>
          </Show>
          <span class="qcard-announcement" role="status">{p.answering ? 'Sending…' : ''}</span>
          {p.feedback}
        </div>
      }
    >
      {a => <div class="qcard answered" data-ui="question-card">
        {ref()}
        <div ref={receiptElement} tabindex={-1}>
          <Show when={a().answerReceipt} fallback={<span role="status"><strong>Answered</strong> · {buttons().find(choice => choice.value === a().answer)?.label ?? a().answer}
            <Show when={a().answerDelivery !== undefined || a().reworkNote !== undefined}>{answerReceiptText(a())}</Show>
            <Show when={a().by}> · {a().by}</Show><Show when={Number.isFinite(a().at)}> · <time class="when" datetime={new Date(a().at).toISOString()} data-tip={exact(a().at)}>{utcClock(a().at)}</time></Show>
          </span>}>
            <QuestionReceipt answer={a()} decision={buttons().find(choice => choice.value === a().answer)?.label ?? a().answer} timeZone={p.receiptTimeZone} />
          </Show>
        </div>
        <Show when={p.evidenceAfterAnswer}>
          <Show when={!a().answerReceipt || decision() !== p.detailTitle}><p class="qcard-q">{linkCodes(decision(), 0)}</p></Show>
          <Show when={selectedComparison()?.comparison}>{comparison =>
            <QuestionDesignComparison comparison={comparison()} />
          }</Show>
          <QuestionImages text={p.question} questionId={p.questionId} artifactIds={answeredPictures()} />
          <For each={answeredArtifacts()}>
            {id => <EntityCode kind="result" id={id} form="full" />}
          </For>
        </Show>
      </div>}
    </Show>
  );
}


/** The multiline answer field used in the card and full decision block. */
export function QuestionAnswerField(p: {
  value: string; name: string; placeholder?: string; pending: boolean; sending: boolean;
  onInput: (value: string) => void; onSubmit: () => void;
}) {
  return <form class="qcard-compose" onSubmit={event => { event.preventDefault(); if (!p.pending) p.onSubmit(); }}>
    <textarea class="qcard-answer" rows={1} value={p.value} aria-label={p.name}
      placeholder={p.placeholder ?? "Write a reply…"} disabled={p.pending}
      onInput={event => p.onInput(event.currentTarget.value)}
      onKeyDown={event => {
        if (!event.shiftKey && isSubmitEnter(event)) {
          event.preventDefault();
          event.currentTarget.form?.requestSubmit();
        }
      }}
    />
    <Button type="submit" label="Answer" busyLabel="Sending…" kind="primary" busy={p.sending}
      disabledReason={p.pending ? 'Sending the answer' : p.value.trim() ? undefined : 'Write an answer first'} />
  </form>;
}


const receiptCopy = {
  en: {
    rework: 'Request changes', recorded: 'Recorded', unknownActor: 'Author unknown', behalf: 'on behalf of',
    agentUnknown: 'agent unconfirmed', unknownChannel: 'channel unknown', recordedOnly: 'No handoff required',
    pending: 'Awaiting delivery', undelivered: 'Not delivered', noRecipient: 'No receiving conversation', delivered: 'Delivered', read: 'Read by asking session', unknown: 'Delivery unconfirmed',
    failed: 'PilotQ · card update failed', note: 'Remark', shortened: 'shortened', noNote: 'No remark',
    expand: 'Full remark', collapse: 'Collapse remark',
  },
  ru: {
    rework: 'Запросить изменения', recorded: 'Записано', unknownActor: 'Автор неизвестен', behalf: 'поручитель',
    agentUnknown: 'агент не подтверждён', unknownChannel: 'канал неизвестен', recordedOnly: 'Передача не требуется',
    pending: 'Ожидает доставки', undelivered: 'Не доставлено', noRecipient: 'Нет разговора для доставки', delivered: 'Доставлено', read: 'Прочитано в разговоре', unknown: 'Доставка не подтверждена',
    failed: 'PilotQ · карточка не обновилась', note: 'Замечание', shortened: 'сокращено', noNote: 'Без замечания',
    expand: 'Полный текст замечания', collapse: 'Свернуть замечание',
  },
};

export function QuestionReceipt(p: {
  answer: { answer: string; at: number; by?: string } & AnswerReceipt;
  decision?: string;
  timeZone?: string;
}) {
  const receipt = () => p.answer.answerReceipt;
  const locale = () => (receipt()?.locale ?? globalThis.navigator?.language)?.startsWith('ru') ? 'ru' : 'en';
  const copy = () => receiptCopy[locale()];
  const clockZone = () => p.timeZone || 'UTC';
  const decision = () => p.answer.answer === 'Request changes' && (p.decision === undefined || p.decision === 'Request changes')
    ? copy().rework : p.decision ?? p.answer.answer;
  const delivery = () => {
    switch (receipt()?.deliveryState) {
      case 'pending': return copy().pending;
      case 'undelivered': return copy().undelivered;
      case 'delivered': return copy().delivered;
      case 'read': return copy().read;
      case 'recorded': return copy().recordedOnly;
      default: return copy().unknown;
    }
  };
  const time = (at: number) => {
    const formatLocale = locale() === 'ru' ? 'ru-RU' : 'en-GB';
    return <time datetime={new Date(at).toISOString()} data-tip={zonedTime(at, clockZone(), formatLocale)}>{zonedClock(at, clockZone(), formatLocale)}</time>;
  };
  const channel = () => {
    switch (receipt()?.channel) {
      case 'hub': return 'Hub';
      case 'telegram': return 'Telegram';
      case 'web': return 'Web';
      case 'agent': return 'Fleet';
      default: return copy().unknownChannel;
    }
  };
  const note = () => p.answer.reworkNote ?? receipt()?.reworkNote;
  const [expandedNote, setExpandedNote] = createSignal<string>();
  const expanded = () => !!note() && expandedNote() === note();
  const preview = () => Array.from(note() ?? '');
  const clipped = () => preview().length > 300;
  return <div class="receipt-content">
    <div class="receipt-facts" role="status">
      <strong>{decision()}</strong>
      <span>{copy().recorded}<Show when={Number.isFinite(p.answer.at)}> {time(p.answer.at)}</Show></span>
    </div>
    <div class="receipt-actor">
      {p.answer.by || copy().unknownActor}
      <Show when={receipt()?.onBehalfOf}>{person => <> · {copy().behalf} {person()}</>}</Show>
      {' · '}{channel()}
      <Show when={receipt()?.agentParticipationUnknown}> · {copy().agentUnknown}</Show>
    </div>
    <div class="receipt-facts" role="status">
      <span class={['delivered', 'read'].includes(receipt()?.deliveryState ?? '') ? 'receipt-delivery' : undefined}>
        {delivery()}<Show when={receipt()?.recipient}>{name => <> · {name()}</>}</Show>
        <Show when={receipt()?.waitReason}>{reason => <> · {reason() === "no task worker or PM session" ? copy().noRecipient : reason()}</>}</Show>
        <Show when={receipt()?.deliveredAt}>{at => <> · {time(Date.parse(at()))}</>}</Show>
      </span>
      <Show when={receipt()?.channelUpdateFailed}><span class="receipt-channel">{copy().failed}</span></Show>
    </div>
    <Show keyed when={note()} fallback={<span class="receipt-note-label">{copy().noNote}</span>}>{full =>
      <section class="receipt-note" aria-label={copy().note}>
        <div class="receipt-note-label">{copy().note}<Show when={clipped() && !expanded()}> · {copy().shortened}</Show></div>
        <Show when={clipped()}>
          <Disclosure cls="receipt-full" open={expanded()} summary={expanded() ? copy().collapse : copy().expand}
            onToggle={open => setExpandedNote(open ? full : undefined)}>
            <p>{full}</p>
          </Disclosure>
        </Show>
        <Show when={!expanded()}><p>{preview().slice(0, 300).join('')}{clipped() ? '…' : ''}</p></Show>
      </section>
    }</Show>
  </div>;
}
