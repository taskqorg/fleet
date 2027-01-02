/// <reference lib="dom" />
// Run with Playwright Chromium installed. For the local fixture, build Fleet first.
//   node scripts/page-budget.ts --fixture
//   node scripts/page-budget.ts --fixture --server-only
//   scripts/check-scratch.sh --pg -- node scripts/page-budget.ts --serve-fixture /tasks
// For production, source the Access token as described in AGENTS.md, or use an authorized
// Playwright storage state (PAGE_BUDGET_STORAGE_STATE). Production probes only read.
// PAGE_BUDGET_OPS=1 prints every page read's latency, bytes and Server-Timing fields.
import { randomUUID } from 'node:crypto';
import { readFileSync, readdirSync } from 'node:fs';
import { setTimeout as delay } from 'node:timers/promises';
import { chromium, type BrowserContext, type Page, type Request } from 'playwright';
import { ORIGIN, guardOutput, openSignedIn, prodContext, sitePass } from './prod-browser.ts';

guardOutput();
const flags = process.argv.slice(2);
const fixtureMode = flags.includes('--fixture');
const serverOnly = flags.includes('--server-only');
const serveFixture = flags.includes('--serve-fixture');
const includeNavigation = flags.includes('--navigation');
const paths = flags.filter(arg => !arg.startsWith('--'));
if (!paths.length) paths.push('/questions', '/home', '/projects');
if (serveFixture && (fixtureMode || serverOnly || includeNavigation) ||
    flags.some(arg => arg.startsWith('--') && !['--fixture', '--server-only', '--navigation', '--serve-fixture'].includes(arg)) ||
    paths.some(path => !path.startsWith('/') || new URL(path, ORIGIN).origin !== ORIGIN)) {
  throw Error('usage: node scripts/page-budget.ts [--fixture] [--server-only] [--navigation] [/path ...] | --serve-fixture [/path ...]');
}

const RUNS = 20;
const RTT = 300;
const questionArgs = { state: 'open', forPeople: true, includeFailureTriage: true, includeEligibility: false };
const inbox = {
  questions_list: questionArgs, home_view: {}, daily_summary_view: {}, projects_view: {}, nav_counts: {},
};
const marked = new Set(['/questions', '/home', '/projects']);
const storageState = process.env.PAGE_BUDGET_STORAGE_STATE;
const contracts = new URL('../contracts/', import.meta.url);
const readOps = new Set<string>();
for (const path of readdirSync(contracts).filter(name => /^ops-.*\.schema\.json$/.test(name))) {
  const { operations } = JSON.parse(readFileSync(new URL(path, contracts), 'utf8')) as {
    operations?: Record<string, { read?: boolean }>;
  };
  for (const [op, meta] of Object.entries(operations ?? {})) if (meta.read) readOps.add(op);
}

const opName = (pathname: string) => pathname.startsWith('/api/ops/') ? pathname.slice('/api/ops/'.length) : '';
if (!fixtureMode && storageState && serverOnly) throw Error('Browser storage state requires the browser; omit --server-only');

type Read = { op: string; ms: number | null; bytes: number | null; status: number | null; timing: Map<string, number>; personKnown?: boolean };
type Mark = { ms: number; source: 'mirror' | 'read' };
type Sample = { reads: Read[]; content: Mark | null; settled: number | null };

const ok = (status: number | null) => status != null && status >= 200 && status < 300;

function timings(header: string | null) {
  const metrics = new Map<string, number>();
  for (const item of header?.split(',') ?? []) {
    const match = /^\s*([\w.-]+);dur=([\d.]+)\s*$/.exec(item);
    if (match) metrics.set(match[1], (metrics.get(match[1]) ?? 0) + Number(match[2]));
  }
  return metrics;
}

function percentiles(samples: (number | null | undefined)[], count = RUNS) {
  const values = samples.filter((v): v is number => v != null && Number.isFinite(v)).sort((a, b) => a - b);
  if (!values.length) return `unknown (0/${count})`;
  const at = (p: number) => values[Math.ceil(p * values.length) - 1].toFixed(1);
  return `${at(.5)} / ${at(.95)} (${values.length}/${count})`;
}

function readsOn(page: Page, origin: string) {
  const batches: { reads: Promise<Read>[]; last: number; pending: number } = { reads: [], last: Date.now(), pending: 0 };
  const finish = new Map<Request, () => void>();
  let boot: Promise<Read> | undefined;
  page.on('request', r => {
    const url = new URL(r.url());
    const op = opName(url.pathname);
    if (url.origin !== origin || !readOps.has(op)) return;
    batches.pending++;
    batches.last = Date.now();
    const read = new Promise<void>(resolve => finish.set(r, resolve)).then(async () => {
      const response = await r.response().catch(() => null);
      const sizes = await r.sizes().catch(() => null);
      const ms = r.timing().responseEnd;
      // Access can admit someone whom Fleet does not know. That boot still returns HTTP 200.
      const identity = op === 'boot' && response?.ok() ? await response.json().catch(() => null) : null;
      return {
        op, status: response?.status() ?? null, personKnown: identity?.person === 'known',
        ms: ms < 0 ? null : ms, bytes: sizes?.responseBodySize ?? null,
        timing: timings(response ? await response.headerValue('server-timing').catch(() => null) : null),
      };
    });
    if (op === 'boot') boot = read;
    batches.reads.push(read);
  });
  const done = (r: Request) => {
    const resolve = finish.get(r);
    if (!resolve) return;
    finish.delete(r);
    batches.last = Date.now();
    batches.pending--;
    resolve();
  };
  page.on('requestfinished', done);
  page.on('requestfailed', done);
  return {
    reset(newDocument = false) {
      batches.reads = [];
      batches.last = Date.now();
      if (newDocument) boot = undefined;
    },
    async sample(start: number): Promise<Sample> {
      while (Date.now() < start + 60_000 && (batches.pending || Date.now() - batches.last < 1500)) await delay(100);
      if (batches.pending || Date.now() - batches.last < 1500) return { content: null, settled: null, reads: [] };
      const reads = await Promise.all(batches.reads);
      const settled = (await boot)?.personKnown && reads.every(r => ok(r.status) && r.ms != null)
        ? Math.max(0, batches.last - start) : null;
      return { content: null, settled, reads };
    },
  };
}

// The observer keeps the first mark even when a current reply replaces mirrored data before sampling ends.
declare global { interface Window { pageBudgetMarks: PerformanceMark[] } }
async function mark(page: Page, pathname: string, since = 0): Promise<Mark | null> {
  if (!marked.has(pathname)) return null;
  return await page.evaluate(({ pathname, since }) => {
    const entry = window.pageBudgetMarks.find(m => m.startTime >= since && m.detail.path === pathname);
    return entry ? { ms: entry.startTime - since, source: entry.detail.source } : null;
  }, { pathname, since });
}

type Fixture = Awaited<ReturnType<typeof localFixture>>;
async function localFixture() {
  const { checkServer, OWNER } = await import('../tests/ui/seed.ts');
  const { lit } = await import('../tests/harness.ts');
  const fixture = await checkServer({env: {FLEET_LOST_AFTER_MS: '600000'}, managedBrowser: serveFixture});
  const addQuestion = (text: string) => {
    const id = randomUUID();
    fixture.seed.sql(`INSERT INTO question (id, kind, project_id, text, asked_by, data)
      VALUES (${lit(id)}, 'operator_decision', 'hello-world', ${lit(text)}, 'fleet', '{"escalation":"product"}')`);
    return id;
  };
  try {
    if (serveFixture && paths.includes('/tasks')) {
      const created = await fetch(fixture.c.base + '/api/ops/task_create', {
        method: 'POST',
        headers: {'content-type': 'application/json', authorization: 'Bearer ' + fixture.c.secret, 'x-fleet-person': OWNER},
        body: JSON.stringify({projectId: 'hello-world', title: 'Invented page-budget task', held: true}),
      });
      if (!created.ok) throw Error(`Could not create the fixture task (HTTP ${created.status})`);
      await created.arrayBuffer();
    }
    let questionId = '';
    fixture.seed.bulk(() => {
      questionId = addQuestion('Invented inbox question 0');
      for (let n = 1; n < 6; n++) addQuestion(`Invented inbox question ${n}`);
    });
    return { ...fixture, addQuestion, questionId };
  } catch (error) {
    await fixture.close();
    throw error;
  }
}

function reportPage(path: string, label: string, samples: Sample[]) {
  const complete = samples.filter(s => s.settled != null);
  const n = complete.length;
  const mean = (total: number) => n ? (total / n).toFixed(1) : 'unknown';
  const calls = mean(complete.reduce((total, s) => total + s.reads.length, 0));
  const kib = complete.every(s => s.reads.every(r => r.bytes != null))
    ? mean(complete.reduce((total, s) => total + s.reads.reduce((m, r) => m + (r.bytes ?? 0), 0), 0) / 1024) : 'unknown';
  console.log(`| ${path} | ${label} | ${percentiles(samples.map(s => s.content?.ms))} | ${samples.filter(s => s.content?.source === 'mirror').length} | ${percentiles(samples.map(s => s.settled))} | ${calls} | ${kib} |`);
  if (process.env.PAGE_BUDGET_OPS) for (const [i, sample] of samples.entries()) for (const r of sample.reads) {
    const timing = [...r.timing].map(([name, ms]) => `${name}=${ms.toFixed(1)}`).join(', ');
    console.error(`${path} ${label} #${i + 1} ${r.op} HTTP ${r.status ?? '?'} ${r.ms ?? '?'}ms ${r.bytes ?? '?'} bytes Server-Timing: ${timing || 'unknown'}`);
  }
}

async function pageRuns(ctx: BrowserContext, origin: string, fixture: Fixture | undefined) {
  const newPage = async () => {
    const page = await ctx.newPage();
    await page.addInitScript(() => {
      const marks: PerformanceMark[] = window.pageBudgetMarks = [];
      new PerformanceObserver(list => marks.push(...list.getEntriesByName('fleet:content') as PerformanceMark[]))
        .observe({ type: 'mark', buffered: true });
    });
    const cdp = await ctx.newCDPSession(page);
    await cdp.send('Network.emulateNetworkConditions', {
      offline: false, latency: RTT, downloadThroughput: -1, uploadThroughput: -1,
    });
    return page;
  };
  console.log('\n| Path | Scenario | Content p50 / p95 ms (n) | From mirror | Settle p50 / p95 ms (n) | Mean API calls | Mean KiB |\n|---|---|---:|---:|---:|---:|---:|');
  for (const path of paths) {
    const runs = new Map<string, Sample[]>();
    const record = (scenario: string, sample: Sample) => {
      const samples = runs.get(scenario) ?? [];
      samples.push(sample);
      runs.set(scenario, samples);
    };
    const alternate = path === '/home' ? '/projects' : '/home';
    const prime = await newPage();
    try {
      const log = readsOn(prime, origin), start = Date.now();
      await openSignedIn(prime, origin + path, {waitUntil: 'domcontentloaded'});
      await log.sample(start);
    } finally { await prime.close(); }
    for (let run = 1; run <= RUNS; run++) {
      const page = await newPage();
      try {
        const log = readsOn(page, origin);
        let start = Date.now(), documentStatus: number | null = null;
        const sample = async (since = 0, source?: Mark['source']): Promise<Sample> => {
          const result = await log.sample(start);
          // An Access or error document can finish without issuing a single app read.
          const appReady = ok(documentStatus) && new URL(page.url()).origin === origin
            && await page.locator('.work-routes').isVisible();
          if (!appReady || result.settled == null) return { ...result, settled: null };
          const content = await mark(page, new URL(path, origin).pathname, since);
          result.content = !source || content?.source === source ? content : null;
          return result;
        };
        documentStatus = (await page.goto(origin + path, {waitUntil: 'domcontentloaded'}))?.status() ?? null;
        record('warm new document (PWA launch proxy)', await sample(0, 'mirror'));
        log.reset(true);
        start = Date.now();
        documentStatus = (await page.reload({waitUntil: 'domcontentloaded'}))?.status() ?? null;
        record('reload', await sample());
        const go = (to: string) => page.evaluate(to => {
          const since = performance.now();
          const name = to.slice(1);
          const link = /^(home|projects|questions)$/.test(name)
            ? document.querySelector<HTMLAnchorElement>(`[data-ui="nav-rail"] a[href="#/${name}"]`) : null;
          if (link) link.click();
          else {
            history.pushState(null, '', to);
            dispatchEvent(new PopStateEvent('popstate'));
          }
          return since;
        }, to);
        start = Date.now();
        await go(alternate);
        await log.sample(start);
        log.reset();
        start = Date.now();
        const revisit = await go(path);
        record('revisit', await sample(revisit));
        if (includeNavigation) {
          const visibility = (state: 'hidden' | 'visible') => page.evaluate(state => {
            const since = performance.now();
            Object.defineProperty(document, 'visibilityState', { value: state, configurable: true });
            document.dispatchEvent(new Event('visibilitychange'));
            dispatchEvent(new Event(state === 'hidden' ? 'blur' : 'focus'));
            return since;
          }, state);
          await visibility('hidden');
          await delay(8000);
          log.reset();
          start = Date.now();
          record('Alt-Tab (simulated)', await sample(await visibility('visible')));
          start = Date.now();
          await go(alternate);
          await log.sample(start);
          log.reset();
          start = Date.now();
          const back = await page.evaluate(() => {
            const since = performance.now();
            history.back();
            return since;
          });
          record('Back', await sample(back));
        }
        if (fixture && path === '/questions') {
          const question = `Invented change ${run}`;
          start = Date.now();
          await go(alternate);
          await log.sample(start);
          log.reset();
          // Only the owned fixture changes. The change arrives via the ordinary database trigger and app stream.
          const changed = fixture.addQuestion(question);
          try {
            start = Date.now();
            const redisplay = await go(path);
            const updated = await page.getByText(question, { exact: true }).first().waitFor({ timeout: 60_000 }).then(
              () => page.evaluate(since => new Promise<number>(resolve => {
                requestAnimationFrame(() => requestAnimationFrame(() => resolve(performance.now() - since)));
              }), redisplay),
              error => { if (error.name !== 'TimeoutError') throw error; return null; },
            );
            const timing = await sample(redisplay);
            record('revisit after change (first content)', timing);
            record('revisit after change (changed row visible)', {
              ...timing, content: updated == null ? null : { ms: updated, source: 'read' },
            });
          } finally {
            fixture.c.sql(`DELETE FROM question WHERE id = '${changed}'`);
          }
        }
        if (path === '/questions') {
          // Drop the read mirror in this isolated profile. Leave the browser's HTTP cache and identity intact.
          await page.evaluate(async () => {
            const request = indexedDB.open('fleet-data');
            const db = await new Promise<IDBDatabase>((resolve, reject) => {
              request.onsuccess = () => resolve(request.result);
              request.onerror = () => reject(request.error);
            });
            try {
              if (!db.objectStoreNames.contains('reads')) return;
              await new Promise<void>((resolve, reject) => {
                const tx = db.transaction('reads', 'readwrite');
                tx.objectStore('reads').clear();
                tx.oncomplete = () => resolve();
                tx.onabort = () => reject(tx.error);
              });
            } finally { db.close(); }
          });
          log.reset(true);
          start = Date.now();
          documentStatus = (await page.reload({waitUntil: 'domcontentloaded'}))?.status() ?? null;
          record('reload with no stored copy', await sample(0, 'read'));
        }
      } finally { await page.close(); }
    }
    for (const [scenario, samples] of runs) reportPage(path, scenario, samples);
  }
}

type Explain = { handlerMs: number; statements: { sql: string; calls: number; plan?: string; error?: string }[] };
type Post = (op: string, args: unknown) => Promise<{ status: number; header: string | null; explain?: Explain }>;

async function serverRuns(post: Post, fixture: Fixture | undefined) {
  console.log('\n| Operation | Server total p50 / p95 ms (n) | Handler p50 / p95 ms (n) | Pool checkout p50 / p95 ms (n) | HTTP status counts |\n|---|---:|---:|---:|---|');
  const samples = fixture ? 200 : RUNS;
  const report = (op: string, reads: Awaited<ReturnType<Post>>[]) => {
    const phases = reads.map(r => r.status === 200 ? timings(r.header) : new Map<string, number>());
    const statuses = [...new Set(reads.map(r => r.status))].map(code => `${code} × ${reads.filter(r => r.status === code).length}`).join(', ');
    const checkout = phases.map(t => {
      const waits = [...t].filter(([name]) => name.startsWith('pool.checkout.'));
      return waits.length ? waits.reduce((sum, [, ms]) => sum + ms, 0) : null;
    });
    console.log(`| ${op} | ${percentiles(phases.map(t => t.get('total')), samples)} | ${percentiles(phases.map(t => t.get('handler')), samples)} | ${percentiles(checkout, samples)} | ${statuses || 'unobserved'} |`);
  };
  for (const [op, args] of Object.entries(inbox)) {
    const reads = [];
    for (let run = 0; run < samples; run++) reads.push(await post(op, args));
    report(op, reads);
  }
  if (fixture) {
    const exact = [];
    for (let run = 0; run < samples; run++) {
      exact.push(await post('questions_list', { questionId: fixture.questionId, includeEligibility: true }));
    }
    report('questions_list, one question', exact);
    for (let restart = 1; restart <= 3; restart++) {
      await fixture.c.restart();
      const ready = Date.now();
      const reads = [];
      for (let run = 0; run < samples; run++) {
        // Include reads started in the window, including one that finishes late.
        if (Date.now() - ready >= 60_000) break;
        reads.push(await post('questions_list', questionArgs));
        if (run < samples - 1) await delay(Math.max(0, ready + (run + 1) * 60_000 / samples - Date.now()));
      }
      report(`questions_list, first 60 s after fixture restart ${restart}`, reads);
    }
  }

  for (const [view, args] of Object.entries(inbox)) {
    const reply = await post('db_explain', {view, args});
    console.log(`\n### ${view} statement baseline`);
    if (!reply.explain) {
      console.log(`Unknown (db_explain HTTP ${reply.status}).`);
      continue;
    }
    console.log(`\nRecorded handler ${reply.explain.handlerMs} ms. One plan per distinct statement with its first arguments.\n`);
    console.log('| Statement | Calls | Planning ms | Execution ms |\n|---|---:|---:|---:|');
    for (const [i, statement] of reply.explain.statements.entries()) {
      const name = /^-- name: (\w+)/.exec(statement.sql)?.[1] ?? `SQL ${i + 1}`;
      const planning = /Planning Time: ([\d.]+) ms/.exec(statement.plan ?? '')?.[1];
      const execution = /Execution Time: ([\d.]+) ms/.exec(statement.plan ?? '')?.[1];
      console.log(`| ${name} | ${statement.calls} | ${planning ?? 'unknown'} | ${execution ?? (statement.error ? 'EXPLAIN failed' : 'unknown')} |`);
    }
  }
}

if (fixtureMode || serveFixture) process.env.FLEET_TRIAL_NAME = randomUUID();
if (serveFixture) {
  const fixture = await localFixture();
  try {
    console.log(JSON.stringify({origin: fixture.origin, paths}));
    await new Promise<void>(resolve => {
      for (const signal of ['SIGINT', 'SIGTERM'] as const) process.once(signal, resolve);
    });
  } finally {
    await fixture.close();
  }
  process.exit(0);
}
const fixture = fixtureMode ? await localFixture() : undefined;
const origin = fixture?.origin ?? ORIGIN;
const browser = serverOnly ? undefined : await chromium.launch().catch(async error => {
  await fixture?.close();
  throw error;
});
try {
  const options = { viewport: { width: 1440, height: 900 }, colorScheme: 'dark' as const, storageState: fixture ? undefined : storageState };
  // The fixture uses only its own loopback proxy; production pass stays on the production origin.
  const ctx = browser && (!fixture && !storageState
    ? await prodContext(browser, { ...options, serviceWorkers: 'block' })
    : await browser.newContext(fixture ? options : { ...options, serviceWorkers: 'block' }));
  if (ctx && !fixture) {
    if (storageState) await ctx.route(u => u.origin !== origin, r => r.abort());
    await ctx.route(u => u.origin === origin, route => {
      const req = route.request();
      return req.method() === 'GET' || req.method() === 'HEAD' || readOps.has(opName(new URL(req.url()).pathname))
        ? route.fallback() : route.abort();
    });
    // Home schedules a deferred visit write when the document closes.
    await ctx.addInitScript(() => { Reflect.deleteProperty(window, 'fetchLater'); });
  }
  const session = !ctx && !fixture ? sitePass() : undefined;
  const post: Post = async (op, args) => {
    const url = `${origin}/api/ops/${op}`;
    const headers = {
      'content-type': 'application/json',
      ...(session ? { cookie: `${session.name}=${session.value}`, origin } : {}),
    };
    const response = ctx
      ? await ctx.request.post(url, { headers, data: args, maxRedirects: 0, timeout: 120_000 })
      : await fetch(url, { headers, method: 'POST', body: JSON.stringify(args), redirect: 'manual', signal: AbortSignal.timeout(120_000) });
    try {
      const status = typeof response.status === 'number' ? response.status : response.status();
      const header = 'headersArray' in response ? response.headers()['server-timing'] ?? null : response.headers.get('server-timing');
      const explain = status === 200 && op === 'db_explain' ? await response.json() as Explain : undefined;
      if (response instanceof Response && !explain) await response.arrayBuffer();
      return { status, header, explain };
    } finally {
      if ('dispose' in response) await response.dispose();
    }
  };
  console.log(`# Page budget · ${new Date().toISOString()} · ${fixture ? 'local fixture (fleet_app)' : origin}`);
  if (ctx) {
    console.log(`Browser: Chromium, 1440×900, dark, ${RTT} ms emulated RTT. Server probes below bypass browser shaping.`);
    if (!fixture) console.log('Production browser routing blocks app writes and disables the HTTP cache.');
    await pageRuns(ctx, origin, fixture);
  }
  await serverRuns(post, fixture);
} finally {
  await browser?.close();
  await fixture?.close();
}
