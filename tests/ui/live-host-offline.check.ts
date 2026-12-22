// T-FLT-1122 acceptance 4: Live, normal and wall, names the offline host and its last-seen time for a run its host can no
// longer finish (running, waiting, or preparing with a handed-out start). Since T-FLT-1233 the stalled task is a short
// row under its cause ("Host offline"), and the server's reason with the host and its last-seen time stands beside the cause.
// Run against the built app and coordinator, like rework-note.check.ts. The coordinator reclaims such a run only after
// hosts had two stale intervals (60 s) to poll again since it started, so the rows are read well inside that window.
import assert from 'node:assert/strict';
import { chromium } from 'playwright';
import { lit } from '../harness.ts';
import { checkServer } from './seed.ts';

const { origin, seed, close } = await checkServer();
const host = 'owner-mac';
const lastSeen = new Date(Date.now() - 45 * 60_000);
const seenText = lastSeen.toISOString().slice(0, 16).replace('T', ' ') + ' UTC';

try {
  const cases = [
    { name: 'running', state: 'running', start: null },
    { name: 'waiting', state: 'waiting', start: null },
    { name: 'preparing', state: 'preparing', start: 'handed' },
  ].map(c => ({ ...c, task: seed.task({ title: `Offline host ${c.name} run`, state: 'in_progress' }), run: `offline-${c.name}` }));
  seed.bulk(() => {
    seed.sql(`INSERT INTO host(id,host_id,state,payload,seq,updated_at) VALUES (${lit(host)},${lit(host)},'active','{"name":"Owner Mac"}',
      (SELECT coalesce(max(seq),0)+1 FROM host),now())`);
    seed.sql(`INSERT INTO host_observation(id,last_seen_at,payload) VALUES (${lit(host)},to_timestamp(${lastSeen.getTime() / 1000}),'{}')`);
    for (const c of cases) {
      seed.execution({ id: c.run, kind: 'agent_run', state: c.state, taskId: c.task, hostId: host, startedAt: Date.now() - 60 * 60_000 });
      if (c.start) seed.sql(`INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload)
        VALUES (${lit(c.run + '-start')},${lit(c.run)},${lit(host)},'start','pending',true,'{}')`);
    }
  });

  const want = `Host offline · Host Owner Mac offline, last seen ${seenText}`;
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    for (const route of ['/live', '/live?wall']) {
      await page.goto(origin + route);
      const work = page.getByRole('region', { name: 'In work' });
      for (const c of cases) {
        const row = page.getByRole('listitem').filter({ hasText: `Offline host ${c.name} run` });
        const group = work.locator('.stall-group').filter({ has: row });
        await group.getByText(want, { exact: true }).waitFor({ timeout: 15_000 });
      }
      console.log(`ok ${route}: ${cases.length} stalled rows sit under the cause that names the offline host and its last-seen time`);
    }
  } finally {
    await browser.close();
  }
  // The rows were read before the coordinator could reclaim the runs; reclaiming them is the coordinator tests' part.
  assert.deepEqual(seed.rows(`SELECT id, state::text FROM execution WHERE id IN (${cases.map(c => lit(c.run)).join(',')}) ORDER BY id`),
    cases.map(c => ({ id: c.run, state: c.state })).toSorted((a, b) => a.id.localeCompare(b.id)), 'runs reclaimed before Live was read');
} finally {
  await close();
}
