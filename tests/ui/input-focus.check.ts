// Repeated real SSE/store reads while editing on Home and in a conversation.
// Run after building the app and coordinator: node tests/ui/input-focus.check.ts
import assert from 'node:assert/strict';
import { lit } from '../harness.ts';
import { checkServer } from './seed.ts';

export const answerField = '[data-ui=question-card] .qcard-answer';
export const composerField = '.session-view [data-ui=composer] textarea';
export const titleField = '.session-view [data-ui=text-field] input';

export async function focusFixture() {
  const server = await checkServer();
  const session = 'focus-check-session';
  server.seed.put('session', { id: session, createdAt: Date.now(), title: 'Conversation 0', titleBy: 'person' });
  const question = server.seed.question({ kind: 'operator_decision', text: 'Question 0', sessionId: session });
  return {
    ...server, session, question,
    refresh: (n: number) => server.seed.bulk(() => {
      server.seed.sql(`UPDATE question SET text=${lit('Question ' + n)} WHERE id=${lit(question)}`);
      server.seed.sql(`UPDATE session SET title=${lit('Conversation ' + n)} WHERE id=${lit(session)}`);
    }),
  };
}

type Field = HTMLInputElement | HTMLTextAreaElement;
type EditingDocument = Document & { focusCheckField?: Field };

export function editField(selector: string) {
  const field = document.querySelector<Field>(selector);
  if (!field || field.disabled) throw Error('Editable field missing: ' + selector);
  field.focus();
  field.select();
  if (!document.execCommand('insertText', false, 'typed draft')) throw Error('Typing failed');
  field.setSelectionRange(6, 11);
  const data = new DataTransfer();
  data.setData('text/plain', 'pasted text');
  // Dispatch paste for the app handler, then perform Chromium's text insertion if it allows plain text paste.
  if (!field.dispatchEvent(new ClipboardEvent('paste', { clipboardData: data, bubbles: true, cancelable: true }))) {
    throw Error('Plain text paste was intercepted');
  }
  if (!document.execCommand('insertText', false, data.getData('text/plain'))) throw Error('Paste insertion failed');
  (document as EditingDocument).focusCheckField = field;
}

export function readField(selector: string) {
  const field = document.querySelector<Field>(selector);
  return {
    sameNode: !!field && field === (document as EditingDocument).focusCheckField,
    focused: !!field && field === document.activeElement,
    value: field?.value,
    start: field?.selectionStart,
    end: field?.selectionEnd,
  };
}

if (import.meta.main) {
  const { chromium } = await import('playwright');
  const fixture = await focusFixture();
  try {
    const browser = await chromium.launch();
    try {
      const page = await browser.newPage();
      let revision = 0;
      for (const selector of [answerField, composerField, titleField]) {
        if (selector === answerField) await page.goto(fixture.origin + '/home');
        if (selector === composerField) await page.goto(fixture.origin + '/conversations/' + fixture.session);
        if (selector === titleField) {
          await page.getByRole('button', { name: 'Actions', exact: true }).click();
          await page.getByRole('menuitem', { name: 'Rename' }).click();
        }
        await page.waitForSelector(selector + ':enabled');
        await page.evaluate(editField, selector);
        const caret = { sameNode: true, focused: true, value: 'typed pasted text', start: 17, end: 17 };
        assert.deepEqual(await page.evaluate(readField, selector), caret);
        for (const [start, end] of [[17, 17], [2, 7], [4, 4]]) {
          await page.locator(selector).evaluate((el, range) => (el as Field).setSelectionRange(range.start, range.end), { start, end });
          const marker = (selector === answerField ? 'Question ' : 'Conversation ') + ++revision;
          fixture.refresh(revision);
          if (selector === answerField) await page.getByRole('group', { name: marker, exact: true }).waitFor();
          else await page.getByRole('heading', { name: marker, exact: true }).waitFor();
          assert.deepEqual(await page.evaluate(readField, selector), { ...caret, start, end }, `${selector} after ${marker}`);
        }
        console.log(`PASS ${selector}: edited value, focus, caret and range survive three live changes`);
      }
    } finally { await browser.close(); }
  } finally { await fixture.close(); }
}
