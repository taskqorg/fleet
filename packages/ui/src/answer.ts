// Answering open questions, the same way on every screen (controls/decision-block.md#open-question, OR-53): the labels a
// question is answered with and the write state of a view's answers. `controls/open-question.tsx` shows them.
import { createSignal } from 'solid-js';
import type { MachineEnrollmentCard, ProductChoiceCard, QuestionAnswerReceipt, QuestionOwnerAction, SessionViewMachineAnswer } from '../../../contracts/generated/ops.ts';
import type { AcceptanceEvidenceRow } from './controls/acceptance-evidence.tsx';

/** The connection a key request (a secret question) asks a key for: its options are {connection}. */
export const keyConnection = (options: unknown): string | undefined => {
  const c = options && !Array.isArray(options) && typeof options === 'object' ? (options as { connection?: unknown }).connection : undefined;
  return typeof c === 'string' ? c : undefined;
};
/** One answer button of a question card. */
export type QuestionChoice = { label: string; value?: string; primary?: boolean };

/** A question as the reads carry it: `questions_list` and `session_get` rows (text) and thread blocks (question). */
export type OpenQuestionRow = AcceptanceEvidenceRow & { id: string; questionVersion?: string; answerEligibility?: string; blockedAnswers?: string[]; code?: string | null; text?: string | null; question?: string | null; kind?: string | null; options?: unknown; ownerAction?: QuestionOwnerAction; deliveryAuthority?: boolean; choiceCard?: ProductChoiceCard; machineEnrollment?: MachineEnrollmentCard; machineAnswer?: SessionViewMachineAnswer };

/** Delivery decisions keep the same options on the task, the conversation and Telegram. */
export function deliveryAuthorityChoices(options: unknown): string[] | undefined {
  if (!options || typeof options !== 'object' || Array.isArray(options)) return undefined;
  const o = options as { deliveryAuthority?: unknown; choices?: unknown };
  return o.deliveryAuthority === true && Array.isArray(o.choices)
    ? o.choices.filter((choice): choice is string => typeof choice === 'string' && choice.length > 0)
    : undefined;
}

export function deliveryAuthorityContent(q: Pick<OpenQuestionRow, 'text' | 'options' | 'deliveryAuthority'>) {
  if (!(q.deliveryAuthority || deliveryAuthorityChoices(q.options)) || !q.text) return undefined;
  const divider = q.text.indexOf('\n\n');
  if (divider === -1) return undefined;
  const evidence = q.text.slice(divider + 2).split('\n')
    .map(line => /^https:\/\/[^\s<>()]+$/.test(line) ? `[Delivery evidence](${line})` : line)
    .join('  \n');
  return { title: q.text.slice(0, divider), evidence };
}

export function machineEnrollmentContent(options: unknown) {
  if (!options || typeof options !== 'object' || Array.isArray(options)) return undefined;
  const enrollment = (options as { machineEnrollment?: unknown }).machineEnrollment;
  if (!enrollment || typeof enrollment !== 'object') return undefined;
  const { title, scope, authority, reason } = enrollment as Record<string, unknown>;
  if (typeof title === 'string' && typeof scope === 'string' && typeof authority === 'string' && typeof reason === 'string') {
    return { title, scope, authority, reason };
  }
}

export function machineEnrollmentOutcome(answer?: string) {
  if (answer === 'Approve enrollment') return 'Fleet recorded approval. See System › Access for enrollment status.';
  if (answer === 'Decline') return 'Fleet recorded the decline.';
  if (answer === 'Request changes') return 'A revised request needs a new owner decision.';
}

export function ownerQuestionOptions(options: unknown) {
  if (!options || typeof options !== 'object' || Array.isArray(options)) return undefined;
  const value = options as { ownerAction?: QuestionOwnerAction; choices?: unknown };
  if (value.ownerAction?.kind === 'promote_visual_impact' && Array.isArray(value.choices)) return value;
}

export const isOwnerActionQuestion = (q: Pick<OpenQuestionRow, 'ownerAction' | 'options'>): boolean =>
  !!q.ownerAction || !!ownerQuestionOptions(q.options);

/**
 * The labels a question can be answered with, in the asker's order: its options (strings, or objects with a label or a
 * value), the two answers of an acceptance, `decline` for a key request (the key itself goes to `addKey`), else none.
 */
export function answerLabels(q: Pick<OpenQuestionRow, 'kind' | 'options'>): string[] {
  if (keyConnection(q.options)) return ['decline'];
  const authority = deliveryAuthorityChoices(q.options);
  if (authority) return authority;
  const choices = ownerQuestionOptions(q.options)?.choices ??
    (machineEnrollmentContent(q.options) ? (q.options as { choices?: unknown }).choices : q.options);
  if (Array.isArray(choices) && choices.length) {
    return (choices as unknown[]).map(o => {
      if (o && typeof o === 'object') {
        const r = o as { label?: unknown; value?: unknown };
        return typeof r.label === 'string' && r.label ? r.label : typeof r.value === 'string' ? r.value : '';
      }
      return o == null ? '' : String(o);
    }).filter(Boolean);
  }
  return q.kind === 'acceptance' ? ['accepted', 'rejected'] : [];
}
/** The answer buttons: `answerLabels`, the first one primary, except a key request's decline. */
export const answerChoices = (q: Pick<OpenQuestionRow, 'kind' | 'options' | 'ownerAction'>): QuestionChoice[] =>
  answerLabels(q).map((label, i) => ({ label, primary: i === 0 && !keyConnection(q.options) && !isOwnerActionQuestion(q) }));

export const reworkAnswer = (kind?: string | null) => kind === 'acceptance' ? 'rejected' : 'Request changes';

/** How the app sends answers: `questions_answer` (retried while its outcome is unknown) and `connections_key_add`. */
export type AnswerIO<R = unknown> = {
  online: () => boolean;
  answer: (questionId: string, answer: string, onUnknown: () => void, reworkNote?: string, questionVersion?: string) => Promise<R>;
  addKey: (questionId: string, connection: string, value: string) => Promise<unknown>;
};
export type AnswerReceipt = { reworkNote?: string; answerDelivery?: string; answerReceipt?: QuestionAnswerReceipt };

export function answerReceiptText(receipt: AnswerReceipt) {
  return ` · ${receipt.reworkNote ? `“${receipt.reworkNote}”` : 'no note'} · ${receipt.answerDelivery ?? 'delivery state unavailable'}`;
}

type Outcome<R> = { retry?: () => Promise<void>; attempted?: string; answering?: string; unknown?: boolean; error?: string; answered?: { answer: string; at: number; by?: string; reply?: R } & AnswerReceipt };
export type Answers<R = unknown> = {
  /** The label on its way, while the write is pending. */
  answering: (id: string) => string | undefined;
  /** The answer given here, once the write returned; `reply` is the stored question row. */
  answered: (id: string) => Outcome<R>['answered'];
  /** What the person reads about the write: offline, outcome unknown (retrying), or the refusal. */
  note: (id: string) => string | undefined;
  retry: (id: string, only?: string, blocked?: readonly string[]) => (() => Promise<void>) | undefined;
  /** Sends an answer; a refusal or an offline browser leaves the question open and sets `note`. */
  send: (q: OpenQuestionRow, answer: string, reworkNote?: string) => Promise<void>;
  /** Sends a requested key's value to its connection; it answers the question with the key's fingerprint only. */
  addKey: (q: OpenQuestionRow, value: string) => Promise<void>;
};

const why = (e: unknown) => (e instanceof Error ? e.message : String(e));

/** The answer state of every question a view shows, keyed by question id. */
export function useAnswer<R = unknown>(io: AnswerIO<R>): Answers<R> {
  let latest: Record<string, Outcome<R>> = {};
  const [state, setState] = createSignal(latest);
  const put = (id: string, outcome: Outcome<R>) => {
    latest = { ...latest, [id]: outcome };
    setState(latest);
  };
  const write = async (q: OpenQuestionRow, label: string, call: (onUnknown: () => void) => Promise<R | undefined>, retryable = true) => {
    // Event handlers can reenter before Solid publishes the pending state to the controls.
    if (latest[q.id]?.answering || latest[q.id]?.answered) return;
    const retry = retryable ? () => write(q, label, call) : undefined;
    if (!io.online()) { put(q.id, { error: 'Offline: the answer was not sent.', retry, attempted: label }); return; }
    put(q.id, { answering: label });
    let unknown = false;
    try {
      const reply = await call(() => {
        unknown = true;
        put(q.id, { answering: label, unknown });
      });
      const record = reply as ({ answer?: string; answeredAt?: string; answeredBy?: string } & AnswerReceipt) | undefined;
      put(q.id, { answered: {
        answer: record?.answer ?? label,
        at: record?.answeredAt ? Date.parse(record.answeredAt) : Date.now(),
        ...(record?.answeredBy ? { by: record.answeredBy } : {}),
        ...(record?.reworkNote ? { reworkNote: record.reworkNote } : {}),
        ...(record?.answerDelivery ? { answerDelivery: record.answerDelivery } : {}),
        ...(record?.answerReceipt ? { answerReceipt: record.answerReceipt } : {}),
        reply,
      } });
    } catch (e) {
      const prefix = unknown ? 'Answer could not be confirmed'
        : isOwnerActionQuestion(q) ? 'Fleet could not apply the answer' : 'The answer was not sent';
      put(q.id, { error: `${prefix}: ${why(e)}`, retry, attempted: label });
    }
  };
  return {
    retry: (id, only, blocked) => {
      const outcome = state()[id];
      const attempted = outcome?.attempted;
      if (attempted === undefined || blocked?.includes(attempted) || (only !== undefined && only !== attempted)) return undefined;
      return outcome?.retry;
    },
    answering: id => state()[id]?.answering,
    answered: id => state()[id]?.answered,
    note: id => {
      const o = state()[id];
      return o?.error ?? (o?.unknown ? 'Answer outcome unknown, retrying.' : undefined);
    },
    send: (q, a, note) => write(q, a, onUnknown => io.answer(q.id, a, onUnknown, note, q.questionVersion)),
    addKey: (q, value) => {
      const conn = keyConnection(q.options);
      return conn ? write(q, 'key added', async () => { await io.addKey(q.id, conn, value); return undefined; }, false) : Promise.resolve();
    },
  };
}
