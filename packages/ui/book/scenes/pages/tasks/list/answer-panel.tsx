import { For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  AcceptanceEvidence, AnswerNote, Button, DecisionBlock, Disclosure, EntityCode, OpenQuestion, QuestionRow,
  deliveryAuthorityContent, questionAnswerPolicy, type QuestionAnswerControls,
} from '../../../../../src/index.ts';
import { answerCases, answerRoute, answerSurfaces, fixtureAnswerRecord, type AnswerCase, type AnswerSurface, type FixtureAnswers } from './answer-fixture.ts';

export function bindFixtureAnswer(p: {
  item: () => AnswerCase; surface: AnswerSurface; model: FixtureAnswers; focus: () => void;
}) {
  const q = () => fixtureAnswerRecord(p.item(), p.surface);
  const id = () => q().id;
  const policy = () => questionAnswerPolicy(q(), p.item().facts);
  const receipt = () => {
    const stored = p.model.answers.answered(id())?.reply;
    if (!stored) return;
    return { answer: stored.answer, at: stored.recordedAt, by: stored.answeredBy, delivered: stored.delivery === 'delivered' || p.model.delivered(id()) };
  };
  const submit = (value: string) => {
    const rule = policy();
    if (rule.mode === 'read-only' || receipt() || p.model.answers.answering(id())) return;
    if (rule.mode !== 'typed' && !rule.choices.some(choice => choice.label === value)) return;
    p.focus();
    void p.model.answers.send(q(), value);
  };
  const controls = (): QuestionAnswerControls => ({
    choices: policy().choices,
    typed: policy().mode === 'typed',
    answering: p.model.answers.answering(id()),
    answered: receipt(),
    onAnswer: submit,
    onSecret: policy().mode === 'key' ? async () => {} : undefined,
    secretDisabledReason: policy().mode === 'key' ? 'Simulation only. Key submission is disabled.' : undefined,
    draftKey: policy().mode === 'typed' ? 'question:' + id() : undefined,
  });
  const decisions = () => {
    const { choices, answered, ...shared } = controls();
    return {
      ...shared,
      options: choices.map((choice, i) => ({ ...choice, kbd: String(i + 1) })),
      answered: answered ? { answer: answered.answer, at: answered.at, by: answered.by!, delivered: answered.delivered! } : undefined,
      showDelivery: true,
    };
  };
  return { q, id, policy, receipt, controls, decisions, submit };
}

export function AnswerRuntime(p: {
  binding: ReturnType<typeof bindFixtureAnswer>; model: FixtureAnswers; recipient: string; focus: () => void;
  recordAt?: (record: () => void, trigger: HTMLElement) => void;
}) {
  const { id, policy, receipt } = p.binding;
  const changeOutcome = (update: () => void) => { p.focus(); update(); };
  return <Show when={policy().mode !== 'read-only' && (p.model.answers.answering(id()) || (receipt() && !receipt()?.delivered))}>
      <div class="pilot-answer-runtime" aria-label="Simulated response controls">
        <Show when={p.model.answers.answering(id())}>
          <p role="status" class="pilot-caption">Waiting for the simulated response.</p>
          <Button label="Mark outcome unknown" kind="quiet" onClick={() => changeOutcome(() => p.model.unknown(id()))} />
          <Button label="Refuse simulated answer" kind="quiet" onClick={() => changeOutcome(() => p.model.refuse(id()))} />
          <Button label="Return recorded receipt" kind="quiet" onClick={event => {
            const record = () => p.model.record(id(), p.recipient);
            if (p.recordAt && event.currentTarget instanceof HTMLElement) p.recordAt(record, event.currentTarget);
            else changeOutcome(record);
          }} />
        </Show>
        <Show when={receipt() && !receipt()?.delivered}>
          <Button label="Confirm simulated delivery" kind="quiet" onClick={() => changeOutcome(() => p.model.deliver(id()))} />
        </Show>
      </div>
    </Show>;
}

export function AnswerPanel(p: {
  item: AnswerCase; surface: AnswerSurface; model: FixtureAnswers; now: number; askedAt: number;
  attachment?: JSX.Element; go: (to: string, opener: string) => void;
}) {
  let anchor!: HTMLDivElement;
  const focused = () => anchor.focus({ preventScroll: true });
  const binding = bindFixtureAnswer({ item: () => p.item, surface: p.surface, model: p.model, focus: focused });
  const { q, id, policy, receipt, controls, decisions } = binding;
  const questionText = () => deliveryAuthorityContent(q())?.title ?? q().text ?? '';
  const Context = () => <>
    <Show when={policy().reason}><p data-answer-reason>{policy().reason}</p></Show>
    <Show when={policy().mode === 'key'}><p class="muted">Use a sample value. Add key is disabled in this simulation.</p></Show>
    {p.attachment}
  </>;
  const fullContext = () => <>
    <Show when={q().kind === 'acceptance'}><AcceptanceEvidence q={q()} /></Show>
    <Context />
  </>;
  const link = (target: string, label: string, current?: boolean) =>
    <a href={'#' + target} class="pilot-link" data-return={'answer-route-' + target}
      aria-current={current ? 'page' : undefined} onClick={event => {
      if (event.button || event.ctrlKey || event.metaKey || event.altKey || event.shiftKey) return;
      event.preventDefault();
      p.go(target, 'answer-route-' + target);
    }}>{label}</a>;
  return <section class="pilot-answer" aria-label={p.item.label} data-answer-case={p.item.id} data-answer-surface={p.surface} data-answer-mode={policy().mode}>
    <div class="pilot-item-head pilot-answer-anchor" ref={anchor} tabindex="-1" data-return="answer-question" aria-label={q().code!}>
      <Show when={p.surface !== 'compact'}><EntityCode kind="question" code={q().code} form="code" /></Show>
      <span class="muted">{p.item.label} · Simulation</span>
    </div>
    <nav class="pilot-answer-links" aria-label="Question surfaces">
      <For each={answerSurfaces}>{item => link(answerRoute(item.id, p.item), item.label, p.surface === item.id)}</For>
    </nav>
    <Show when={p.surface === 'compact'}><p class="pilot-caption" data-answer-recipient>Addressed to {p.item.recipient}</p></Show>
    <div data-answer-form>
      <Show when={p.surface === 'compact'}>
        <OpenQuestion q={q()} answers={p.model.answers} controls={controls()} context={<Context />} />
      </Show>
      <Show when={p.surface === 'task'}>
        <DecisionBlock question={questionText()} askedBy="Fleet" addressedTo={p.item.recipient} since={p.askedAt} now={p.now}
          context={fullContext()} {...decisions()} />
      </Show>
      <Show when={p.surface === 'transcript'}>
        <QuestionRow text={questionText()} options={[]} state={p.item.facts.lifecycle} askedAt={p.askedAt}
          now={p.now} askedBy="Fleet" addressedTo={p.item.recipient} context={fullContext()} boundAnswer={decisions()} />
      </Show>
      <Show when={p.surface !== 'compact'}><AnswerNote answers={p.model.answers} id={id()} /></Show>
    </div>
    <Show when={receipt() && p.attachment}>
      <div class="pilot-answer-evidence"><AcceptanceEvidence q={q()} />{p.attachment}</div>
    </Show>
    <AnswerRuntime binding={binding} model={p.model} recipient={p.item.recipient} focus={focused} />
    <div class="pilot-scenario"><Disclosure summary="Fixture cases">
      <nav class="pilot-answer-links" aria-label="Answer fixture cases">
        <For each={answerCases}>{item => link(answerRoute(p.surface, item), item.label, p.item.id === item.id)}</For>
      </nav>
    </Disclosure></div>
  </section>;
}
