// /live parity check (T-FLT-1039 item 7): opens /live in Chromium, reads the figure tiles' accessible names, then reads
// the same figures from two sources that do not go through the page: the coordinator operations the reports use
// (spend_summary, task_page, executions_runners' counts by kind) and the database (execution_spend, task, execution).
// A shown number more than 1% off a source fails; a number shown where the source is unavailable fails; an unknown
// tile without a reason fails (tests/ui/live-parity.ts). Exit code 1 on any failure.
//
// Run against the deployed app as site-agents (AGENTS.md "Opening the deployed web app"; the Access token comes from
// CF_ACCESS_CLIENT_ID/CF_ACCESS_CLIENT_SECRET, sourced from ~/.config/ufobe-agents/site-access.env, and is never printed):
//   FLEET_PARITY_DATABASE_URL=postgres://… node tests/ui/live-parity.check.ts [origin] [--shot FILE] [--min-wait S]
//   node tests/ui/live-parity.check.ts [origin] --db FILE        node tests/ui/live-parity.check.ts --print-sql
// The database side is required: FLEET_PARITY_DATABASE_URL runs the queries with psql over a read-only role, the
// connection passed in libpq's environment only (never a command-line argument, never printed); --db FILE reads their
// results as JSON {"Agent runs today": n, ...}, for an agent that runs DB_SQL through its fleet-postgres tools
// (AGENTS.md "Reading the production database"). Without it the check prints INCOMPLETE and exits 2, never PASS.
// The browser runs in UTC so the page's local day and the sources' UTC day are the same day.
import { readFileSync } from 'node:fs';
import { chromium } from 'playwright';
import { guardOutput, prodContext, redact, token } from '../../scripts/prod-browser.ts';
import { dbNumbers, parityFailures, readFigures, scrubSecrets, type Reading } from './live-parity.ts';

/** The DB side of each figure: one SELECT answering one number (NULL when the source has nothing to say). */
export const DB_SQL: Record<string, string> = {
  'Agent runs today': `SELECT count(*) FROM execution_spend WHERE started_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AND kind IN ('agent_run','child_agent')`,
  'Tokens today': `SELECT sum(coalesce(tokens_input,0)+coalesce(tokens_output,0)) FROM execution_spend WHERE started_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AND kind NOT IN ('pipeline_run','pipeline_step')`,
  'Spend today': `SELECT round(sum(cost_value)::numeric, 2) FROM execution_spend WHERE started_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AND kind NOT IN ('pipeline_run','pipeline_step') AND cost_currency = 'USD' AND coalesce(cost_basis,'') <> 'unavailable'`,
  'Failed starts 6h': `SELECT count(*) FROM execution WHERE state = 'failed' AND host_id IS NOT NULL AND kind NOT IN ('pipeline_run','pipeline_step','tool_run') AND coalesce(started_at, ended_at) > now() - interval '6 hours'`,
  'Tasks done today': `SELECT count(*) FROM task WHERE state = 'completed' AND tombstoned_at IS NULL AND state_at >= date_trunc('day', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'`,
  'Agents working': `SELECT count(*) FROM execution WHERE state IN ('preparing','running') AND host_id IS NOT NULL AND (kind <> 'host_job' OR state = 'running')`,
};

type Source = Record<string, number | null>;
const args = process.argv.slice(2);
const flag = (name: string) => { const i = args.indexOf(name); return i < 0 ? undefined : args[i + 1]; };

/** The operations side, read with the same token the page uses but not through the page. */
async function opsSource(origin: string, headers: Record<string, string>): Promise<Source> {
  const op = async (name: string, body: unknown) => {
    const r = await fetch(`${origin}/api/ops/${name}`, { method: 'POST', headers: { ...headers, 'content-type': 'application/json', origin }, body: JSON.stringify(body) });
    if (!r.ok) throw Error(`${name}: HTTP ${r.status}`);
    return r.json();
  };
  const now = new Date(), day = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate());
  const window = { from: new Date(day).toISOString(), to: new Date(day + 86_400_000).toISOString() };
  const spend = await op('spend_summary', { by: 'host', system: 'include', window }) as { rows: { tokens: number; cost: { basis: string; currency?: string; value?: number }[] }[] };
  const usd = spend.rows.flatMap(r => r.cost).filter(c => c.basis !== 'unavailable' && c.currency === 'USD' && typeof c.value === 'number').reduce((s, c) => s + c.value!, 0);
  const unpriced = spend.rows.some(r => r.cost.some(c => c.basis === 'unavailable'));
  const runners = await op('executions_runners', {}) as { spend: { kind: string; period: string; runs: number }[] };
  const agentRuns = runners.spend.filter(s => s.period === 'today' && (s.kind === 'agent_run' || s.kind === 'child_agent')).reduce((s, x) => s + x.runs, 0);
  const hosts = await op('hosts_list', {}) as { hosts: { running?: number }[] };
  let done = 0, after: unknown[] | undefined;
  for (let page = 0; page < 50; page++) {
    const r = await op('task_page', { filter: { state: ['completed'] }, sort: '-changed', limit: 200, ...(after ? { after } : {}) }) as { tasks: { stateAt?: string; updatedAt?: string }[]; nextAfter?: unknown[] | null };
    done += r.tasks.filter(t => Date.parse(t.stateAt ?? '') >= day).length;
    if (!r.nextAfter || !r.tasks.length || Date.parse(r.tasks.at(-1)!.updatedAt ?? '') < day) break;
    after = r.nextAfter;
  }
  return {
    'Agents working': hosts.hosts.reduce((s, h) => s + (h.running ?? 0), 0),
    'Agent runs today': agentRuns,
    'Tokens today': spend.rows.reduce((s, r) => s + (r.tokens ?? 0), 0),
    // Nothing priced while runs lack a price: the page must say so, not show $0.
    'Spend today': usd === 0 && unpriced ? null : Math.round(usd * 100) / 100,
    'Tasks done today': done,
  };
}

const dbUrl = () => process.env.FLEET_PARITY_DATABASE_URL;
function dbSource(): Source | null {
  const file = flag('--db');
  if (file) return JSON.parse(readFileSync(file, 'utf8')) as Source;
  const url = dbUrl();
  return url ? dbNumbers(url, DB_SQL) : null;
}
/** Busy slots move between the page read and the source read: one run either way is not a difference. */
const SLACK = { 'Agents working': 1 };

async function main() {
  if (args.includes('--print-sql')) { for (const [label, sql] of Object.entries(DB_SQL)) console.log(`-- ${label}\n${sql};`); return; }
  guardOutput();
  const origin = new URL(args.find(a => /^https?:/.test(a)) ?? process.env.FLEET_ORIGIN ?? 'https://fleet.ufobe.com').origin;
  const local = /^https?:\/\/(127\.0\.0\.1|localhost)(:|$)/.test(origin);
  const cred = token();
  if (!cred && !local) throw Error('CF_ACCESS_CLIENT_ID/CF_ACCESS_CLIENT_SECRET are not set: source ~/.config/ufobe-agents/site-access.env');
  const headers: Record<string, string> = cred && !local ? { 'CF-Access-Client-Id': cred.id, 'CF-Access-Client-Secret': cred.secret } : {};
  const browser = await chromium.launch();
  try {
    const opts = { timezoneId: 'UTC', viewport: { width: 1440, height: 1000 }, serviceWorkers: 'block' as const };
    const ctx = cred && !local ? await prodContext(browser, cred, opts, origin) : await browser.newContext(opts);
    const page = await ctx.newPage();
    const t0 = Date.now();
    await page.goto(`${origin}/live`, { waitUntil: 'domcontentloaded' });
    const tiles = page.locator('section[aria-label="Figures"] [data-ui=figure-tile]');
    await tiles.first().waitFor({ timeout: 30_000 });
    // Settled: no figure still loading (a slow read shows "Loading …" as its reason), at most 90 s; --min-wait S reads no
    // earlier than S seconds (a build that shows 0 while loading looks settled at once).
    let names: string[] = [];
    await page.waitForTimeout(Number(flag('--min-wait') ?? 0) * 1000);
    for (let deadline = Date.now() + 90_000; Date.now() < deadline; await page.waitForTimeout(1000)) {
      names = await tiles.evaluateAll(els => els.map(e => e.getAttribute('aria-label') ?? ''));
      if (names.length && !names.some(n => /Loading/.test(n))) break;
    }
    const settled = Date.now() - t0;
    const shot = flag('--shot');
    if (shot) await page.screenshot({ path: shot, fullPage: false });
    const ops = await opsSource(origin, headers);
    const db = dbSource();
    console.log(`/live at ${origin}: figures settled in ${(settled / 1000).toFixed(1)} s`);
    for (const n of names) console.log(`  page  ${n}`);
    const failures: string[] = [];
    const report = (name: string, src: Source) => {
      const readings: Reading[] = readFigures(names, src, SLACK);
      for (const r of readings) console.log(`  ${name.padEnd(4)}  ${r.label}: ${r.expected ?? 'unavailable'} (page ${r.shown ?? `unknown, ${r.reason ?? 'no reason'}`})`);
      failures.push(...parityFailures(readings).map(f => `${name}: ${f}`));
    };
    report('ops', ops);
    if (db) report('db', db);
    for (const n of names) if (/, stale$/.test(n)) console.log(`  note  stale: ${n}`);
    if (failures.length) { console.log(`FAIL (${failures.length})`); for (const f of failures) console.log(`  ${f}`); process.exitCode = 1; }
    else if (!db) { console.log('INCOMPLETE: no database source (set FLEET_PARITY_DATABASE_URL or pass --db FILE; see --print-sql)'); process.exitCode = 2; }
    else console.log('PASS: every compared figure within 1% of the operations and the database');
  } finally {
    await browser.close();
  }
}

main().catch(e => { console.error(`stopped: ${scrubSecrets(redact(e), [dbUrl() ?? ''])}`); process.exit(1); });
