// The app's side of answering open questions (packages/ui `answer.ts:useAnswer`, controls/decision-block.md#open-question).
import { useAnswer, type Answers } from '../../packages/ui/src/answer.ts';
import { OpError, online, writeOnce, addRequestedKey, useAlive, type Ops } from './api.ts';
import type { OpRead } from './store.ts';

export function decisionEligibility(read: OpRead<unknown>, eligibility?: string) {
  return read.state === 'current' && !read.error && !read.stale ? eligibility ?? 'unknown' : 'unknown';
}

/**
 * The answer state of a view's open questions: `questions_answer` retried while its outcome is unknown, a key request's
 * value to `connections_key_add`; the writes stop when the view unmounts.
 */
export function useAnswers(onRefusal?: () => void): Answers<Ops['questions_answer']['reply']> {
  const alive = useAlive();
  return useAnswer({
    online: () => online.value,
    answer: async (questionId, answer, onUnknown, reworkNote, questionVersion) => {
      try {
        return await writeOnce('questions_answer', { questionId, answer, reworkNote, questionVersion }, onUnknown, { signal: alive });
      } catch (error) {
        if (error instanceof OpError && [403, 404, 409].includes(error.status)) onRefusal?.();
        throw error;
      }
    },
    addKey: (questionId, connection, value) => addRequestedKey(questionId, connection, value, alive),
  });
}
