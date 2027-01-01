import type { QuestionRow, TaskRow } from '../../contracts/generated/ops.ts';
import { capabilityWaitReason } from './task-facts.ts';

/** One Waiting row of Live (pages/live.md): what is waited for, who does what next and by when. Every value is a stored
 * field of the task, its current question or its dependency; nothing is read out of free text, and a missing one stays absent. */
export type WaitLine = { condition: string; rest: string[]; time?: { at: number; late: boolean } };

type Task = Pick<TaskRow, 'state'> & Partial<Pick<TaskRow, 'id' | 'asksYou' | 'pauseReason' | 'wait' | 'outcome'>>;

/** The question this viewer can answer now: the task asks a person, and this row of the viewer's own question list is
 * an open owner-class question of the same task whose answer is allowed and that names no other person. A viewer
 * without the list gets none. */
export function personalQuestion(task: Task, questions: readonly QuestionRow[] | undefined, viewer: string | undefined): QuestionRow | undefined {
  if (!task.asksYou || !viewer) return undefined;
  return questions?.find(q => q.taskId === task.id && q.state === 'open' && q.answerEligibility === 'eligible' &&
    (q.class === 'owner_action' || q.class === 'owner_decision') && (!q.addressedTo || q.addressedTo.toLowerCase() === viewer.toLowerCase()) && !q.cause && !!q.code);
}

/** `fallback`: the neutral words for a task whose wait has no stated facts. */
export function waitLine(task: Task, fallback: string, now: number): WaitLine {
  const capability = capabilityWaitReason(task);
  if (capability) return { condition: capability, rest: [] };
  const { facts, dependencyCode, answeredBy } = task.wait ?? {};
  // A live dependency link is current; the facts of an earlier question may describe a wait that is over.
  const condition = dependencyCode ? `Waits for ${dependencyCode}` : facts?.condition ?? fallback;
  const actor = facts?.nextActor, action = facts?.nextAction;
  const next = actor && action ? `${actor} ${action}` : actor ? `${actor} acts next` : action ? `Next: ${action}`
    : answeredBy ? (answeredBy === 'bot' ? 'Bot answers' : 'Coordinator answers') : '';
  const watcher = facts?.observer && facts.observer !== actor ? `${facts.observer} watches` : '';
  const held = task.state === 'held' || task.state === 'paused' && task.pauseReason === 'held';
  const review = Date.parse(facts?.reviewAt ?? ''), observe = Date.parse(facts?.observeUntil ?? '');
  // Only a review time can be late; the end of an observation window is not a missed check.
  const time = Number.isFinite(review) ? { at: review, late: review < now }
    : Number.isFinite(observe) ? { at: observe, late: false } : undefined;
  return { condition, rest: [watcher, next, held && condition !== 'Held' ? 'Held' : ''].filter(Boolean), time };
}
