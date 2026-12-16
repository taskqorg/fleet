// The live question page must keep the owner's note through both submit paths and into the designer's next input.
// Run against the built app and coordinator, like drafts.check.ts.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { setTimeout as delay } from 'node:timers/promises';
import { chromium } from 'playwright';
import { lit } from '../harness.ts';
import { checkServer, OWNER } from './seed.ts';

const { origin, seed, close } = await checkServer({ store: true });

try {
  const project = await fetch(origin + '/api/ops/project_create', {
    method: 'POST', headers: { 'content-type': 'application/json', origin },
    body: JSON.stringify({ requestId: 'rework-note-project', id: 'fleet', content: {
      settings: { id: 'fleet', name: 'Fleet', contextFiles: ['rules.md'] },
      contextFiles: [{ path: 'rules.md', text: 'Invented design rework fixture.' }],
    } }),
  });
  assert.ok(project.ok, `Create fixture project: ${await project.text()}`);

  const cases = [
    { id: 'click', note: 'N', enter: false },
    { id: 'enter', note: 'N', enter: true },
    { id: 'empty', note: null, enter: false },
    { id: 'russian-click', note: 'N', enter: false },
  ].map(test => {
    let task = '', qid = '';
    const session = `designer-${test.id}`, run = `design-${test.id}`, picture = `picture-${test.id}`;
    const prompt = 'Use this layout?';
    seed.bulk(() => {
      task = seed.task({ title: `Design rework ${test.id}`, projectId: 'fleet' });
      seed.sql(`UPDATE task SET completion_requirements='{"visualImpact":"visual"}' WHERE id=${lit(task)}`);
      seed.put('session', { id: session, taskId: task, projectId: 'fleet', directedBy: OWNER });
      seed.execution({ id: run, kind: 'agent_run', sessionId: session, taskId: task, projectId: 'fleet', state: 'succeeded',
        startedAt: Date.now(), finishedAt: Date.now() });
      seed.sql(`UPDATE execution SET profile_id='codex-designer', observation='confirmed' WHERE id=${lit(run)}`);
      seed.artifact({ id: picture, taskId: task, projectId: 'fleet', executionId: run, name: 'draft.png', mediaType: 'image/png',
        bytes: readFileSync('packages/ui/brand/fleet-180.png') });
      qid = seed.question({ kind: 'operator_decision', text: prompt, taskId: task, sessionId: session, executionId: run,
        askedBy: `execution:${run}`, options: ['draft', 'Request changes'] });
      const data = { productChoice: { decision: prompt, onSilence: 'Implementation waits for a decision.', options: ['draft'],
        optionDetails: { draft: { label: 'Accept this layout', effect: 'Build the proposed layout.', imageArtifactIds: [picture] } },
        unsealedArtifacts: { draft: [picture] } } };
      seed.sql(`UPDATE question SET addressed_to=${lit(OWNER)}, data=${lit(data)}::jsonb WHERE id=${lit(qid)}`);
    });
    return { ...test, task, session, prompt, qid };
  });

  const browser = await chromium.launch();
  try {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    for (const { id, task, session, prompt, qid, note, enter } of cases) {
      const russian = id === 'russian-click';
      if (russian) {
        seed.sql(`INSERT INTO telegram_person (email, telegram_user_id, username, language, linked_at)
          VALUES (${lit(OWNER)}, 100, 'fixture-owner', 'ru', now())`);
      }
      const label = russian ? 'Запросить доработку' : 'Request changes';
      await page.goto(`${origin}/questions/${qid}`);
      const field = page.getByRole('textbox', { name: `Request rework: ${prompt}`, exact: true });
      await field.waitFor();
      const rework = page.getByRole('button', { name: label, exact: true });
      await rework.waitFor();
      if (note !== null) {
        await field.pressSequentially(note);
        const withNote = page.getByRole('button', { name: russian ? 'Запросить доработку с комментарием' : 'Request changes with note', exact: true });
        await withNote.waitFor();
        if (enter) await field.press('Enter');
        else await withNote.click();
      } else {
        await rework.click();
      }
      await page.getByRole('status').filter({ hasText: `Answered · ${label}` }).waitFor();
      assert.deepEqual(seed.rows(`SELECT answer, data->>'reworkNote' AS note, data ? 'reworkNote' AS has_note
        FROM question WHERE id=${lit(qid)}`), [{ answer: 'Request changes', note, has_note: note !== null }], id);

      const requestId = lit(`reply:${qid}`);
      const reply = () => seed.rows(`SELECT text FROM message WHERE session_id=${lit(session)} AND request_id=${requestId}`);
      let received = reply();
      for (const until = Date.now() + 10_000; !received.length && Date.now() < until;) {
        await delay(100);
        received = reply();
      }
      // Keep the delivery assertion, but preserve the queue's actual state if CI times out.
      const diagnostics = received.length ? '' : JSON.stringify({
        wake: seed.rows(`SELECT disposition, wait_reason, attempts, next_attempt_at FROM task_wake WHERE id=${requestId}`),
        queued: seed.rows(`SELECT state, source FROM queued_message WHERE session_id=${lit(session)} AND request_id=${requestId}`),
        runs: seed.rows(`SELECT state, observation, wait_reason, profile_id FROM execution WHERE task_id=${lit(task)} AND kind='agent_run' ORDER BY seq`),
      });
      assert.deepEqual(received, [{ text: `Fleet reply to your question ${qid} ("${prompt}"):\nRequest changes${note === null ? '' : '\n'+note}` }], `${id} ${diagnostics}`);
      const pictures = lit(`design-pictures:${task}`);
      assert.deepEqual(seed.rows(`SELECT request_id FROM message WHERE request_id=${pictures}
        UNION ALL SELECT request_id FROM queued_message WHERE request_id=${pictures}`), [], id);
      console.log(`ok ${id}: answer and note stored and delivered to the designer`);
    }
  } finally {
    await browser.close();
  }
} finally {
  await close();
}
