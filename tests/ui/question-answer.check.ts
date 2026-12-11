// The real Questions route with a disposable coordinator and controlled write responses.
// Run after app:bundle and the coordinator build, with Chromium available in the test environment.
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { lit } from '../harness.ts';
import { checkServer, OWNER } from './seed.ts';

const { origin, seed, close } = await checkServer();
try {
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage();
    const payloads: string[] = [];
    let settle!: (fail: boolean) => void;
    let received: Promise<void>;
    let markReceived!: () => void;
    await page.route('**/api/ops/questions_answer', async route => {
      payloads.push(route.request().postDataJSON().answer);
      const fail = await new Promise<boolean>(resolve => {
        settle = resolve;
        markReceived();
      });
      if (fail) await route.fulfill({ status: 400, json: { message: 'Fixture refused the answer' } });
      else await route.continue();
    });

    for (const method of ['Enter', 'click', 'Retry', 'option']) {
      const prompt = 'Fixture decision: ' + method;
      const options = method === 'option' ? ['Yes', 'Later'] : undefined;
      const id = seed.question({ kind: 'operator_decision', text: prompt, options });
      seed.sql(`UPDATE question SET class='owner_decision', addressed_to=${lit(OWNER)} WHERE id=${lit(id)}`);
      const url = origin + '/questions/' + id;
      await page.goto(url);
      const card = page.locator('[data-ui=question-card]').filter({ hasText: prompt });
      const field = card.getByRole('textbox', { name: 'Answer: ' + prompt });
      const answer = card.getByRole('button', { name: 'Answer', exact: true });
      const text = options ? 'Yes' : 'First line\nSecond line';
      const start = payloads.length;
      received = new Promise(resolve => { markReceived = resolve; });
      if (options) {
        await card.getByRole('button', { name: 'Yes', exact: true }).click();
      } else {
        await answer.waitFor();
        assert.ok(await answer.isDisabled());
        await field.fill('First line');
        await field.press('End');
        await field.press('Shift+Enter');
        assert.equal(await field.inputValue(), 'First line\n');
        await field.pressSequentially('Second line');
        if (method === 'Enter') await field.press('Enter');
        else await answer.click();
      }

      const busy = card.getByRole('button', { name: 'Sending…', exact: true });
      await busy.waitFor();
      assert.ok(await busy.isDisabled());
      assert.ok(await field.isDisabled());
      if (options) assert.ok(await card.getByRole('button', { name: 'Later' }).isDisabled());
      await busy.dispatchEvent('click');
      await card.locator('form').dispatchEvent('submit');
      await received;
      assert.deepEqual(payloads.slice(start), [text]);
      if (method === 'Retry') {
        settle(true);
        received = new Promise(resolve => { markReceived = resolve; });
        assert.match(await card.getByRole('alert').innerText(), /Fixture refused the answer/);
        assert.equal(await field.inputValue(), text);
        await card.getByRole('button', { name: 'Retry' }).click();
        await busy.waitFor();
        await received;
        assert.equal(await field.inputValue(), text);
        assert.deepEqual(payloads.slice(start), [text, text]);
      }
      settle(false);
      const receipt = card.getByRole('status').filter({ hasText: 'Answered' });
      await receipt.waitFor();
      assert.ok((await receipt.innerText()).includes(text));
      assert.ok(await receipt.locator('time').getAttribute('datetime'));
      assert.equal(await field.count(), 0);
      assert.deepEqual(payloads.slice(start), method === 'Retry' ? [text, text] : [text]);
      assert.equal(page.url(), url);
      console.log(`ok ${method}: single pending write per activation and stored receipt`);
    }
  } finally {
    await browser.close();
  }
} finally {
  await close();
}
