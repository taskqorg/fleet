// Go test cost (docs/designs/fleet-delivery-pipeline.md#checks-per-change, T-FLT-1241): the package shards, the
// summary of a go test run and the PR comment against the last main run. Node standard library only.
// Usage:
//   node scripts/go-test-cost.ts shards <list file> <n> <out dir> <pkg>   writes <pkg>-shard-<i>.regex (stable hash of
//                                                                    the name); fails unless the shards partition the list
//   node scripts/go-test-cost.ts summary <out dir> <wall s> <budget s> [<compile s>]   reads <out dir>/*.json (go test -json), prints
//                                                                    the failures and per-package seconds, writes cost.json;
//                                                                    fails on a failed test or package, or when a test
//                                                                    listed in <out dir>/<pkg>.list ran in no shard
//   node scripts/go-test-cost.ts comment --pr <cost.json> [--base <cost.json>] [--base-label <text>] [--run <url>] [--out <file>]
//   node scripts/go-test-cost.ts --self-check
// The comment is a report only: a missing input becomes a line of text, never a failure.
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { existsSync, readdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join, relative } from 'node:path';

export type Pkg = { tests: number; pg: number; pure: number; seconds: number; cached: boolean; failed: boolean };
// wall: running the tests, the part the budget limits; compile: building the test binaries before it, no limit
// (owner 2026-12-22). A cost.json from before that has no compile.
export type Cost = { sha: string; wall: number; budget: number; compile?: number; packages: Record<string, Pkg> };

// The helpers that give a test the full app or the test PostgreSQL (docs/designs/fleet-delivery-pipeline.md "Checks per change").
const PG_SEEDS = ['openTestCoordinator', 'cloneTestDB', 'ensureTestPostgres'];

export const shardOf = (name: string, n: number) => createHash('sha256').update(name).digest().readUInt32BE(0) % n;

export function shards(names: string[], n: number): string[][] {
  const out: string[][] = Array.from({ length: n }, () => []);
  for (const name of names) out[shardOf(name, n)].push(name);
  // The union of the shards is the full list, and no name is in two shards.
  const seen = out.flat();
  assert.equal(seen.length, names.length, 'shards: a name is in two shards or none');
  assert.deepEqual([...seen].sort(), [...names].sort(), 'shards: the union differs from the list');
  return out;
}

// Top-level declarations of Go source: from one line starting with `func ` to the next. Line comments and string
// literals are dropped so a helper named only in a comment or a message (the seed list of the S12 design rule) does not
// count.
function funcs(src: string): { name: string; body: string }[] {
  const text = src.replace(/`[^`]*`|"(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)+'|\/\/[^\n]*/g, m => (m.startsWith('/') ? '' : m[0] + m[0]));
  const out: { name: string; body: string }[] = [];
  const re = /^func\s+(?:\([^)]*\)\s*)?([A-Za-z_]\w*)/gm;
  const starts = [...text.matchAll(re)];
  starts.forEach((m, i) => out.push({ name: m[1], body: text.slice(m.index!, starts[i + 1]?.index ?? text.length) }));
  return out;
}

// Per package directory: top-level Test functions, split by whether their file reaches a PG seed through the functions
// of the package's test files (a name match, so a method or a function value counts as a reference).
export function classify(files: Record<string, string>): { tests: number; pg: number; pure: number } {
  const decls = Object.entries(files).map(([file, src]) => ({ file, fns: funcs(src) }));
  const refs = new Map<string, Set<string>>();
  for (const { fns } of decls) for (const f of fns) {
    const words = new Set(f.body.match(/[A-Za-z_]\w*/g) ?? []);
    words.delete(f.name);
    refs.set(f.name, new Set([...(refs.get(f.name) ?? []), ...words]));
  }
  const reach = new Set(PG_SEEDS);
  for (let grew = true; grew;) {
    grew = false;
    for (const [name, words] of refs) if (!reach.has(name) && [...words].some(w => reach.has(w))) { reach.add(name); grew = true; }
  }
  let pg = 0, pure = 0;
  for (const { fns } of decls) {
    const tests = fns.filter(f => /^Test[A-Z0-9_]/.test(f.name) && /^func\s+Test\w*\(\s*\w+\s+\*testing\.T\s*\)/.test(f.body)).length;
    if (fns.some(f => reach.has(f.name))) pg += tests; else pure += tests;
  }
  return { tests: pg + pure, pg, pure };
}

function testFiles(goDir: string): Map<string, Record<string, string>> {
  const out = new Map<string, Record<string, string>>();
  const walk = (dir: string) => {
    for (const e of readdirSync(dir, { withFileTypes: true })) {
      const p = join(dir, e.name);
      if (e.isDirectory()) { if (!e.name.startsWith('.') && e.name !== 'testdata' && e.name !== 'bin') walk(p); continue; }
      if (!e.name.endsWith('_test.go')) continue;
      const pkg = 'fleet' + (relative(goDir, dir) ? '/' + relative(goDir, dir) : '');
      out.set(pkg, { ...(out.get(pkg) ?? {}), [e.name]: readFileSync(p, 'utf8') });
    }
  };
  walk(goDir);
  return out;
}

type Event = { Action: string; Package?: string; Test?: string; Elapsed?: number; Output?: string };

// listed: per package (fleet/<pkg>), the top-level tests its shards must run.
export function summarize(events: Event[], listed: Map<string, string[]>) {
  const pkgs = new Map<string, { seconds: number; cached: boolean; failed: boolean }>();
  const output = new Map<string, string[]>(), failedTests: string[] = [], ran = new Set<string>();
  for (const e of events) {
    if (!e.Package) continue;
    const key = e.Package + (e.Test ? ' ' + e.Test : '');
    if (e.Action === 'output') output.set(key, [...(output.get(key) ?? []), e.Output ?? '']);
    if (e.Action === 'run' && e.Test && !e.Test.includes('/')) ran.add(e.Package + ' ' + e.Test);
    if (e.Test && e.Action === 'fail') failedTests.push(key);
    if (!e.Test && ['pass', 'fail', 'skip'].includes(e.Action)) {
      const p = pkgs.get(e.Package) ?? { seconds: 0, cached: false, failed: false };
      p.seconds += e.Elapsed ?? 0;
      p.failed ||= e.Action === 'fail';
      p.cached ||= (output.get(e.Package) ?? []).some(l => l.includes('(cached)'));
      pkgs.set(e.Package, p);
    }
  }
  const missing = [...listed].flatMap(([pkg, names]) => names.filter(n => !ran.has(pkg + ' ' + n)).map(n => pkg + ' ' + n));
  return { pkgs, output, failedTests, missing, ran };
}

function summaryCmd(out: string, wall: number, budget: number, compile?: number): number {
  const events: Event[] = [];
  for (const f of readdirSync(out).filter(f => f.endsWith('.json') && f !== 'cost.json').sort())
    for (const line of readFileSync(join(out, f), 'utf8').split('\n')) {
      if (!line.startsWith('{')) { if (line.trim()) console.log(`${f}: ${line}`); continue; }
      let e: Event;
      try { e = JSON.parse(line); } catch { console.log(`${f}: ${line}`); continue; }
      // A compile error has no package event of its own: print the compiler output as it comes.
      if (e.Action === 'build-output') process.stdout.write(e.Output ?? '');
      events.push(e);
    }
  const listed = new Map(readdirSync(out).filter(f => f.endsWith('.list')).sort()
    .map(f => ['fleet/' + f.slice(0, -'.list'.length), readFileSync(join(out, f), 'utf8').split('\n').filter(Boolean)]));
  const { pkgs, output, failedTests, missing, ran } = summarize(events, listed);
  for (const t of failedTests) {
    const lines = output.get(t) ?? [];
    // A failed parent repeats its subtests' output; print the innermost failures in full and parents briefly.
    console.log(`--- FAIL ${t}\n${lines.join('').trimEnd()}\n`);
  }
  for (const [p, s] of pkgs) if (s.failed && !failedTests.some(t => t.startsWith(p + ' ')))
    console.log(`--- FAIL ${p} (package)\n${(output.get(p) ?? []).join('').trimEnd()}\n`);
  if (missing.length) console.log(`check: ${missing.length} listed tests ran in no shard: ${missing.slice(0, 20).join(', ')}`);
  const counts = testFiles(join(process.cwd(), 'go'));
  const packages: Record<string, Pkg> = {};
  for (const name of new Set([...pkgs.keys(), ...counts.keys()])) {
    const c = counts.has(name) ? classify(counts.get(name)!) : { tests: 0, pg: 0, pure: 0 };
    const s = pkgs.get(name) ?? { seconds: 0, cached: false, failed: false };
    if (!c.tests && !pkgs.has(name)) continue;
    packages[name] = { ...c, seconds: Math.round(s.seconds * 10) / 10, cached: s.cached, failed: s.failed };
  }
  for (const [name, p] of Object.entries(packages).sort((a, b) => b[1].seconds - a[1].seconds))
    if (pkgs.has(name)) console.log(`${p.failed ? 'FAIL' : 'ok  '} ${name} ${p.seconds} s${p.cached ? ' (cached)' : ''} · ${p.tests} tests, ${p.pg} PG`);
  const ranBy = new Map<string, number>();
  for (const k of ran) { const p = k.split(' ')[0]; ranBy.set(p, (ranBy.get(p) ?? 0) + 1); }
  console.log(`check: ${ran.size} top-level tests ran: ${[...ranBy].sort().map(([p, n]) => `${p} ${n}`).join(', ')}`);
  const cost: Cost = { sha: process.env.GITHUB_SHA ?? '', wall, budget, ...(compile === undefined ? {} : { compile }), packages };
  writeFileSync(join(out, 'cost.json'), JSON.stringify(cost, null, 1) + '\n');
  return failedTests.length || missing.length || [...pkgs.values()].some(p => p.failed) || !pkgs.size ? 1 : 0;
}

const signed = (n: number, digits = 0) => (n > 0 ? '+' : n < 0 ? '−' : '±') + Math.abs(n).toFixed(digits);

export function comment(pr: Cost, base: Cost | null, baseLabel: string, run: string): string {
  const marker = '<!-- fleet-test-cost -->';
  const head = `${marker}\n**Go test cost** · report only, never a gate ([checks per change](https://github.com/taskqorg/fleet/blob/main/docs/designs/fleet-delivery-pipeline.md#checks-per-change))`;
  const compile = (c: Cost) => c.compile === undefined ? '' : `, compile ${c.compile} s`;
  const wall = `Running the Go tests took ${pr.wall} s of the ${pr.budget} s budget${pr.compile === undefined ? '' : `; compiling the test binaries took ${pr.compile} s (no limit)`}${base ? ` (main: run ${base.wall} s${compile(base)})` : ''}${run ? ` · [run](${run})` : ''}.`;
  const rows: string[] = [];
  const names = new Set([...Object.keys(pr.packages), ...Object.keys(base?.packages ?? {})]);
  const zero: Pkg = { tests: 0, pg: 0, pure: 0, seconds: 0, cached: false, failed: false };
  const total = { pg: 0, pure: 0, dpg: 0, dpure: 0, s: 0, ds: 0 };
  const sorted = [...names].sort((a, b) => (pr.packages[b]?.seconds ?? 0) - (pr.packages[a]?.seconds ?? 0) || a.localeCompare(b));
  for (const name of sorted) {
    const p = pr.packages[name] ?? zero, b = base?.packages[name] ?? zero;
    const dpg = p.pg - b.pg, dpure = p.pure - b.pure, ds = p.seconds - b.seconds;
    total.pg += p.pg; total.pure += p.pure; total.dpg += dpg; total.dpure += dpure; total.s += p.seconds; total.ds += ds;
    if (!p.tests && !b.tests && !p.seconds) continue;
    const secs = p.cached ? 'cached' : `${p.seconds.toFixed(1)}`;
    const dsecs = !base || p.cached || b.cached ? '' : signed(ds, 1);
    rows.push(`| \`${name}\` | ${p.pg} | ${base ? signed(dpg) : ''} | ${p.pure} | ${base ? signed(dpure) : ''} | ${secs} | ${dsecs} |`);
  }
  const changed = base && (total.dpg || total.dpure) ? `This PR changes the top-level tests by ${signed(total.dpg)} PG and ${signed(total.dpure)} pure.` : base ? 'This PR adds or removes no top-level test.' : '';
  return [head, '', `Against ${base ? baseLabel : `nothing: ${baseLabel}`}. ${wall} ${changed}`.trim(), '',
    'PG: the test file reaches `openTestCoordinator`, `cloneTestDB` or `ensureTestPostgres`. Seconds: the package time from `go test -json` (fleet/coordinator and fleet/executor: the sum of their shards).', '',
    '<details><summary>Per package</summary>', '',
    '| Package | PG tests | Δ | Pure tests | Δ | Seconds | Δ |', '|---|--:|--:|--:|--:|--:|--:|', ...rows,
    `| **all** | ${total.pg} | ${base ? signed(total.dpg) : ''} | ${total.pure} | ${base ? signed(total.dpure) : ''} | ${total.s.toFixed(1)} | ${base ? signed(total.ds, 1) : ''} |`,
    '', '</details>', ''].join('\n');
}

function selfCheck() {
  const names = Array.from({ length: 200 }, (_, i) => `TestN${i}`);
  const s = shards(names, 4);
  assert.equal(s.length, 4);
  assert.ok(s.every(x => x.length > 20), 'shards are roughly balanced');
  assert.equal(shardOf('TestA', 4), shardOf('TestA', 4));
  const c = classify({
    'a_test.go': 'func helper(t *testing.T) { openTestCoordinator(t) }\nfunc TestA(t *testing.T) { helper(t) }\nfunc TestB(t *testing.T) {}\n',
    'b_test.go': '// openTestCoordinator is not used here\nfunc TestC(t *testing.T) { x := 1; _ = x }\n',
    'c_test.go': 'func TestD(t *testing.T) { helper(t) }\nfunc TestMain(m *testing.M) {}\n',
  });
  assert.deepEqual(c, { tests: 4, pg: 3, pure: 1 });
  const ev: Event[] = [
    { Action: 'run', Package: 'fleet/coordinator', Test: 'TestA' }, { Action: 'run', Package: 'fleet/coordinator', Test: 'TestA/x' },
    { Action: 'pass', Package: 'fleet/coordinator', Elapsed: 2 }, { Action: 'pass', Package: 'fleet/coordinator', Elapsed: 3 },
    { Action: 'output', Package: 'fleet/x', Output: 'ok  \tfleet/x\t(cached)\n' }, { Action: 'pass', Package: 'fleet/x', Elapsed: 0 },
  ];
  const r = summarize(ev, new Map([['fleet/coordinator', ['TestA', 'TestB']]]));
  assert.equal(r.pkgs.get('fleet/coordinator')!.seconds, 5);
  assert.ok(r.pkgs.get('fleet/x')!.cached);
  assert.deepEqual(r.missing, ['fleet/coordinator TestB']);
  const pkg = (pg: number, pure: number, seconds: number): Pkg => ({ tests: pg + pure, pg, pure, seconds, cached: false, failed: false });
  const md = comment({ sha: 'b', wall: 70, budget: 60, packages: { 'fleet/coordinator': pkg(9, 5, 50) } },
    { sha: 'a', wall: 80, budget: 60, packages: { 'fleet/coordinator': pkg(10, 4, 60) } }, 'main `a`', '');
  assert.match(md, /^<!-- fleet-test-cost -->/);
  assert.match(md, /\| `fleet\/coordinator` \| 9 \| −1 \| 5 \| \+1 \| 50\.0 \| −10\.0 \|/);
  assert.match(md, /−1 PG and \+1 pure/);
  assert.match(comment({ sha: 'b', wall: 1, budget: 60, packages: {} }, null, 'no artifact', ''), /Against nothing: no artifact/);
  assert.match(comment({ sha: 'b', wall: 30, budget: 45, compile: 50, packages: {} }, { sha: 'a', wall: 31, budget: 45, compile: 8, packages: {} }, 'main', ''),
    /took 30 s of the 45 s budget; compiling the test binaries took 50 s \(no limit\) \(main: run 31 s, compile 8 s\)/);
  console.log('go-test-cost self-check: ok');
}

function arg(argv: string[], name: string) { const i = argv.indexOf(name); return i >= 0 ? argv[i + 1] : undefined; }
function readCost(path: string | undefined): Cost | null {
  if (!path || !existsSync(path)) return null;
  try { return JSON.parse(readFileSync(path, 'utf8')); } catch { return null; }
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const argv = process.argv.slice(2);
  const [cmd] = argv;
  if (cmd === '--self-check') selfCheck();
  else if (cmd === 'shards') {
    const [, list, n, out, pkg] = argv;
    const names = readFileSync(list, 'utf8').split('\n').filter(Boolean);
    if (!names.length || !pkg) { console.error('go-test-cost shards: empty test list or no package'); process.exit(1); }
    shards(names, Number(n)).forEach((s, i) => writeFileSync(join(out, `${pkg}-shard-${i}.regex`), s.length ? `^(${s.join('|')})$` : '^$'));
  } else if (cmd === 'summary') process.exit(summaryCmd(argv[1], Number(argv[2]), Number(argv[3]), argv[4] === undefined ? undefined : Number(argv[4])));
  else if (cmd === 'comment') {
    const pr = readCost(arg(argv, '--pr'));
    const run = arg(argv, '--run') ?? '';
    const body = pr ? comment(pr, readCost(arg(argv, '--base')), arg(argv, '--base-label') ?? 'main', run)
      : `<!-- fleet-test-cost -->\n**Go test cost** · not produced: the go job left no cost.json${run ? ` ([run](${run}))` : ''}.\n`;
    const out = arg(argv, '--out');
    if (out) writeFileSync(out, body); else process.stdout.write(body);
  } else { console.error('usage: see the header of scripts/go-test-cost.ts'); process.exit(64); }
}
