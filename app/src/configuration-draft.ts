import { createMemo, untrack } from 'solid-js';
import { createDraft } from '../../packages/ui/src/index.ts';
import { canonical } from './store.ts';

/** Keep the edited value and its original base so editing after reload cannot silently rebase a write. */
export function useConfigurationDraft<T>(key: string | undefined, initial: T, revision: number) {
  const [text, setText, clear] = createDraft(() => key);
  const valid = (value: unknown): value is T => value !== null && typeof value === typeof initial;
  const draft = createMemo<{ value: T; base: T; revision: number; acknowledged?: T }>(() => {
    try {
      const saved = JSON.parse(text());
      if (saved && Number.isSafeInteger(saved.revision) && valid(saved.value) && valid(saved.base)
          && (saved.acknowledged === undefined || valid(saved.acknowledged))) return saved;
    } catch { /* No usable stored draft. */ }
    return { value: initial, base: initial, revision };
  });
  const write = (value: T) => setText(JSON.stringify({ ...untrack(draft), value }));
  const acknowledge = (submitted: T) => setText(JSON.stringify({ ...untrack(draft), acknowledged: submitted }));
  const rebase = (base: T, revision: number, value: T) => setText(JSON.stringify({ value, base, revision }));
  return { draft, write, acknowledge, rebase, clear };
}

/** Reapply the user's changed fields, carrying all other fields from the newly observed definition. */
export function reapplyConfigurationEdits<T extends object>(base: T, edited: T, latest: T): T {
  const result = { ...latest };
  for (const key of Object.keys(edited) as (keyof T)[]) {
    if (canonical(edited[key]) !== canonical(base[key])) result[key] = edited[key];
  }
  return result;
}
