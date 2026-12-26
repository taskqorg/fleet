// Navigation counts use the shared operation and reuse the stored Questions inbox when it exists.
import { createEffect, createMemo, type Accessor } from 'solid-js';
import { cell, readValue, type MaybeAccessor } from './signal.ts';
import type { Ops } from './api.ts';
import { useOp } from './store.ts';
import { prefs, prefsRead, scopeIds, outsideFocus } from './prefs.ts';
import { NAV_COUNTER_DEFAULTS } from './system-views.ts';
import type { NavCount, Tone } from '../../packages/ui/src/index.ts';

type Read = Ops['nav_counts']['reply'];
/** The last read, for the saved-views menu: which view each counter counts as the server resolved it. */
const lastRead = cell<Read | null>(null);
// Open questions and offline hosts need a look (OR-18).
const TONES: Record<string, Tone> = { questions: 'attention', hosts: 'attention' };

/** Each section's counter by section id, none while unread; ready: access is open and the person's settings are read. */
export function useNavCounts(ready: MaybeAccessor<boolean>): { sections: Accessor<Record<string, NavCount>>; outside: Accessor<number | undefined> } {
  const doc = useOp('nav_counts', () => (readValue(ready) && prefsRead.value ? {} : null), { quiet: 5_000, every: 30_000 });
  const inbox = useOp('questions_list', () => readValue(ready) && prefsRead.value ? inboxRequest() : null, {});
  // The last counters stay while a changed setting is read (OR-23: nothing blinks out); none once access closes, so the
  // next person never sees them.
  const read = createMemo(() => (readValue(ready) ? doc.data : null));
  createEffect(() => read(), r => { lastRead.value = r; });
  const sections = createMemo(() => {
    const r = read();
    const counts = Object.fromEntries(Object.entries(r?.sections ?? {}).map(([id, c]) => [id, {
      n: c.inFocus, outside: c.split ? c.outside : undefined, tone: TONES[id] ?? 'neutral', label: c.label,
    }]));
    delete counts.questions;
    if (readValue(ready) && inbox.data && !inbox.error && inbox.state === 'current' && !inbox.stale) {
      counts.questions = { n: inbox.data.questions.filter(q => inboxQuestion(q, false)).length, outside: undefined, label: 'open', tone: 'attention' };
    }
    return counts;
  });
  return { sections, outside: () => readValue(ready) && inbox.data && !inbox.error && inbox.state === 'current' && !inbox.stale
    ? inbox.data.questions.filter(q => inboxQuestion(q, true)).length : undefined };
}

/** The ordinary inbox and its badge share the same snapshot, including the split outside focus. */
export const inboxRequest = (): Ops['questions_list']['request'] => ({
  ...scopeIds(false), state: 'open', forPeople: true, includeFailureTriage: true, includeEligibility: false,
});
export const inboxQuestion = (q: Ops['questions_list']['reply']['questions'][number], outside: boolean) =>
  !q.cause && !prefs.value.ignored.includes(q.projectId ?? '-') && outsideFocus(q.projectId) === outside;

/**
 * The view a section's counter counts, for the saved-views menu; null when the counter is off. The server's answer when
 * it was read for the person's current choice (a removed or refused saved view counts the default); while a new choice
 * is still being read, that choice when its view exists, else the default.
 */
export function navCounted(section: string, names: string[]): string | null {
  const v = prefs.value.navCounters?.[section], counted = lastRead.value?.sections[section]?.view;
  if (v === '-') return null;
  const wanted = v && names.includes(v) ? v : NAV_COUNTER_DEFAULTS[section] ?? null;
  // The server's answer once it counts the current choice; a removed or refused view counts the default.
  return counted !== undefined && (counted === wanted || counted === (v || NAV_COUNTER_DEFAULTS[section])) ? counted : wanted;
}
