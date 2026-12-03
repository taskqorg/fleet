import { createMemo, untrack } from 'solid-js';
import { createDraft } from '../../packages/ui/src/index.ts';

/** Save the edited value with its original revision so restoring a draft cannot silently rebase a write. */
export function useConfigurationDraft<T>(key: string | undefined, initial: T, revision: number) {
  const [text, setText, clear] = createDraft(() => key);
  const draft = createMemo<{ value: T; revision: number }>(() => {
    try {
      const saved = JSON.parse(text());
      if (saved && Number.isSafeInteger(saved.revision) && typeof saved.value === typeof initial && saved.value !== null) {
        return saved;
      }
    } catch { /* No usable stored draft. */ }
    return { value: initial, revision };
  });
  const write = (value: T, base = untrack(draft).revision) => setText(JSON.stringify({ value, revision: base }));
  return { draft, write, clear };
}
