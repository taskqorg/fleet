// Collect one report from the test2json streams already written by check.sh.
import { createReadStream } from 'node:fs';
import { readFile, readdir, rename, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { createInterface } from 'node:readline';
import { gzipSync } from 'node:zlib';
import { listedGoTests, missingGoTests, type GoTestEvent } from './go-test-cost.ts';

type Interval = { pause?: string; cont?: string };
type Sample = {
  id: number;
  parent?: number;
  name?: string;
  repeat: number;
  group: string;
  start?: string;
  end?: string;
  elapsed?: number;
  outcome?: string;
  pauses?: Interval[];
};

const duration = (start?: string, end?: string) => {
  const seconds = (Date.parse(end ?? '') - Date.parse(start ?? '')) / 1000;
  return Number.isFinite(seconds) && seconds >= 0 ? seconds : undefined;
};

export async function collectGoTests(out: string, runner: string, buildCache: string) {
  const [compileStart, testStart, testEnd] = (await readFile(join(out, 'timing.tsv'), 'utf8')).trim().split('\n');
  let complete = !!testEnd;
  const ran = new Set<string>();
  const streams = [];
  for (const file of (await readdir(out)).filter(f => f.endsWith('.json') && f !== 'cost.json').sort()) {
    const shard = file.slice(0, -5);
    const tests: Sample[] = [], subtests: Sample[] = [];
    const active = new Map<string, Sample>(), repeats = new Map<string, number>();
    let pkg: string | undefined, start: string | undefined, end: string | undefined, elapsed: number | undefined;
    let outcome: string | undefined, cached = false, id = 0;
    for await (const line of createInterface({ input: createReadStream(join(out, file)), crlfDelay: Infinity })) {
      let e: GoTestEvent;
      try {
        e = JSON.parse(line);
      } catch {
        complete = false;
        continue;
      }
      if (!e.Package) continue;
      if (pkg && pkg !== e.Package) throw new Error('A test stream contains multiple packages');
      pkg = e.Package;
      if (!e.Test) {
        if (e.Action === 'start') start = e.Time;
        if (e.Action === 'output' && /^ok\s+\S+\s+\(cached\)/.test(e.Output ?? '')) cached = true;
        if (e.Action === 'pass' || e.Action === 'fail' || e.Action === 'skip') {
          outcome = e.Action;
          end = e.Time;
          elapsed = e.Elapsed;
        }
        continue;
      }
      if (e.Action === 'run') {
        const path = e.Test.split('/');
        let parent: Sample | undefined;
        while (path.length > 1 && !parent) {
          path.pop();
          parent = active.get(path.join('/'));
        }
        const top = !e.Test.includes('/');
        const repeat = top ? (repeats.get(e.Test) ?? 0) + 1 : parent?.repeat ?? 1;
        if (top) {
          repeats.set(e.Test, repeat);
          ran.add(e.Package + ' ' + e.Test);
        }
        const sample: Sample = {
          id: ++id, repeat, start: e.Time,
          group: `serial-${id}`,
          ...(top ? { name: e.Test } : { parent: parent?.id }),
        };
        (top ? tests : subtests).push(sample);
        if (!top && !parent) complete = false;
        if (active.has(e.Test)) complete = false;
        active.set(e.Test, sample);
      }
      const sample = active.get(e.Test);
      if (!sample) continue;
      if (e.Action === 'pause') (sample.pauses ??= []).push({ pause: e.Time });
      if (e.Action === 'cont') {
        const pause = sample.pauses?.at(-1);
        if (pause && !pause.cont) pause.cont = e.Time;
        else (sample.pauses ??= []).push({ cont: e.Time });
        if (sample.name) sample.group = `parallel-${sample.repeat}`;
        else if (sample.parent !== undefined) sample.group = `parallel-parent-${sample.parent}`;
      }
      if (e.Action === 'pass' || e.Action === 'fail' || e.Action === 'skip') {
        sample.outcome = e.Action;
        sample.end = e.Time;
        sample.elapsed = e.Elapsed;
        active.delete(e.Test);
      }
    }
    if (!pkg || !outcome || active.size) complete = false;
    // Serial children inherit the parent's final group. Parallel siblings share their own wave.
    const byId = new Map([...tests, ...subtests].map(sample => [sample.id, sample]));
    for (const sample of subtests) {
      const parent = sample.parent === undefined ? undefined : byId.get(sample.parent);
      if (parent && !sample.group.startsWith('parallel-parent-')) sample.group = parent.group;
    }
    if (pkg) streams.push({ pkg, shard, start, end, elapsed, outcome, cached, tests, subtests });
  }
  return {
    version: 1, state: complete && streams.length && !missingGoTests(listedGoTests(out), ran).length ? 'complete' : 'partial', runner, buildCache,
    compileStart, testStart, testEnd, compile: duration(compileStart, testStart), execution: duration(testStart, testEnd),
    streams,
  };
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const [, , out, runner, cache] = process.argv;
  const report = await collectGoTests(out, runner, cache);
  const file = join(out, 'go-tests-v1.json.gz');
  await writeFile(file + '.tmp', gzipSync(JSON.stringify(report)));
  await rename(file + '.tmp', file);
}
