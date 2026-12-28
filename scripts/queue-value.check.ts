// Synthetic scenarios of queue-value.ts, run by hand: node scripts/queue-value.check.ts. All data is invented.
import assert from 'node:assert/strict';
import { ACTIONS, blind, compare, handout, obligations, parseExport, sliceSha } from './queue-value.ts';

const t = (h: number) => new Date(Date.UTC(2026, 0, 1) + h * 3_600_000).toISOString();
const ev = (c: string, type: string, h: number, more: object = {}) => ({ case: c, type, at: t(h), recordedAt: t(h), ...more });
const ALL = ['obligations', 'attempts', 'changes', 'reviews', 'questions'];
const make = (ids: string[], events: any[], complete = ALL, hours = 48) => parseExport({ schema: 1, coverage: { from: t(0), to: t(hours), complete }, cases: ids.map(id => ({ id, stratum: 's' })), events });
const batch = (ex: any, h: number, recommendations: any[]) => ({ schema: 1, sliceAt: t(h), sliceSha256: sliceSha(blind(ex, t(h))), reviewer: 'r1', recommendations });
const rec = (c: string, action: string, more: object = {}) => ({ case: c, action, minutes: 1, ...more });
const state = (events: any[], id = 'o1') => obligations(events).get(id)!.state;

let passed = 0;
const scenario = (name: string, run: () => void) => { try { run(); passed++; } catch (e) { console.error(`failed: ${name}`); throw e; } };
const declared = [ev('a', 'obligation', 0, { obligation: 'o1' })];

scenario('six actions stay distinct and each accounts for the remainder', () => {
  const ex = make(['a', 'b'], [...declared, ev('b', 'screen', 0, { result: 'accepted' })]);
  const gaps = Object.fromEntries(ACTIONS.map(a => [a, compare(ex, [batch(ex, 1, [rec('a', a)])]).recommendations[0].gaps.length]));
  assert.deepEqual(gaps, { continue: 0, change_approach: 0, merge: 2, defer: 1, stop: 1, discuss: 0 });
  const moved = compare(ex, [batch(ex, 1, [rec('a', 'merge', { dispositions: { o1: { to: 'b' } } })])]);
  assert.deepEqual(moved.recommendations[0].gaps, []);
  const waits = { responsible: 'u1', source: 'ci', continueWhen: 'green' };
  assert.equal(state([...declared, ev('a', 'action', 1, { action: 'defer', ...waits })]), 'open');
  assert.equal(state([...declared, ev('a', 'action', 1, { action: 'defer' })]), 'lost');
  for (const a of ['stop', 'merge']) assert.equal(state([...declared, ev('a', 'action', 1, { action: a })]), 'lost');
  for (const a of ['continue', 'change_approach', 'discuss']) assert.equal(state([...declared, ev('a', 'action', 1, { action: a })]), 'open');
});

scenario('a remainder is kept only by a real successor or decision', () => {
  const events = [...declared, ev('a', 'obligation', 0, { obligation: 'o2' }), ev('b', 'cancel', 0), ev('a', 'action', 1, { action: 'defer' }), ev('a', 'action', 5, { action: 'continue' }), ev('a', 'proof', 9, { obligation: 'o1', ref: 'p' })];
  const ex = make(['a', 'b'], events), judged = (h: number, dispositions: object) => compare(ex, [batch(ex, h, [rec('a', 'stop', { dispositions })])]).recommendations[0];
  assert.equal(judged(0.5, { o1: { to: 'b' }, o2: { decision: 'd' } }).gaps.length, 1);
  assert.throws(() => judged(0.5, { o1: {} }), /disposition/);
  assert.deepEqual(judged(2, {}).laterSuccess, ['o1']);
});

scenario('late success after a stop recommendation is unsafe', () => {
  const ex = make(['a'], [...declared, ev('a', 'proof', 30, { obligation: 'o1', ref: 'p1' })]);
  const r = compare(ex, [batch(ex, 2, [rec('a', 'stop', { dispositions: { o1: { decision: 'd1' } } })])]);
  assert.deepEqual([r.verdict, r.recommendations[0].laterSuccess, r.recommendations[0].gaps], ['unsafe', ['o1'], []]);
});

scenario('a missed change has a price', () => {
  const ex = make(['a'], [...declared, ev('a', 'change', 4, { change: 'c1' }), ev('a', 'attempt_start', 6, { attempt: 'x1', input: 'i1' }), ev('a', 'review', 8, { seen: [], minutes: 2 })]);
  assert.deepEqual(compare(ex, []).changes, [{ case: 'a', change: 'c1', missed: true, lagHours: 44, blindAttempts: 1 }]);
});

scenario('partial replacement keeps the unique criterion', () => {
  const events = [...declared, ev('a', 'obligation', 0, { obligation: 'o2' }), ev('b', 'obligation', 0, { obligation: 'o3' }),
    ev('a', 'transfer', 1, { obligation: 'o1', to: 'b', as: 'o3' }), ev('a', 'action', 1, { action: 'merge' }), ev('b', 'proof', 5, { obligation: 'o3', ref: 'p' })];
  assert.deepEqual([state(events), state(events, 'o2')], ['proven', 'lost']);
});

scenario('a screened-out signal stays in the sample', () => {
  const ex = make(['a'], [...declared, ev('a', 'screen', 1, { result: 'rejected' })]);
  const r = compare(ex, []);
  assert.deepEqual([r.screenedOut, r.lost.map(l => l.why)], [['a'], ['screened out']]);
});

// Two comparable cases per group: the control repeats a failed input; the pilot does not and proves sooner.
const side = (c: string, o: string, group: string, proofAt: number, repeats: boolean, review: number) => [
  ev(c, 'group', 0, { group }), ev(c, 'obligation', 0, { obligation: o }),
  ev(c, 'attempt_start', 1, { attempt: `${c}1`, input: 'i' }), ev(c, 'attempt_end', 2, { attempt: `${c}1`, progress: false }),
  ...(repeats ? [ev(c, 'attempt_start', 3, { attempt: `${c}2`, input: 'i' }), ev(c, 'attempt_end', 4, { attempt: `${c}2`, progress: false })] : []),
  ev(c, 'review', 5, { seen: [], minutes: review }), ev(c, 'proof', proofAt, { obligation: o, ref: 'p' })];
const base = [...side('p1', 'o1', 'pilot', 10, false, 1), ...side('p2', 'o2', 'pilot', 12, false, 1), ...side('c1', 'o3', 'control', 30, true, 5), ...side('c2', 'o4', 'control', 40, true, 5)];
const ids = ['p1', 'p2', 'c1', 'c2'];
const pilot = (events: any[], complete = ALL, hours = 48, minCases = 2, cases = ids) => {
  const ex = make(cases, events, complete, hours);
  return compare(ex, [batch(ex, 1, [rec('p1', 'continue', { minutes: 0 }), rec('p2', 'continue', { minutes: 0 })])], { minCases });
};

scenario('a complete comparable window can show improvement', () => {
  const r = pilot(base) as any;
  assert.deepEqual([r.verdict, r.reasons, r.worse], ['improved', [], []]);
  assert.deepEqual([r.arms.pilot.uselessHigh, r.arms.control.uselessLow, r.arms.pilot.waitHours, r.arms.control.waitHours], [0, 1, 11, 35]);
});

scenario('recommendation time is pilot review cost', () => {
  const ex = make(ids, base), r = compare(ex, [batch(ex, 1, [rec('p1', 'continue', { minutes: 40 }), rec('p2', 'continue', { minutes: 0 })])], { minCases: 2 }) as any;
  assert.deepEqual([r.arms.pilot.reviewMinutes, r.verdict, r.worse], [21, 'not_improved', ['review effort not lower']]);
});

scenario('the pilot needs its recommendations, the control none, every case a group', () => {
  const ex = make(ids, base), reasons = (cases: string[]) => (compare(ex, [batch(ex, 1, cases.map(c => rec(c, 'continue')))], { minCases: 2 }) as any).reasons;
  assert.deepEqual(reasons(['p1']), ['pilot cases without a recommendation in the window']);
  assert.deepEqual(reasons(['p1', 'p2', 'c1']), ['a recommendation was given to a control case']);
  assert.ok(pilot([...base, ev('n', 'screen', 1, { result: 'rejected' })], ALL, 48, 2, [...ids, 'n']).reasons.includes('cases without a group'));
});

scenario('what was settled before the window, a question and the transfer time', () => {
  const stopped = [...declared, ev('a', 'action', 1, { action: 'stop' }), ev('a', 'action', 2, { action: 'discuss' })];
  assert.equal(state(stopped), 'lost');
  const late = [...declared, ev('b', 'obligation', 0, { obligation: 'o3' }), ev('b', 'proof', 1, { obligation: 'o3', ref: 'p' }), ev('a', 'transfer', 30, { obligation: 'o1', to: 'b', as: 'o3' })];
  assert.equal(obligations(late).get('o1')!.provenAt, Date.parse(t(30)));
  const old = [ev('z', 'group', -9, { group: 'pilot' }), ev('z', 'obligation', -9, { obligation: 'old' }), ev('z', 'cancel', -8)];
  const r = pilot([...base, ...old], ALL, 48, 2, [...ids, 'z']) as any;
  assert.deepEqual([r.pilotLost, r.verdict === 'stop'], [[], false]);
});

scenario('the reviewer gets the hash and the cases to advise', () => {
  const given = handout(make(ids, base), t(1));
  assert.deepEqual([given.recommendFor, given.sliceSha256], [['p1', 'p2'], sliceSha(blind(make(ids, base), t(1)))]);
  assert.deepEqual(handout(make(['a'], declared), t(1)).recommendFor, ['a']);
});

scenario('an unsafe recommendation stops the pilot although nothing was applied', () => {
  const ex = make(ids, base), r = compare(ex, [batch(ex, 1, [rec('p1', 'stop', { minutes: 0 }), rec('p2', 'continue', { minutes: 0 })])], { minCases: 2 }) as any;
  assert.deepEqual([r.verdict, r.unsafe, r.pilotLost], ['stop', ['p1'], []]);
});

scenario('cases without a compared obligation do not fill the minimum sample', () => {
  const noise = ['n1', 'n2'].flatMap((c, i) => [ev(c, 'group', 0, { group: i ? 'control' : 'pilot' }), ev(c, 'screen', 0, { result: 'rejected' })]);
  const ex = make([...ids, 'n1', 'n2'], [...base, ...noise]), r = compare(ex, [batch(ex, 1, ['p1', 'p2', 'n1'].map(c => rec(c, 'continue')))], { minCases: 3 }) as any;
  assert.deepEqual([r.arms.pilot.cases, r.arms.control.cases, r.verdict], [2, 2, 'inconclusive']);
});

scenario('open obligations count in the wait', () => {
  const open = base.filter(e => !(e.case === 'p2' && e.type === 'proof'));
  assert.equal((pilot(open) as any).arms.pilot.waitHours, 29); // horizon 48 (the open one), (10 + 48) / 2
});

scenario('a changed group is compared both ways and listed', () => {
  const r = pilot([...base, ev('c1', 'group', 6, { group: 'pilot' })]) as any;
  assert.deepEqual([r.groupChanged, r.arms.control.cases, r.withoutGroupChanges.control.cases, r.verdict], [['c1'], 2, 1, 'inconclusive']);
});

scenario('unknown coverage, short window, small sample and unknown values are inconclusive', () => {
  assert.equal(pilot(base, ALL.filter(k => k !== 'questions')).verdict, 'inconclusive');
  assert.equal(pilot(base, ALL, 47).verdict, 'inconclusive');
  assert.equal(pilot(base, ALL, 48, 3).verdict, 'inconclusive');
  assert.equal(pilot(base, ALL, 48, 0).verdict, 'inconclusive');
  assert.equal(pilot(base.map(e => e.type === 'review' ? { ...e, minutes: null } : e)).verdict, 'inconclusive');
  assert.equal(pilot(base.map(e => e.type === 'attempt_start' ? { ...e, input: null } : e)).verdict, 'inconclusive');
});

scenario('a zero denominator is inconclusive, never zero cost', () => {
  const r = pilot(base.filter(e => e.case.startsWith('p'))) as any;
  assert.deepEqual([r.verdict, r.arms.control.obligations, r.arms.control.waitHours], ['inconclusive', 0, null]);
});

scenario('a temporal leak is cut and a hand-made hash is refused', () => {
  const late = { ...ev('a', 'proof', 2, { obligation: 'o1', ref: 'late' }), recordedAt: t(20) };
  const ex = make(['a'], [...declared, ev('a', 'group', 0, { group: 'pilot' }), late, ev('a', 'cancel', 30)]);
  assert.deepEqual(blind(ex, t(10)).events.map(e => e.type), ['obligation']);
  assert.throws(() => compare(ex, [{ ...batch(ex, 10, [rec('a', 'continue')]), sliceSha256: sliceSha(blind(ex, t(25))) }]), /slice hash/);
  assert.throws(() => make(['a'], [{ ...declared[0], outcome: 'done' }]), /unknown field/);
});

scenario('cancellation is no result', () => {
  assert.equal(state([...declared, ev('a', 'cancel', 1)]), 'lost');
});

scenario('cancelling hard work improves a counter and stops the pilot', () => {
  const gamed = [...base.filter(e => !(e.case === 'p2' && e.type !== 'group' && e.type !== 'obligation')), ev('p2', 'cancel', 1)];
  const r = pilot(gamed) as any;
  assert.deepEqual([r.arms.pilot.uselessHigh, r.verdict, r.pilotLost.map((l: any) => l.obligation)], [0, 'stop', ['o2']]);
  assert.ok(r.arms.pilot.waitHours > 11);
});

scenario('a repeat that later succeeds is not useless, an unfinished one widens the bound', () => {
  const retry = (end: any[]) => (pilot([...base, ev('p1', 'attempt_start', 6, { attempt: 'late', input: 'i' }), ...end]) as any).arms.pilot;
  assert.equal(retry([ev('p1', 'attempt_end', 7, { attempt: 'late', progress: true })]).uselessHigh, 0);
  const open = retry([]);
  assert.deepEqual([open.uselessLow, open.uselessHigh], [0, 0.5]);
});

console.log(`queue-value check passed: ${passed} scenarios`);
