// Drafts (packages/ui drafts.ts, controls/text-field.md#drafts).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { createRoot } from 'solid-js';
import { createDraft, setDraftBackend, clearDraft } from '../../packages/ui/src/drafts.ts';

test('a draft outlives its component, waits for the backend, and clears on send', () => {
  const store = new Map<string, string>();
  let known = false;
  setDraftBackend({
    read: k => { if (!known) throw Error('person unknown'); return store.get(k) ?? ''; },
    write: (k, t) => { if (!known) throw Error('person unknown'); if (t) store.set(k, t); else store.delete(k); },
  });
  const mount = (key: string) => createRoot(dispose => { const d = createDraft(key); return { d, dispose }; });
  const a = mount('question:q1');
  a.d[1]('typed before the person is known');
  a.dispose();
  const b = mount('question:q1');
  assert.equal(b.d[0](), 'typed before the person is known', 'a remount keeps the text (memory)');
  // (Node runs Solid's server build, where effects do not run: tests/ui/app.check.ts sees a draft again after a reload.)
  known = true; b.d[1]('typed after');
  assert.equal(store.get('question:q1'), 'typed after', 'once the backend answers, typed text is stored');
  b.dispose();
  store.set('question:q2', 'from a reload');
  const c = mount('question:q2');
  assert.equal(c.d[0](), 'from a reload', 'a reload reads the stored draft');
  c.d[2]();
  assert.equal(store.has('question:q2'), false, 'clear forgets it');
  c.dispose();
  clearDraft('question:q1');
  setDraftBackend(null);

  // Every text field of the app is a packages/ui primitive on this store: a raw field loses typed text on a reread.
  const raw = readdirSync('app/src', { recursive: true, encoding: 'utf8' }).filter(f => f.endsWith('.tsx')).flatMap(f =>
    readFileSync(join('app/src', f), 'utf8').split('\n').flatMap((line, i) => /<(input|textarea)\b/.test(line) ? [`app/src/${f}:${i + 1}`] : []));
  assert.deepEqual(raw, [], 'use TextField, Composer or QuestionCard from packages/ui');
});
