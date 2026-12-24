// fdesign round 2 (Live): today's page (fleet.ufobe.com/live, 2026-12-21 21:5x local, All projects) moved to the
// book clock. Hosts, figures, stalls and rows are the values on the captured page; stall kinds come from
// work_stalls_view (fleet) read the same evening. Chart history is the retained replay of the indices scene with
// today's last four complete hours (analytics_live_indices, fleet) as its latest points. The Claude account address in
// the host refusals is replaced by "the project's account".
import type { HostRow, LiveHostHistoryReply } from './types.ts';
import type { LiveIndicesData } from '../../../../../src/index.ts';
import { NOW } from '../../../../clock.ts';
import replay from './observed.json';

const MIN = 60_000, HOUR = 3_600_000, DAY = 24 * HOUR;
export { NOW };

/* Hourly charts: the replay shifted so its last hour ends at the book's NOW, with today's four hours last. */
const lastFrom = Date.parse(replay.flow.at(-1)!.from);
const shift = (NOW - HOUR) - lastFrom;
const at = (iso: string) => new Date(Date.parse(iso) + shift).toISOString();
const today = [
  { moving: 5, eligible: 23, closedTasks: 1, reasons: [['blocked_problem', 7], ['no_run_or_wake', 3], ['paused', 7], ['pending_wake', 1]], waste: [0.89, 3.72, null, 1.97, 2] },
  { moving: 4, eligible: 22, closedTasks: 0, reasons: [['blocked_problem', 5], ['no_run_or_wake', 3], ['paused', 7], ['pending_wake', 3]], waste: [0.61, 1.24, 0.26, 2.91, 1] },
  { moving: 9, eligible: 25, closedTasks: 1, reasons: [['blocked_problem', 5], ['no_run_or_wake', 4], ['paused', 7]], waste: [1.51, 5.02, 0.34, 0.22, 1] },
  // The hour the page shows: nothing moved while every start was refused; $1.24 accrued on work in progress.
  { moving: 0, eligible: 29, closedTasks: 0, reasons: [['blocked_problem', 10], ['no_run_or_wake', 4], ['paused', 11], ['pending_wake', 4]], waste: [0, 1.24, null, null, 0] },
] as const;
const base = replay as unknown as LiveIndicesData;
const flow = base.flow.map(p => ({ ...p, from: at(p.from) }));
const cost = base.cost.map(p => ({ ...p, from: at(p.from), to: at(p.to) }));
const n = flow.length;
today.forEach((h, i) => {
  const k = n - today.length + i;
  flow[k] = { ...flow[k], moving: h.moving, eligible: h.eligible, closedTasks: h.closedTasks, share: h.moving / h.eligible,
    inferredOpen: 0, reasons: h.reasons.map(([reason, tasks]) => ({ reason, tasks })) } as typeof flow[number];
});
export const indices: LiveIndicesData = { ...base, from: at(base.from), to: at(base.to), flow, cost, lead: [], waste: [] };
// Lead and Cost & Waste: invented samples as in the indices scene, then today's hours.
for (const [i, { from }] of flow.entries()) {
  const t = i - (n - today.length);
  if (t >= 0) {
    const [deliveredUsd, inProgressUsd, failedUsd, unattributedUsd, releases] = today[t].waste;
    indices.waste!.push({ from, billedUsd: 0.05, deliveredUsd, inProgressUsd, failedUsd, unattributedUsd, releases, incompleteRuns: t === 3 ? 1 : 4, releaseCoverageReason: '' });
    if (t < 2) {
      const stage = { queuedMs: t ? 1_027_251 : 50_503, agentMs: t ? 1_488_401 : 1_144_492, humanMs: 0, deliveryMs: t ? 2_897_689 : 2_482_764 };
      const total = stage.queuedMs + stage.agentMs + stage.deliveryMs;
      const s = { ...stage, milestone: 'on_site', p50Ms: total, p90Ms: total };
      const summary = { sampleCount: 1, lead: s, cycle: s, firstPass: 0 };
      indices.lead!.push({ from, ...summary, milestones: { onSite: 1, merged: 0, done: 0 }, releasesOnly: summary } as never);
    }
    continue;
  }
  const count = i % 17 === 0 ? 0 : [2, 1, 0, 3, 0, 2, 1, 4, 0, 2, 1, 3][i % 12];
  if (count) {
    const p50 = (30 + i * 37 % 200) * MIN;
    const s = { queuedMs: p50 * .1, agentMs: p50 * .45, humanMs: p50 * .2, deliveryMs: p50 * .25, milestone: 'on_site', p50Ms: p50, p90Ms: p50 * 2.4 };
    const summary = { sampleCount: count, lead: s, cycle: s, firstPass: .5 };
    indices.lead!.push({ from, ...summary, milestones: { onSite: count, merged: 0, done: 0 }, releasesOnly: summary } as never);
  }
  const cents = (v: number) => Math.round(v * 100) / 100;
  indices.waste!.push({ from, billedUsd: 0.05, deliveredUsd: cents((6 + i * 7 % 19) * count / 3), inProgressUsd: cents(2.2 + i * 19 % 32 / 3),
    failedUsd: cents(i % 5 === 0 ? 1.6 : 0), releases: Math.ceil(count / 2), unattributedUsd: null, incompleteRuns: 0, releaseCoverageReason: '' });
}
export const selectedHour = NOW - HOUR;

/* Hosts as the page showed them. Windows read "Available" while the stalls say it refuses every start. */
const host = (id: string, platform: string, running: number, slotLimit: number, load: number, cpus: number, ramUsed: number, diskFree: number, diskTotal: number, extra: Partial<HostRow> = {}): HostRow => ({
  id, configured: true, intake: 'in', executes: true, platform, lastSeenAt: NOW - 4_000, capabilities: [], problems: [],
  runningByHarness: { claude: running }, running, slots: null, queued: 0, stores: 'ok', version: '1.261221.17', autoUpdate: null, update: null,
  slotLimit, harnessVersions: [{ harness: 'claude' }, { harness: 'codex' }, { harness: 'antigravity' }] as never,
  load: { at: NOW - 4_000, load1: load, cpus, memFree: (1 - ramUsed) * 64e9, memTotal: 64e9, diskFree, diskTotal } as never,
  ...extra,
});
export const hosts: HostRow[] = [
  host('owner-mac', 'darwin', 2, 8, 13.2, 8, .70, 101e9, 2e12),
  host('windows', 'win32', 0, 8, 0.1, 8, .04, 92e9, 2e12),
  host('pds18-native', 'linux', 0, 6, 2.2, 6, .67, 89e9, 942e9, { concurrencyCap: 6 }),
];
const bucket = 5 * MIN;
const series = (f: (i: number) => Partial<LiveHostHistoryReply['hosts'][number]['buckets'][number]>) => Array.from({ length: 12 }, (_, i) => ({ starts: 0, ...f(i) }));
export const hostHistory: LiveHostHistoryReply = {
  fromMs: NOW - 12 * bucket, bucketMs: bucket,
  hosts: [
    { hostId: 'owner-mac', buckets: series(i => ({ starts: [1, 0, 1, 0, 0, 1, 0, 0, 1, 0, 1, 0][i], cpuLoadPct: [90, 120, 140, 165, 160, 150, 130, 120, 110, 100, 95, 165][i], ramUsedPct: 70, diskFreeBytes: 101e9, diskTotalBytes: 2e12 })) },
    { hostId: 'windows', buckets: series(i => ({ starts: 0, cpuLoadPct: i < 3 ? 40 : 1, ramUsedPct: 4, diskFreeBytes: 92e9, diskTotalBytes: 2e12, diskSeverity: 'danger' })) },
    { hostId: 'pds18-native', buckets: series(i => ({ starts: [0, 1, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0][i], cpuLoadPct: 30 + i * 2, ramUsedPct: 67, diskFreeBytes: 89e9, diskTotalBytes: 942e9,
      swapUsedBytes: (2.4 + i * .2) * 1e9, swapTotalBytes: 8.6e9, swapPressure: i > 4 ? 'growing' : undefined })) },
  ],
};

/* Stalls. Start stalls: one shared cause; the page printed the whole refusal text in each row. */
export const refusal = 'No host assigned · windows is overloaded (free disk 92.1 GB (4.6%)); top: Runner.Listener 0.1 GB, Runner.Listener 0.1 GB, fleet-executor 0.1 GB (fleet) · Host refusals: owner-mac: no claude subscription of the project\u2019s account applies, owner-mac is overloaded (load 13.38 on 8 cores); top: compile 2.1 GB (fleet), Claude Helper (Renderer) 0.6 GB, Google Chrome Helper (Aperitif Renderer) 0.6 GB · pds18-native: no claude subscription of the project\u2019s account is bound to pds18-native (claude-owner on windows, owner-mac); run it there or without a host · windows: no claude subscription of the project\u2019s account applies, windows is overloaded (free disk 92.1 GB (4.6%)); top: Runner.Listener 0.1 GB, Runner.Listener 0.1 GB, fleet-executor 0.1 GB (fleet)';
/** The refusal read per host: what each band says when it refuses starts (target: a typed cause per host). */
export const hostRefusals = [
  { host: 'Mac', id: 'owner-mac', text: 'Overloaded: load 13.4 on 8 cores; top: compile 2.1 GB', danger: true },
  { host: 'Windows', id: 'windows', text: 'Overloaded: 92.1 GB free disk (4.6%)', danger: true },
  { host: 'PDS-18', id: 'pds18-native', text: 'No Claude subscription bound to this host', danger: false },
];
type Stall = { code: string; title: string; kind: string; reason: string; since: number; state: 'done' | 'waiting' | 'working'; attempts?: number; work?: string };
export const startStalls: Stall[] = [
  { code: 'T-FLT-1206', title: 'Design verifier: host renderer backend, no VM and no container (T-FLT-1147 round 2)', kind: 'preparing', reason: refusal, since: NOW - 2 * HOUR, state: 'waiting', attempts: 10 },
  { code: 'T-FLT-1211', title: 'Rebase recovery refuses a task\u2019s own PR when the publication record is missing (P-4150)', kind: 'preparing', reason: refusal, since: NOW - 72 * MIN, state: 'waiting', attempts: 4 },
  { code: 'T-FLT-1212', title: 'Cross-project task dependencies (T-FLT-1153 remainder, from commit 910d4086)', kind: 'preparing', reason: refusal, since: NOW - 66 * MIN, state: 'waiting', attempts: 4 },
  { code: 'T-FLT-1213', title: 'Failed review on a draft deadlocks recovery: stall escalations block recovery, failed review never reaches the writer', kind: 'preparing', reason: refusal, since: NOW - 61 * MIN, state: 'waiting', attempts: 3 },
  { code: 'T-FLT-1199', title: 'questions_list still slow and timing out after T-FLT-1190 (P-4078)', kind: 'preparing', reason: refusal, since: NOW - 34 * MIN, state: 'waiting', attempts: 10 },
];
/** Other stalls, with the kind and reason work_stalls_view returns (the page printed "Task stalled" for each). */
export const workStalls: Stall[] = [
  { code: 'T-FLT-1130', title: 'Browser-needing task runs placed only where project-browser is granted (T-FLT-1124 missed task runs)', kind: 'review_replan', reason: 'Review replan awaits an owner decision, but its question is not open', since: NOW - 5 * DAY, state: 'done', attempts: 8 },
  { code: 'T-FLT-1132', title: 'Retries take the current project definition, not a frozen session snapshot', kind: 'review_replan', reason: 'Review replan awaits an owner decision, but its question is not open', since: NOW - 5 * DAY + 3 * HOUR, state: 'done', attempts: 4 },
  { code: 'T-FLT-1142', title: 'Deliver the consolidated Fleet dispatch, recovery and first-pass quality patch', kind: 'recovery_exhausted', reason: 'Recovery lease expired without a result; the pull request is open without delivery progress', since: NOW - 4 * DAY, state: 'waiting', attempts: 15, work: 'needs a look (15 runs so far)' },
  { code: 'T-LBG-2', title: 'LBG importdam fails on pds21: mkdir(): File exists in Video->getUrl() (DAM-3)', kind: 'unrecorded', reason: '', since: NOW - 4 * DAY + 5 * HOUR, state: 'waiting', attempts: 2 },
  { code: 'T-FLT-1202', title: 'Reader-watch held tasks outlive their problems and run blind', kind: 'delivery_proof', reason: 'Waiting for delivery proof', since: NOW - 2 * HOUR - 5 * MIN, state: 'waiting', attempts: 14 },
  { code: 'T-FLT-1218', title: 'Managed browser on owner-mac fails under launchd since 16.12: keep Chromium\u2019s failure cause, probe the owned path', kind: 'delivery_proof', reason: 'Waiting for delivery proof', since: NOW - 82 * MIN, state: 'waiting', attempts: 3 },
  { code: 'T-FLT-1219', title: 'Proof-based site-check acceptance (T-FLT-1131 remainder, from commit ed440cac)', kind: 'delivery_proof', reason: 'Waiting for delivery proof', since: NOW - 60 * MIN, state: 'waiting', attempts: 5 },
];
export const recovery = ['T-FLT-1142', 'T-FLT-1202', 'T-FLT-1218', 'T-FLT-1219'].map(code => ({
  decisionId: code, taskCode: code, title: workStalls.find(s => s.code === code)!.title, actions: ['diagnose', 'cancel'] as ('diagnose' | 'cancel')[],
}));

/* The rest of In work, as the page listed it (first rows of each state). */
export const work = [
  { code: 'T-FLT-1220', title: 'A01 remainder on current main (T-FLT-1216 remainder, from commit d13e818b)', state: 'working' as const, attempts: 5, at: NOW - 27 * MIN },
  { code: 'T-FLT-1222', title: 'Questions: no re-ask of the owner deadline card while its answered link stands', state: 'working' as const, attempts: 1, at: NOW - 3 * MIN },
  { code: 'T-FLT-1223', title: 'Questions: visibility derived from task and problem state', state: 'working' as const, attempts: 1, at: NOW - 3 * MIN },
  { code: 'T-FLT-1230', title: 'Accept verified external deliveries without rerun (T-FLT-1215 remainder, from commit 4380afc1)', state: 'working' as const, attempts: 1, at: NOW - 3 * MIN },
  { code: 'T-FLT-1231', title: 'Project repository selection switched on (T-FLT-1151 remainder, from commit e83f1ee3)', state: 'working' as const, attempts: 1, at: NOW - MIN },
  { code: 'T-FLT-1209', title: 'Fleet Live 2.1 v12 compact B (T-FLT-1152 remainder, commits 5e34916e..af17e83a)', state: 'waiting' as const, attempts: 10, at: NOW - 4 * HOUR },
  { code: 'T-FLT-1229', title: 'Board trial: two weeks on project fleet, measured, with stop criteria', state: 'queued' as const, attempts: 1, at: NOW - 8 * MIN },
  { code: 'T-FLT-1228', title: 'Board: daily owner digest of decisions taken in the owner\u2019s name, with veto', state: 'queued' as const, attempts: 1, at: NOW - 8 * MIN },
  { code: 'T-FLT-1217', title: 'Design verifier host backend: byte-level integrity of pinned tool payloads', state: 'queued' as const, attempts: 1, at: NOW - 2 * HOUR },
  { code: 'T-FLT-1127', title: 'Finish design verifier re-pin: base artifact and coordinator capture config', state: 'stopped' as const, attempts: 11, at: NOW - 5 * DAY },
];
export const projects = [
  { name: 'Fleet', running: 8, open: 6, queued: 19, done: 27, history: [0, 0, 1, 0, 2, 0, 0, 3, 1, 0, 0, 4, 2, 1, 0, 0, 1, 0, 0, 2, 5, 1, 0, 0] },
  { name: 'cyprus.bz', running: 0, open: 1, queued: 2, done: 4, history: [0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 1, 1, 0, 0] },
  { name: 'LBG', running: 0, open: 1, queued: 0, done: 0, history: Array(24).fill(0) },
  { name: 'Lead Assistant', running: 0, open: 0, queued: 1, done: 0, history: Array(24).fill(0) },
];
export const delivery = [
  { pr: 2445, title: 'fix(dispatch): A01 remainder of #2300 on current main (T-FLT-1220)', stage: 'checks', tone: 'running', trouble: false, opened: NOW - 26 * MIN },
  { pr: 2438, title: 'fix(publishing): rebase recovery accepts a task\u2019s own PR when the publish receipt is missing (P-4150)', stage: 'checks_failed', tone: 'danger', trouble: true, opened: NOW - 3 * HOUR },
  { pr: 276, title: 'T-CBZ-206 Restore admin dialog focus and guard duplicate merges', stage: 'checks_failed', tone: 'danger', trouble: true, opened: NOW - 5 * DAY },
];
export const figures = { agents: [2, 22], runs: 220, done: 31, tokens: 8e6, spend: 82.02, failed: 2 };
