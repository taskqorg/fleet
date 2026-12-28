// Offline observation of queue decisions (FLT-138 PILOT): a blind slice of an anonymized export, then recommendations and
// later facts compared by original obligation. Reads files only; changes nothing. Schema and rules: scripts/queue-value.md.
// Usage: node scripts/queue-value.ts blind <export.json> --at <time>
//        node scripts/queue-value.ts compare <export.json> [--rec <recommendations.json>]... [--pilot --min-cases <n>]
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

export const ACTIONS = ['continue', 'change_approach', 'merge', 'defer', 'stop', 'discuss'] as const;
const COVERAGE = ['obligations', 'attempts', 'changes', 'reviews', 'questions'] as const;
const HOUR = 3_600_000;

type Ev = { case: string; type: string; at: string; recordedAt: string; [k: string]: any };
export type Export = { schema: 1; coverage: { from: string; to: string; complete: string[] }; cases: { id: string; stratum: string }[]; events: Ev[] };
export type Rec = { case: string; action: string; responsible?: string; source?: string; continueWhen?: string; minutes: number | null; dispositions?: Record<string, 'stays' | { to: string; as?: string } | { decision: string }> };
export type Batch = { schema: 1; sliceAt: string; sliceSha256: string; reviewer: string; recommendations: Rec[] };

const fail = (m: string): never => { throw Error(m); };
// Every string of an input is a short token, so names, addresses and task text cannot travel in an export.
const token = (v: unknown, what: string) => typeof v === 'string' && /^[A-Za-z0-9._:+-]{1,80}$/.test(v) ? v : fail(`${what}: expected an ID token (A-Z a-z 0-9 . _ : + -), up to 80 characters`);
const time = (v: unknown, what: string) => typeof v === 'string' && /^\d{4}-\d\d-\d\dT\d\d:\d\d(:\d\d(\.\d+)?)?(Z|[+-]\d\d:\d\d)$/.test(v) && !Number.isNaN(Date.parse(v)) ? Date.parse(v) : fail(`${what}: expected a time with a zone`);
const minutes = (v: unknown, what: string) => v === null || (typeof v === 'number' && Number.isFinite(v) && v >= 0) ? v : fail(`${what}: expected minutes or null`);
const only = (o: any, keys: string[], what: string) => { if (!o || typeof o !== 'object' || Array.isArray(o)) fail(`${what}: expected an object`); for (const k of Object.keys(o)) if (!keys.includes(k)) fail(`${what}: unknown field ${k}`); };
const list = (v: unknown, what: string): any[] => Array.isArray(v) ? v : fail(`${what}: expected a list`);
const oneOf = (v: unknown, all: readonly string[], what: string) => all.includes(v as string) ? v : fail(`${what}: expected one of ${all.join(', ')}`);

const FIELDS: Record<string, Record<string, (v: any, what: string) => unknown>> = {
  obligation: { obligation: token },
  group: { group: (v, w) => oneOf(v, ['pilot', 'control'], w) },
  screen: { result: (v, w) => oneOf(v, ['accepted', 'rejected'], w) },
  attempt_start: { attempt: token, input: (v, w) => v === null || token(v, w) },
  attempt_end: { attempt: token, progress: (v, w) => typeof v === 'boolean' || fail(`${w}: expected true or false`) },
  proof: { obligation: token, ref: token },
  transfer: { obligation: token, to: token, as: (v, w) => v === undefined || token(v, w) },
  waive: { obligation: token, decision: token },
  action: { action: (v, w) => oneOf(v, ACTIONS, w), responsible: (v, w) => v === undefined || token(v, w), source: (v, w) => v === undefined || token(v, w), continueWhen: (v, w) => v === undefined || token(v, w) },
  cancel: {},
  change: { change: token },
  review: { seen: (v, w) => list(v, w).map(x => token(x, w)), minutes },
  question: { minutes },
};

export function parseExport(v: any): Export {
  only(v, ['schema', 'coverage', 'cases', 'events'], 'export');
  if (v.schema !== 1) fail('export: schema must be 1');
  only(v.coverage, ['from', 'to', 'complete'], 'coverage');
  const from = time(v.coverage.from, 'coverage.from'), to = time(v.coverage.to, 'coverage.to');
  if (to < from) fail('coverage: to is before from');
  for (const k of list(v.coverage.complete, 'coverage.complete')) oneOf(k, COVERAGE, 'coverage.complete');
  const cases = new Set<string>();
  for (const c of list(v.cases, 'cases')) {
    only(c, ['id', 'stratum'], 'case'); token(c.id, 'case.id'); token(c.stratum, 'case.stratum');
    if (cases.has(c.id)) fail(`case ${c.id} is listed twice`); cases.add(c.id);
  }
  const owner = new Map<string, string>(), attempts = new Map<string, { case: string; at: number }>(), ended = new Set<string>(), changes = new Map<string, string>();
  const events = list(v.events, 'events');
  events.forEach((e, i) => {
    const w = `events[${i}]`, fields = Object.hasOwn(FIELDS, e?.type) ? FIELDS[e.type] : fail(`${w}: unknown type`);
    only(e, ['case', 'type', 'at', 'recordedAt', ...Object.keys(fields)], w);
    if (!cases.has(e.case)) fail(`${w}: case is not in cases`);
    const at = time(e.at, `${w}.at`), recorded = time(e.recordedAt, `${w}.recordedAt`);
    if (recorded < at) fail(`${w}: recordedAt is before at`);
    if (recorded > to) fail(`${w}: recorded after coverage.to`);
    for (const [k, check] of Object.entries(fields)) check(e[k], `${w}.${k}`);
    if (e.type === 'obligation') { if (owner.has(e.obligation)) fail(`${w}: obligation ${e.obligation} is declared twice`); owner.set(e.obligation, e.case); }
    if (e.type === 'attempt_start') { if (attempts.has(e.attempt)) fail(`${w}: attempt ${e.attempt} starts twice`); attempts.set(e.attempt, { case: e.case, at }); }
    if (e.type === 'change') { if (changes.has(e.change)) fail(`${w}: change ${e.change} is listed twice`); changes.set(e.change, e.case); }
  });
  events.forEach((e, i) => {
    const w = `events[${i}]`;
    for (const o of [['proof', 'transfer', 'waive'].includes(e.type) ? e.obligation : undefined, e.type === 'transfer' ? e.as : undefined])
      if (o !== undefined && !owner.has(o)) fail(`${w}: obligation ${o} is not declared`);
    if (e.type === 'transfer' && !cases.has(e.to)) fail(`${w}: successor ${e.to} is not in cases`);
    if (e.type === 'attempt_end') {
      const start = attempts.get(e.attempt);
      if (start === undefined || start.case !== e.case || Date.parse(e.at) < start.at || ended.has(e.attempt)) fail(`${w}: attempt ${e.attempt} has no single earlier start`);
      ended.add(e.attempt);
    }
    if (e.type === 'review') for (const c of e.seen) if (changes.get(c) !== e.case) fail(`${w}: change ${c} is not a change of this case`);
  });
  return v as Export;
}

const canonical = (v: any): string => Array.isArray(v) ? `[${v.map(canonical).join(',')}]`
  : v && typeof v === 'object' ? `{${Object.keys(v).sort().map(k => `${JSON.stringify(k)}:${canonical(v[k])}`).join(',')}}` : JSON.stringify(v);
// At one time the later record, then the later line of the export, counts as the later fact.
const ordered = (events: Ev[]) => [...events].sort((a, b) => Date.parse(a.at) - Date.parse(b.at) || Date.parse(a.recordedAt) - Date.parse(b.recordedAt));

// What a reviewer may see: facts already recorded at the cut, without the pilot or control assignment.
export function blind(ex: Export, at: string) {
  const cut = time(at, '--at');
  if (cut > Date.parse(ex.coverage.to)) fail('--at is after coverage.to');
  // Sorted by content at one time, so that the hash does not depend on the order of the export's lines.
  const events = ordered(ex.events.filter(e => e.type !== 'group' && Date.parse(e.recordedAt) <= cut).sort((a, b) => canonical(a) < canonical(b) ? -1 : 1));
  const seen = new Set(events.map(e => e.case));
  return { schema: 1, sliceAt: at, cases: ex.cases.filter(c => seen.has(c.id)).sort((a, b) => a.id < b.id ? -1 : 1), events };
}
export const sliceSha = (slice: unknown) => createHash('sha256').update(canonical(slice)).digest('hex');

// What the reviewer gets: the slice, its hash, and the cases to advise (the pilot's when groups are assigned, else all).
export function handout(ex: Export, at: string) {
  const slice = blind(ex, at), known = ex.events.filter(e => e.type === 'group' && Date.parse(e.recordedAt) <= Date.parse(at));
  const first = new Map<string, string>();
  for (const e of ordered(known)) if (!first.has(e.case)) first.set(e.case, e.group);
  return { ...slice, sliceSha256: sliceSha(slice), recommendFor: slice.cases.map(c => c.id).filter(id => !first.size || first.get(id) === 'pilot') };
}

type Obligation = { id: string; declaredBy: string; holder: string; openedAt: number; state: 'proven' | 'waived' | 'open' | 'lost'; provenAt?: number; why?: string };

// The one owner of "what happened to an obligation". Cancellation, stop, merge and rejection are never a result: an
// obligation left on such a case is lost until a proof, an owner decision (waive) or a successor holds it.
export function obligations(events: Ev[]): Map<string, Obligation> {
  const out = new Map<string, Obligation>(), covered = new Map<string, { as: string; at: number }>(), sorted = ordered(events);
  for (const e of sorted) if (e.type === 'obligation') out.set(e.obligation, { id: e.obligation, declaredBy: e.case, holder: e.case, openedAt: Date.parse(e.at), state: 'open' });
  const closed = new Map<string, Ev>(), left = new Map<string, string>();
  for (const e of sorted) {
    const o = out.get(e.obligation);
    if (e.type === 'transfer' && o) { o.holder = e.to; if (e.as) covered.set(o.id, { as: e.as, at: Date.parse(e.at) }); else covered.delete(o.id); }
    if (e.type === 'proof' && o && o.state !== 'proven') { o.state = 'proven'; o.provenAt = Date.parse(e.at); }
    if (e.type === 'waive' && o && o.state !== 'proven') o.state = 'waived';
    // A question about a case does not resume it, so it never replaces what was done before.
    if (e.type === 'action' && e.action !== 'discuss') { closed.set(e.case, e); if (['continue', 'change_approach'].includes(e.action)) left.delete(e.case); }
    if (e.type === 'cancel') left.set(e.case, 'cancelled');
    if (e.type === 'screen') { if (e.result === 'rejected') left.set(e.case, 'screened out'); else left.delete(e.case); }
  }
  const settle = (o: Obligation, path: Set<string>): Obligation => {
    if (o.state !== 'open') return o;
    const cover = covered.get(o.id);
    if (cover) {
      const { as } = cover, t = out.get(as);
      if (!t || path.has(as)) return { ...o, state: 'lost', why: 'covering obligations form a loop or are missing' };
      const r = settle(t, new Set([...path, o.id]));
      return { ...o, state: r.state, provenAt: r.provenAt === undefined ? undefined : Math.max(r.provenAt, o.openedAt, cover.at), why: r.why };
    }
    const a = closed.get(o.holder), lost = (why: string): Obligation => ({ ...o, state: 'lost', why });
    if (left.has(o.holder)) return lost(left.get(o.holder)!);
    if (a?.action === 'stop' || a?.action === 'merge') return lost(`left on a case after ${a.action}`);
    if (a?.action === 'defer' && !(a.responsible && a.source && a.continueWhen)) return lost('deferred without responsible, source and condition');
    return o;
  };
  return new Map([...out].map(([id, o]) => [id, settle(o, new Set([id]))]));
}

// Changes nobody had seen by the next review that names them: the lag and the runs started meanwhile are their price.
function changeCost(events: Ev[], from: number, to: number) {
  return events.filter(e => e.type === 'change' && Date.parse(e.at) >= from).map(c => {
    const at = Date.parse(c.at);
    const seen = events.filter(e => e.type === 'review' && e.case === c.case && e.seen.includes(c.change)).map(e => Date.parse(e.at)).filter(t => t >= at);
    const until = seen.length ? Math.min(...seen) : to;
    return { case: c.case, change: c.change, missed: !seen.length, lagHours: (until - at) / HOUR,
      blindAttempts: events.filter(e => e.type === 'attempt_start' && e.case === c.case && Date.parse(e.at) >= at && Date.parse(e.at) < until).length };
  });
}

// Repeats of an input that already ended without progress. A repeat that later succeeds is not useless; an unfinished one
// widens the bound; an unknown input makes the figure unknown.
function uselessRepeats(events: Ev[], from: number) {
  const ends = new Map(events.filter(e => e.type === 'attempt_end').map(e => [e.attempt, e]));
  const starts = ordered(events.filter(e => e.type === 'attempt_start'));
  let low = 0, high = 0, unknown = 0;
  for (const s of starts.filter(e => Date.parse(e.at) >= from)) {
    if (s.input === null) { unknown++; continue; }
    const failedBefore = starts.some(p => { const end = ends.get(p.attempt); return p !== s && p.case === s.case && p.input === s.input && end && !end.progress && Date.parse(end.at) <= Date.parse(s.at); });
    if (!failedBefore) continue;
    const end = ends.get(s.attempt);
    if (!end) high++; else if (!end.progress) { low++; high++; }
  }
  return { low, high, unknown };
}

// Kaplan-Meier restricted mean up to the horizon: open obligations count for the time observed, never as finished.
function restrictedMean(rows: { hours: number; proven: boolean }[], horizon: number) {
  let area = 0, alive = 1, last = 0;
  for (const t of [...new Set(rows.filter(r => r.proven && r.hours <= horizon).map(r => r.hours))].sort((a, b) => a - b)) {
    area += alive * (t - last);
    alive *= 1 - rows.filter(r => r.proven && r.hours === t).length / rows.filter(r => r.hours >= t).length;
    last = t;
  }
  return area + alive * (horizon - last);
}

// Obligations already proven, waived or lost at the window start and still so: no group could change them.
function settledBefore(events: Ev[], from: number) {
  const final = obligations(events);
  return new Set([...obligations(events.filter(e => Date.parse(e.at) < from)).values()].filter(o => o.state !== 'open' && final.get(o.id)!.state === o.state).map(o => o.id));
}

type Arm = 'pilot' | 'control';
const METRICS = ['uselessLow', 'uselessHigh', 'waitHours', 'reviewMinutes', 'ownerQuestions', 'ownerMinutes', 'missedChanges', 'provenShare'] as const;
type Figures = Record<typeof METRICS[number], number | null>;

// Per original obligation, standardised over the strata that both groups have.
function compareArms(ex: Export, recs: ReturnType<typeof recommendations>, skip: Set<string>) {
  const from = Date.parse(ex.coverage.from), to = Date.parse(ex.coverage.to);
  const group = new Map<string, Arm>();
  for (const e of ordered(ex.events)) if (e.type === 'group' && !group.has(e.case)) group.set(e.case, e.group);
  const settled = settledBefore(ex.events, from);
  const all = [...obligations(ex.events).values()].filter(o => !settled.has(o.id));
  const rows = all.map(o => ({ o, arm: group.get(o.declaredBy), stratum: ex.cases.find(c => c.id === o.declaredBy)!.stratum,
    // hours to the proof or to the window end; possible is how long the window could have watched it
    hours: ((o.state === 'proven' ? o.provenAt! : to) - Math.max(o.openedAt, from)) / HOUR, possible: (to - Math.max(o.openedAt, from)) / HOUR })).filter(r => r.arm && !skip.has(r.o.declaredBy));
  const arms: Arm[] = ['pilot', 'control'];
  const strata = [...new Set(rows.map(r => r.stratum))].filter(s => arms.every(a => rows.some(r => r.stratum === s && r.arm === a))).sort();
  const compared = rows.filter(r => strata.includes(r.stratum));
  const horizon = strata.length ? Math.min(...arms.map(a => Math.max(...compared.filter(r => r.arm === a).map(r => r.possible)))) : 0;
  const changes = changeCost(ex.events, from, to);
  const figures = (arm: Arm) => {
    const total: Record<string, number | null> = Object.fromEntries(METRICS.map(m => [m, strata.length ? 0 : null]));
    let unknownInputs = 0;
    for (const s of strata) {
      const own = compared.filter(r => r.arm === arm && r.stratum === s), weight = compared.filter(r => r.stratum === s).length / compared.length;
      const ids = new Set(ex.cases.filter(c => c.stratum === s && group.get(c.id) === arm && !skip.has(c.id)).map(c => c.id));
      const events = ex.events.filter(e => ids.has(e.case)), inWindow = events.filter(e => Date.parse(e.at) >= from);
      const sum = (type: string) => inWindow.filter(e => e.type === type).reduce<number | null>((n, e) => n === null || e.minutes === null ? null : n + e.minutes, 0);
      const useless = uselessRepeats(events, from), n = own.length;
      unknownInputs += useless.unknown;
      const question = sum('question');
      // The time spent on recommendations is a cost of the pilot's review, on top of the ordinary reviews of the export.
      const review = recs.filter(r => arm === 'pilot' && ids.has(r.case) && Date.parse(r.sliceAt) >= from)
        .reduce<number | null>((n, r) => n === null || r.minutes === null ? null : n + r.minutes, sum('review'));
      const value: Figures = {
        uselessLow: useless.low / n, uselessHigh: useless.high / n,
        // a lost or waived obligation never finishes: it waits for the whole horizon
        waitHours: restrictedMean(own.map(r => ({ hours: r.o.state === 'proven' || r.o.state === 'open' ? r.hours : horizon, proven: r.o.state === 'proven' })), horizon),
        reviewMinutes: review === null ? null : review / n,
        ownerQuestions: inWindow.filter(e => e.type === 'question').length / n,
        ownerMinutes: question === null ? null : question / n,
        missedChanges: changes.filter(c => c.missed && ids.has(c.case)).length / n,
        provenShare: own.filter(r => r.o.state === 'proven').length / n,
      };
      for (const m of METRICS) total[m] = total[m] === null || value[m] === null ? null : total[m]! + weight * value[m]!;
    }
    // Only cases that bring an obligation into the comparison count towards the minimum sample.
    const own = compared.filter(r => r.arm === arm);
    return { cases: new Set(own.map(r => r.o.declaredBy)).size, obligations: own.length, unknownInputs, ...(total as Figures) };
  };
  return { strata, horizonHours: horizon, pilot: figures('pilot'), control: figures('control') };
}

// Smaller is better, and an improvement must hold against the least favourable reading of unfinished repeats.
function judge(r: ReturnType<typeof compareArms>) {
  const { pilot: p, control: c } = r, worse: string[] = [];
  const need = (ok: boolean, what: string) => { if (!ok) worse.push(what); };
  const eps = 1e-9;
  need(p.uselessHigh! < c.uselessLow! - eps, 'useless repeats not lower');
  need(p.waitHours! < c.waitHours! - eps, 'wait not lower');
  need(p.reviewMinutes! < c.reviewMinutes! - eps, 'review effort not lower');
  need(p.ownerQuestions! <= c.ownerQuestions! + eps && p.ownerMinutes! <= c.ownerMinutes! + eps, 'owner load higher');
  need(p.missedChanges! <= c.missedChanges! + eps, 'more missed changes');
  need(p.provenShare! >= c.provenShare! - eps, 'fewer proven obligations');
  return worse;
}

function recommendations(ex: Export, batches: any[]) {
  const to = Date.parse(ex.coverage.to), final = obligations(ex.events), done = new Set<string>();
  return batches.flatMap((b: Batch) => {
    only(b, ['schema', 'sliceAt', 'sliceSha256', 'reviewer', 'recommendations'], 'recommendations file');
    if (b.schema !== 1) fail('recommendations: schema must be 1');
    token(b.reviewer, 'reviewer');
    const slice = blind(ex, b.sliceAt), cut = Date.parse(b.sliceAt);
    if (sliceSha(slice) !== b.sliceSha256) fail(`recommendations at ${b.sliceAt}: the slice hash differs, so they were not made on this export's blind slice`);
    const known = ex.events.filter(e => Date.parse(e.recordedAt) <= cut), before = [...obligations(known).values()];
    // Not yet proven or waived: a lost one can still be taken up again, so stopping its case is judged too.
    const unsettled = (id: string) => before.filter(o => o.holder === id && (o.state === 'open' || o.state === 'lost'));
    const items: Rec[] = list(b.recommendations, 'recommendations');
    // What the whole file would do, as events at the cut: obligations() stays the one owner of what is then lost.
    const advice: Ev[] = [];
    for (const r of items) {
      only(r, ['case', 'action', 'responsible', 'source', 'continueWhen', 'minutes', 'dispositions'], 'recommendation');
      oneOf(r.action, ACTIONS, 'action');
      const event = (type: string, more: object) => advice.push({ case: r.case, type, at: b.sliceAt, recordedAt: b.sliceAt, ...more });
      for (const [id, m] of Object.entries(r.dispositions ?? {})) {
        if (m === 'stays') continue;
        if (m && typeof m === 'object' && 'to' in m) { only(m, ['to', 'as'], 'disposition'); token(m.to, 'disposition.to'); if (m.as !== undefined) token(m.as, 'disposition.as'); event('transfer', { obligation: id, to: m.to, as: m.as }); }
        else { only(m, ['decision'], 'disposition'); event('waive', { obligation: id, decision: token((m as any).decision, 'disposition.decision') }); }
      }
      event('action', { action: r.action, responsible: r.responsible, source: r.source, continueWhen: r.continueWhen });
    }
    const after = obligations([...known, ...advice]);
    return items.map((r: Rec) => {
      if (!slice.cases.some(c => c.id === r.case)) fail(`recommendation for ${r.case}: the case is not in the slice`);
      if (done.has(`${cut} ${r.case}`)) fail(`recommendation for ${r.case}: two for one slice time`);
      done.add(`${cut} ${r.case}`);
      minutes(r.minutes, 'minutes');
      for (const k of ['responsible', 'source', 'continueWhen'] as const) if (r[k] !== undefined) token(r[k], k);
      const open = unsettled(r.case);
      const moves = r.dispositions ?? {}, gaps: string[] = [];
      for (const [id, m] of Object.entries(moves)) {
        if (!open.some(o => o.id === id)) fail(`recommendation for ${r.case}: ${id} is not an unsettled obligation of the case at the cut`);
        if (m !== 'stays' && 'to' in m && (!slice.cases.some(c => c.id === m.to) || m.to === r.case || (m.as !== undefined && !before.some(o => o.id === m.as && o.id !== id)))) gaps.push(`${id}: successor or covering obligation is not visible in the slice`);
      }
      const closes = r.action === 'stop' || r.action === 'merge';
      for (const o of open) if ((closes || (moves[o.id] && moves[o.id] !== 'stays')) && after.get(o.id)!.state === 'lost') gaps.push(`${o.id}: no successor or decision keeps it`);
      if (r.action === 'merge' && open.length && !Object.values(moves).some(m => m !== 'stays' && 'to' in m)) gaps.push('merge names no successor');
      if (r.action === 'defer' && !(r.responsible && r.source && r.continueWhen)) gaps.push('defer lacks responsible, source or condition');
      const performed = ordered(ex.events).find(e => e.type === 'action' && e.case === r.case && Date.parse(e.at) > cut)?.action ?? null;
      const outcomes = open.map(o => { const f = final.get(o.id)!; return { obligation: o.id, state: f.state, hoursAfterCut: ((f.provenAt ?? to) - cut) / HOUR, onSameCase: f.holder === r.case, ...(f.why ? { why: f.why } : {}) }; });
      // Proof that arrived on the same case after the cut: stop or merge would have thrown it away, defer delayed it.
      const laterSuccess = ['stop', 'merge', 'defer'].includes(r.action) ? outcomes.filter(o => o.state === 'proven' && o.onSameCase).map(o => o.obligation) : [];
      return { case: r.case, sliceAt: b.sliceAt, reviewer: b.reviewer, recommended: r.action, performed, followed: performed === r.action, minutes: r.minutes, gaps, laterSuccess, outcomes };
    });
  });
}

export function compare(ex: Export, batches: any[], pilot?: { minCases: number }) {
  const from = Date.parse(ex.coverage.from), to = Date.parse(ex.coverage.to);
  const final = [...obligations(ex.events).values()], recs = recommendations(ex, batches);
  const groups = new Map<string, Set<string>>();
  for (const e of ex.events) if (e.type === 'group') groups.set(e.case, (groups.get(e.case) ?? new Set()).add(e.group));
  const rejected = [...new Set(ex.events.filter(e => e.type === 'screen' && e.result === 'rejected').map(e => e.case))];
  const uncovered = ex.cases.filter(c => !recs.some(r => r.case === c.id)).map(c => c.id);
  const missing: string[] = COVERAGE.filter(k => !ex.coverage.complete.includes(k));
  const report = {
    window: { from: ex.coverage.from, to: ex.coverage.to, hours: (to - from) / HOUR }, unknownCoverage: missing,
    lost: final.filter(o => o.state === 'lost').map(o => ({ obligation: o.id, case: o.holder, why: o.why })),
    waived: final.filter(o => o.state === 'waived').map(o => o.id), screenedOut: rejected,
    changes: changeCost(ex.events, from, to), recommendations: recs, casesWithoutRecommendation: uncovered,
  };
  // Following one of these would have lost an obligation; a delayed one (defer) is not a loss.
  const unsafeOf = (some: typeof recs) => some.filter(r => r.gaps.length || (r.recommended !== 'defer' && r.laterSuccess.length)).map(r => r.case);
  if (!pilot) {
    const unsafe = unsafeOf(recs);
    const reasons = [...(missing.includes('obligations') ? ['obligation coverage unknown'] : []), ...(recs.some(r => r.outcomes.length) ? [] : ['no recommendation on an open obligation']), ...(uncovered.length ? ['cases without a recommendation'] : [])];
    // A shown unsafe recommendation stays shown however incomplete the rest is.
    return { ...report, mode: 'history', unsafe, verdict: unsafe.length ? 'unsafe' : reasons.length ? 'inconclusive' : 'no_loss_found', reasons };
  }
  const changed = new Set([...groups].filter(([, g]) => g.size > 1).map(([id]) => id));
  const assigned = compareArms(ex, recs, new Set()), unchanged = changed.size ? compareArms(ex, recs, changed) : assigned;
  const settled = settledBefore(ex.events, from);
  const pilotLost = report.lost.filter(l => !settled.has(l.obligation) && groups.get(final.find(o => o.id === l.obligation)!.declaredBy)?.has('pilot'));
  const reasons = missing.map(k => `${k} coverage unknown`);
  if (!Number.isSafeInteger(pilot.minCases) || pilot.minCases < 1) reasons.push('no minimum number of cases was set before the comparison');
  if (to - from < 48 * HOUR) reasons.push('window shorter than 48 hours');
  for (const r of [assigned, unchanged]) {
    if (!r.strata.length) reasons.push('no comparable stratum: zero denominator');
    else if (Math.min(r.pilot.cases, r.control.cases) < pilot.minCases) reasons.push('fewer comparable cases than the minimum');
    else if (METRICS.some(m => r.pilot[m] === null || r.control[m] === null)) reasons.push('unknown minutes');
    if (r.pilot.unknownInputs + r.control.unknownInputs) reasons.push('unknown attempt inputs');
  }
  // The comparison is about recommendations given to the pilot group only, and every case must have its group.
  const ungrouped = ex.cases.filter(c => !groups.has(c.id)).map(c => c.id);
  const advised = new Set(recs.filter(r => Date.parse(r.sliceAt) >= from).map(r => r.case));
  if (ungrouped.length) reasons.push('cases without a group');
  if (!advised.size || [...groups].some(([id, g]) => g.has('pilot') && !changed.has(id) && !advised.has(id))) reasons.push('pilot cases without a recommendation in the window');
  if ([...groups].some(([id, g]) => g.has('control') && !changed.has(id) && recs.some(r => r.case === id))) reasons.push('a recommendation was given to a control case');
  const worse = reasons.length ? [] : [...new Set([...judge(assigned), ...judge(unchanged)])];
  const unsafe = unsafeOf(recs.filter(r => Date.parse(r.sliceAt) >= from));
  const verdict = unsafe.length || (pilotLost.length && !missing.includes('obligations')) ? 'stop' : reasons.length ? 'inconclusive' : worse.length ? 'not_improved' : 'improved';
  return { ...report, mode: 'pilot', arms: assigned, withoutGroupChanges: unchanged, groupChanged: [...changed], ungrouped, pilotLost, unsafe, verdict, reasons: [...new Set(reasons)], worse };
}

function main(argv: string[]) {
  const [command, path, ...rest] = argv, recs: string[] = [];
  let at: string | undefined, pilot = false, minCases = 0;
  for (let i = 0; i < rest.length; i++) {
    if (command === 'blind' && rest[i] === '--at') at = rest[++i];
    else if (command === 'compare' && rest[i] === '--rec') recs.push(rest[++i] ?? fail('--rec needs a file'));
    else if (command === 'compare' && rest[i] === '--pilot') pilot = true;
    else if (command === 'compare' && rest[i] === '--min-cases') minCases = Number(rest[++i]);
    else fail(`unknown argument ${rest[i]}`);
  }
  if (!['blind', 'compare'].includes(command) || !path) fail('usage: queue-value.ts blind <export> --at <time> | compare <export> [--rec <file>]... [--pilot --min-cases <n>]');
  const json = (p: string) => JSON.parse(readFileSync(p, 'utf8'));
  const ex = parseExport(json(path));
  console.log(JSON.stringify(command === 'blind' ? handout(ex, at ?? fail('blind needs --at')) : compare(ex, recs.map(json), pilot ? { minCases } : undefined), null, 1));
}

if (import.meta.main ?? process.argv[1] === import.meta.filename) {
  try { main(process.argv.slice(2)); } catch (e) { console.error(`queue-value: ${(e as Error).message}`); process.exit(1); }
}
