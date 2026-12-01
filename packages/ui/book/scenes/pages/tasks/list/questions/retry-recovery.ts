import { createSignal } from 'solid-js';
import type { QuestionAnswerReceipt } from '../../../../../../src/index.ts';
import { NOW } from '../../../../../clock.ts';

export const recoveryFiles = [
  { id: 'review-notes', name: 'review-notes.txt', mediaType: 'text/plain',
    content: 'Keep the previous report visible while the preview is retried. Reopen the retained report after the retry.' },
  { id: 'scope-checklist', name: 'scope-checklist.md', mediaType: 'text/markdown',
    content: '## Review scope\n\n- Keep the existing report.\n- Retry the interrupted preview.\n- Keep both attachments with the recorded answer.' },
].map(file => ({ ...file, size: new TextEncoder().encode(file.content).byteLength }));
const recoveryAttachments = recoveryFiles.map(file => file.id);
export const recoveryReceipt = {
  id: 'q720-recovery-1', answer: 'Retry the preview and keep the previous report.', at: NOW, attachments: recoveryAttachments,
};

type Receipt = QuestionAnswerReceipt & { id: string; attachments: typeof recoveryAttachments };
const [state, setState] = createSignal({
  failed: false, pending: undefined as string | undefined, receipt: undefined as Receipt | undefined,
  dispatches: 0, duplicates: 0,
}, { ownedWrite: true });
export const recovery = state;
export const failRecovery = () => setState(current => ({ ...current, failed: true }));

export function retryRecovery(answer: string, beforeConfirm: () => void) {
  const current = state();
  if (!answer || !current.failed || current.pending || current.receipt) return;
  setState({ ...current, pending: answer, dispatches: current.dispatches + 1 });

  // Give the rehearsal an observable pending state. There is no transport.
  setTimeout(() => {
    const outcome: Receipt = { ...recoveryReceipt, answer };
    const seen = new Set<string>();
    const receive = (result: Receipt) => {
      if (seen.has(result.id)) {
        setState(value => ({ ...value, duplicates: value.duplicates + 1 }));
        return;
      }
      seen.add(result.id);
      beforeConfirm();
      setState(value => ({ ...value, receipt: result, pending: undefined }));
    };
    receive(outcome);
    receive(outcome);
  }, 900);
}
