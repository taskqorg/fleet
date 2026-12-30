// Invented data derived from the operation boundary used in the normal-app
// diagnostic in C-FLT-1261. There are no artifact links, credentials or live IDs.
import type { Ops } from '../contracts/generated/ops.ts';

export type FixtureResponse = {
  [K in keyof Ops]: { op: K; request: Ops[K]['request']; reply: Ops[K]['reply']; required: boolean };
}[keyof Ops];

const response = <K extends keyof Ops>(op: K, request: Ops[NoInfer<K>]['request'], reply: Ops[NoInfer<K>]['reply'], required = false) =>
  ({ op, request, reply, required });
const session = 'c1111111-1111-4111-8111-111111111111';
const task = 'a1111111-1111-4111-8111-111111111111';
const project = 'fixture-project';
const date = '2026-11-01T00:00:00Z';
const clock = Date.parse(date) + 60_000;
const text = 'Does the proposed handoff have enough context to start?';
const me = { email: 'designer@example.invalid', name: 'Fixture designer', roles: ['operator'], owner: false,
  grantsVersion: 'synthetic', changeLogRetentionDays: 1 };
const settings: Ops['person_settings_get']['reply'] = {
  email: me.email, timezone: 'UTC', panels: {}, navCounters: {}, listGroups: {}, lastViews: {}, navCollapsed: false,
  railPinned: false, order: 'list', pins: [], views: [], focus: [], focusPresets: [], ignored: [], widths: {}, rowPins: {},
};
const agent = { profileId: null, harness: null, model: null, effort: null, mode: null, sandbox: null, tools: [], gitNetwork: null };
const question = { id: 'b1111111-1111-4111-8111-111111111111', sessionId: session, kind: 'agent_question' as const,
  text, options: ['Ready', 'Needs context'], executionId: null };
const taskTitle = 'Review the synthetic handoff';
const taskRef = { kind: 'task', id: task } as const;
const conversationRef = { kind: 'conversation', id: session } as const;
const projectRef = { kind: 'project', id: project } as const;
const taskEntity = { ...taskRef, code: 'T-TST-1', title: taskTitle, state: 'waiting' };
const conversationEntity = { ...conversationRef, code: 'C-TST-1', title: 'Synthetic design conversation', state: 'waiting' };
const projectEntity = { ...projectRef, code: 'TST', title: 'Synthetic project', state: null };
const emptyPage = { nextAfter: null, counts: {}, total: 0, groups: [] };
const changes = { changes: [], cursor: 0 };

const shared = [
  response('boot', {}, { person: 'known', me, settings, cursor: 0 }, true),
  response('me', {}, me),
  response('person_settings_get', {}, settings),
  response('nav_counts', {}, { focused: false, outside: 0, sections: {} }),
  response('project_list', {}, { projects: [{ id: project, code: 'TST', name: 'Synthetic project' }] }),
  response('projects_view', {}, { catalogue: [], lines: [], delivery: [], waiting: [], waitingTotal: 0 }),
  response('changes_since', {}, changes),
  response('changes_since', { cursor: 0, limit: 1000 }, changes),
  response('system_versions', {}, { coordinator: { version: '0.0.0', started: date },
    ui: { kind: 'bundled', version: '0.0.0', backendVersion: '0.0.0' }, hosts: [], serverNow: clock, staleAfterMs: 90_000 }),
] satisfies FixtureResponse[];

const inbox = response('questions_list',
  { state: 'open', forPeople: true, includeFailureTriage: true, includeEligibility: false }, { questions: [] });

function board<K extends 'task' | 'session'>(scopeKind: K, scopeId: string) {
  return response('work_board_get', { scopeKind, scopeId }, { scopeKind, scopeId, projectId: scopeKind === 'task' ? project : null, roster: [], messages: [], headSeq: 0,
    summary: { threadsTotal: 0, threadsByStatus: {}, tasksTotal: 0, tasksByStatus: {}, membersTotal: 0, membersByState: {},
      messagesTotal: 0, blockersCount: 0, screenshotsCount: 0, harnessCounts: {} } });
}

const conversationResponses = [
  ...shared,
  board('session', session),
  inbox,
  response('entity_refs', { refs: [{ kind: 'question', id: question.id }] },
    { items: [{ ref: 0, kind: 'question', id: question.id, code: 'Q-TST-1', title: text, state: 'open' }] }, true),
  response('session_view', { sessionId: session, includeQuestionArtifactIds: true, omitCost: true }, {
    head: { id: session, code: null, title: 'Synthetic design conversation', state: 'idle', activeExecutionId: null,
      projectId: null, projectCode: null, botId: null, archivedAt: null, createdAt: Date.parse(date), cost: [], agent },
    composer: { sessionId: session, activeExecutionId: null, reason: null },
    questions: [{ ...question, asksYou: true, code: 'Q-TST-1', answerEligibility: 'eligible' }],
    triggers: { triggers: [], presets: [], canManage: false, passMs: 0 },
    context: { sessionId: session, swarm: [], tasks: [] }, executions: { rows: [], total: 0, nextBefore: null },
  }, true),
  response('thread_entries', { key: { session }, resolve: true, full: false, limit: 100 }, {
    key: { session }, entries: [
      { kind: 'text', key: 'message-1', role: 'operator', by: me.email, at: Date.parse(date) - 20 * 60_000,
        markdown: 'Read the synthetic handoff and tell me what is missing before the next person starts on it.' },
      { kind: 'text', key: 'message-2', role: 'operator', by: me.email, at: Date.parse(date) - 12 * 60_000,
        markdown: 'The scope and the two open checks are in the handoff. Ask me if the context is not enough.' },
    ], first: 'message-1', last: 'message-2', hasBefore: false, hasAfter: false, total: 2, feedCursor: 0, sessionIds: [],
  }, true),
] satisfies FixtureResponse[];

const taskResponses = [
  ...shared,
  inbox,
  board('task', task),
  response('entity_resolve', { code: 'T-TST-1' }, { code: 'T-TST-1', currentCode: 'T-TST-1', id: task, type: 'T', superseded: false }, true),
  response('entity_card', { code: 'T-TST-1' }, { ...taskEntity, projectId: project, uuid: task, facts: [] }),
  response('entity_card', { kind: 'task', id: task }, { ...taskEntity, projectId: project, uuid: task, facts: [] }),
  response('publishing_status', { projectId: project, taskId: task }, { source: 'none', items: [], records: [], capabilities: [], samples: [], landing: 0 }, true),
  response('project_view', { projectId: project }, { conversations: [], conversationsTotal: 0, decisions: [], delivery: [], inWork: [], inWorkTotal: 0, lastMergedAt: null, merged: 0, pipelines: [], results: [], resultsTotal: 0, waiting: [], waitingTotal: 0 }),
  response('task_page', { filter: { projectId: [project], pins: true }, group: 'project', sort: '-changed', limit: 100 }, { tasks: [], ...emptyPage }, true),
  response('task_get', { taskId: task }, {
    id: task, code: 'T-TST-1', projectId: project, title: taskTitle, expectedOutcome: 'Confirm that the synthetic source replays.',
    state: 'waiting', waitReason: null, priority: 'normal', completionRequirements: null, resultDestination: null,
    deliveryMethod: null, acceptedBy: null, acceptedAt: null, acceptedArtifactIds: null, createdBy: null,
    directedBy: null, requestedBy: null, takenFrom: null, createdAt: date, updatedAt: date, pauseReason: null,
    progress: { executions: 0, byState: {} }, cost: [], latestResult: null, openQuestions: 1, executions: [],
    dependencies: [], questions: [{ ...question, taskId: task, code: 'Q-TST-1', projectId: project, askedBy: 'Fixture agent',
      askedAt: date, answer: null, answeredBy: null, answeredAt: null, state: 'open' }],
  }, true),
  response('entity_refs', { refs: [projectRef] }, { items: [{ ref: 0, ...projectEntity }] }),
  response('entity_refs', { refs: [taskRef, projectRef] },
    { items: [{ ref: 0, ...taskEntity }, { ref: 1, ...projectEntity }] }),
  response('entity_refs', { refs: [projectRef, taskRef] },
    { items: [{ ref: 0, ...projectEntity }, { ref: 1, ...taskEntity }] }),
  response('entity_refs', { refs: [taskRef] }, { items: [{ ref: 0, ...taskEntity }] }),
  response('entity_refs', { refs: [conversationRef] }, { items: [{ ref: 0, ...conversationEntity }] }),
  response('entity_refs', { refs: [taskRef, conversationRef] },
    { items: [{ ref: 0, ...taskEntity }, { ref: 1, ...conversationEntity }] }),
  response('entity_refs', { refs: [projectRef, taskRef, conversationRef] },
    { items: [{ ref: 0, ...projectEntity }, { ref: 1, ...taskEntity }, { ref: 2, ...conversationEntity }] }),
  response('history_view', { taskId: task, inspect: true }, { entries: [], nextCursor: null, scopeTitle: taskTitle }),
] satisfies FixtureResponse[];

const conversationPath = '/conversations/' + session;
const taskPath = '/projects/TST/tasks/T-TST-1';
export const appOriginalsFixture = {
  version: 1, clock,
  cases: [
    { scopeKey: 'pages/conversations/app-shell:default', scenario: {
      start: conversationPath, target: conversationPath, flow: 'direct',
      landmark: '[data-ui=detail].session-view [data-ui=question-card]:has([aria-label*="Q-TST-1"])', responses: conversationResponses,
    } },
    { scopeKey: 'pages/tasks/app-shell:details', scenario: {
      start: taskPath, target: taskPath, flow: 'task-details',
      landmark: '[role=tabpanel][aria-label=Details] [data-ui=decision-block]:has([aria-label*="C-TST-1"])', responses: taskResponses,
    } },
  ],
};

const filesGrant = {
  id: 'grant:d1111111-1111-4111-8111-111111111111', projectId: project, server: 'fixture-server',
  kind: 'files', level: 'read', state: 'ready', requestId: 'fixture-files-read', askedBy: me.email,
  scope: { paths: ['/fixture/files'] }, reason: 'Read the synthetic sample files.',
  recipe: [], user: 'fixture-reader', createdAt: Date.parse(date),
  probe: { at: Date.parse(date), ok: true },
} satisfies Ops['access_grants']['reply']['grants'][number];
const setupSettings: Ops['project_context']['reply']['settings'] & { id: string; name: string; contextFiles: string[] } =
  { id: project, name: 'Synthetic project', contextFiles: [] };
const setupResponses = [
  ...shared.map(row => ['project_list', 'projects_view'].includes(row.op) ? { ...row, required: true } : row),
  response('project_context', { projectId: project }, {
    id: project, name: setupSettings.name, settings: {}, content: { settings: setupSettings, contextFiles: [] },
    unknownKeys: [], context: [], revision: 1, contentSha: '0'.repeat(64),
  }, true),
  response('project_view', { projectId: project }, {
    conversations: [], conversationsTotal: 0, decisions: [], delivery: [], inWork: [], inWorkTotal: 0,
    lastMergedAt: null, merged: 0, pipelines: [], results: [], resultsTotal: 0, waiting: [], waitingTotal: 0,
  }, true),
  response('access_grants', { projectId: project }, { servers: [], grants: [filesGrant] }, true),
  response('project_apps', { projectId: project }, { apps: [] }, true),
] satisfies FixtureResponse[];

const setupPath = '/projects/TST/setup';
const setupAccess = '[data-ui=project-setup][aria-label=Setup] [data-ui=project-access]';
export const setupLandmarks = {
  overview: setupAccess + ' [role=rowheader] button[aria-expanded=false]',
  'files-grant': setupAccess + ' .access-detail',
};

export const projectSetupFixture = {
  version: 1, clock,
  cases: (['overview', 'files-grant'] as const).map(state => {
    const path = state === 'overview' ? setupPath : setupPath + '?grant=' + encodeURIComponent(filesGrant.id);
    return {
      scopeKey: 'pages/projects/setup:' + state,
      scenario: { start: path, target: path, flow: 'open', landmark: setupLandmarks[state], responses: setupResponses },
    };
  }),
};

const liveAccessRoutes = {
  '/live': { scopeKey: 'pages/live/app-shell:default', landmark: '[data-ui=live]:not([data-wall]) .live-hosts' },
  '/live?wall': { scopeKey: 'pages/live/app-shell:wall', landmark: '[data-ui=app-shell][data-wall] [data-ui=live][data-wall] .live-hosts' },
  '/system/access': { scopeKey: 'pages/system/access:default', landmark: '[data-ui=detail][aria-label=Access]:has([data-ui=detail-section])' },
};

// Live, Wall and Access show an ordinary working day: hosts at work, tasks in two projects, one open question, deliveries.
const minute = 60_000, hour = 60 * minute, gib = 2 ** 30;
const midnight = Date.parse(date);
const iso = (at: number) => new Date(at).toISOString().replace('.000Z', 'Z');
const uuid = (kind: string, n: number) => `${kind}${String(n).padStart(7, '0')}-1111-4111-8111-111111111111`;
const shop = 'fixture-shop';
const liveProjects = response('project_list', {}, { projects: [
  { id: project, code: 'TST', name: 'Synthetic project' }, { id: shop, code: 'SHP', name: 'Synthetic shop' }] });

// Running agent runs: host, project, task number, task title, minutes at work, tokens.
const working = [
  ['owner-mac', project, 11, 'Show the release notes on the project page', 34, 412_000],
  ['owner-mac', shop, 4, 'Keep the cart after sign-in', 12, 96_000],
  ['windows', project, 12, 'Retry a failed export once', 58, 655_000],
  ['pds18-native', shop, 6, 'Add a size filter to the catalogue', 21, 187_000],
  ['pds18-native', project, 14, 'Shorten the nightly backup', 7, 41_000],
] as const;
const taskCode = (projectId: string, n: number) => (projectId === shop ? 'T-SHP-' : 'T-TST-') + n;
const taskId = (projectId: string, n: number) => uuid(projectId === shop ? 'b' : 'a', n);
type LiveTask = Ops['live_tasks']['reply']['open'][number];
const liveTask = (projectId: string, n: number, title: string, state: string, createdAt: number, extra: Partial<LiveTask> = {}): LiveTask => ({
  id: taskId(projectId, n), code: taskCode(projectId, n), projectId, title, state, pauseReason: null, waitReason: null,
  priority: 'normal', agent: null, host: null, startedAt: null, createdAt: iso(createdAt), updatedAt: iso(midnight), openQuestions: 0, asksYou: false,
  stateAt: iso(createdAt), executions: 0, lastAgent: null, sortKey: [], ...extra });
const questionTask = liveTask(project, 9, 'Choose the wording of the invite email', 'waiting', midnight - 9 * hour,
  { waitReason: 'awaiting answer', openQuestions: 1, asksYou: true, executions: 1, startedAt: iso(midnight - 8 * hour), stateAt: iso(midnight - 2 * hour) });
const openTasks: LiveTask[] = [
  ...working.map(([host, projectId, n, title, minutes]) => liveTask(projectId, n, title, 'in_progress', midnight - (minutes + 25) * minute, {
    agent: 'claude', host, startedAt: iso(clock - minutes * minute), stateAt: iso(clock - minutes * minute), executions: 1, lastAgent: 'claude',
    activeState: 'running', activeStartedAt: iso(clock - minutes * minute), activeObservation: 'confirmed', activeLastSeenAt: iso(clock) })),
  questionTask,
  liveTask(shop, 7, 'Send the order receipt as PDF', 'queued', midnight - 40 * minute),
  liveTask(project, 15, 'Group the settings by topic', 'queued', midnight - 15 * minute),
];
// Closed tasks: project, number, title, hours before midnight it closed.
const closedTasks = ([
  [project, 10, 'Fix the date in the weekly report', 1], [shop, 3, 'Speed up the product list', 4], [project, 8, 'Add a copy button to codes', 7],
  [shop, 2, 'Show stock on the product page', 11], [project, 7, 'Name the failed step in the import', 16], [project, 6, 'Sort projects by activity', 20],
] as const).map(([projectId, n, title, ago]) => liveTask(projectId, n, title, 'completed', midnight - (ago + 5) * hour,
  { stateAt: iso(midnight - ago * hour), startedAt: iso(midnight - (ago + 4) * hour), executions: 2, lastAgent: 'claude' }));

type Run = Ops['executions_runners']['reply']['runs'][number];
const usd = (value: number) => ({ value, currency: 'USD', basis: 'estimated' as const });
const liveRun = (id: string, hostId: string, startedAt: number, endedAt: number | null, tokens: number, extra: Partial<Run> = {}): Run => ({
  id, kind: 'agent_run', state: endedAt ? 'succeeded' : 'running', hostId, harness: 'claude', model: 'fixture-model', projectId: null, taskId: null, taskTitle: null,
  sessionId: null, problem: null, startedAt, endedAt, lastSeenAt: endedAt ?? clock, wallMs: (endedAt ?? clock) - startedAt,
  cpuMs: null, peakMemoryBytes: null, tokens, cost: [usd(tokens / 250_000)], ...extra });
const activeRuns = working.map(([hostId, projectId, n, title, minutes, tokens], i) =>
  liveRun(uuid('e', i + 1), hostId, clock - minutes * minute, null, tokens,
    { projectId, taskId: taskId(projectId, n), taskCode: taskCode(projectId, n), taskTitle: title }));
const hostIds = ['owner-mac', 'windows', 'pds18-native'];
const pastRuns = Array.from({ length: 21 }, (_, i) => {
  const startedAt = midnight - (i + 2) * hour + (i * 7 % 30) * minute, failed = i === 3;
  return liveRun(uuid('f', i + 1), hostIds[i % 3], startedAt, startedAt + (18 + i * 11 % 50) * minute, 120_000 + i * 53_000 % 600_000,
    failed ? { state: 'failed', problem: 'timeout' } : {});
});
const sumOf = (xs: number[]) => xs.reduce((a, b) => a + b, 0);
const runSpend = (period: string, runs: number, tokens: number) => ({ hostId: null, kind: 'agent_run', period, runs, measured: runs,
  wallMs: runs * 35 * minute, cpuMs: null, tokens, cost: [usd(tokens / 250_000)] });

type Host = Ops['hosts_list']['reply']['hosts'][number];
const liveHost = (id: string, platform: string, slotLimit: number, load1: number, cpus: number, memGiB: number, freeGiB: number, diskGiB: number): Host => {
  const own = activeRuns.filter(run => run.hostId === id);
  return { id, configured: true, intake: 'in', executes: true, platform, lastSeenAt: clock - 2_000, capabilities: [], problems: [],
    runningByHarness: { claude: own.length }, running: own.length, slots: null, queued: 0, stores: 'ready', version: '0.0.0',
    autoUpdate: null, update: null, slotLimit, harnessVersions: [{ harness: 'claude', expected: '0.0.0', observed: '0.0.0' }],
    runs: own.map(run => ({ id: run.id, projectId: run.projectId, state: 'running', startedAt: iso(run.startedAt!), taskId: run.taskId, taskCode: run.taskCode,
      title: run.taskTitle, phase: 'running', phaseAt: iso(run.startedAt!) })),
    load: { load1, cpus, memFree: memGiB * 0.4 * gib, memTotal: memGiB * gib, diskFree: freeGiB * gib, diskTotal: diskGiB * gib,
      diskSampleAt: clock - 2_000, at: clock - 2_000 } };
};
const liveHosts = [
  liveHost('owner-mac', 'darwin/arm64', 4, 4.2, 12, 48, 410, 994),
  liveHost('windows', 'windows/amd64', 3, 2.1, 16, 64, 730, 1900),
  liveHost('pds18-native', 'linux/amd64', 6, 5.6, 16, 128, 520, 1700),
];
const historyFrom = midnight - hour;
const hostHistory = { fromMs: historyFrom, bucketMs: 5 * minute, hosts: liveHosts.map(({ id, load }, h) => ({ hostId: id,
  buckets: Array.from({ length: 12 }, (_, i) => ({ starts: (i + h) % 4 === 0 ? 1 : 0, cpuLoadPct: 24 + (i * 7 + h * 5) % 22,
    ramUsedPct: 52 + (i * 3 + h * 4) % 12, diskFreeBytes: load!.diskFree! + (11 - i) * gib / 4, diskTotalBytes: load!.diskTotal! })) })) };

// analytics_live_indices with triad: true (go/coordinator/live_indices.go, live_triad.go): whole past UTC hours.
const liveFrom = Date.parse('2026-10-31T00:00:00Z');
const hours = Array.from({ length: 24 }, (_, i) => ({ i, from: iso(liveFrom + i * hour) }));
const milestones = { onSite: 4, merged: 1, done: 1 };
const liveIndices: Ops['analytics_live_indices']['reply'] = {
  from: iso(liveFrom), to: date, cost: [], notes: [],
  flow: hours.map(({ i, from }) => {
    const eligible = 7 + i % 3, moving = 4 + (i * 5) % 4;
    return { from, eligible, moving, inferredOpen: 0, reasons: [{ reason: 'awaiting_acceptance', tasks: 1 }, { reason: 'pending_wake', tasks: eligible - moving - 1 }].filter(row => row.tasks > 0), excluded: {},
      share: moving / eligible, closedTasks: i % 4 === 0 ? 1 : 0 };
  }),
  lead: hours.map(({ i, from }) => {
    const queuedMs = (6 + i % 5) * minute, agentMs = (70 + (i * 13) % 40) * minute, humanMs = (15 + (i * 7) % 25) * minute, deliveryMs = (18 + i % 7) * minute;
    const p50Ms = queuedMs + agentMs + humanMs + deliveryMs;
    const lead = { queuedMs, agentMs, humanMs, deliveryMs, milestone: 'on_site' as const, p50Ms, p90Ms: p50Ms * 2 };
    const cycle = { ...lead, humanMs: 0, p50Ms: p50Ms - humanMs, p90Ms: (p50Ms - humanMs) * 2 };
    return { from, lead, cycle, sampleCount: 6, firstPass: 0.75, milestones, releasesOnly: { lead, cycle, sampleCount: 4, firstPass: 0.75 } };
  }),
  leadMilestones: { onSite: 24 * milestones.onSite, merged: 24 * milestones.merged, done: 24 * milestones.done }, recentAgentWorkMs: 5.5 * hour, recentAgentWorkAt: clock,
  waste: hours.map(({ i, from }) => ({ from, billedUsd: 0.05, deliveredUsd: 1.2 + (i * 3 % 5) / 5, inProgressUsd: 0.6 + (i * 2 % 4) / 5, failedUsd: i % 6 === 3 ? 0.7 : 0.1,
    unattributedUsd: null, incompleteRuns: 0, releases: i % 5 === 2 ? 1 : 0, releaseCoverageReason: '' })),
};
const hostsRead = response('hosts_list', {}, { hosts: liveHosts, serverNow: clock, staleAfterMs: 90_000 }, true);
const deliveries = [
  { projectId: project, repo: 'example/synthetic', number: 41, title: 'Show the release notes on the project page', stage: 'pr_ci' as const, ago: 6 },
  { projectId: shop, repo: 'example/shop', number: 17, title: 'Speed up the product list', stage: 'releasing' as const, ago: 14 },
].map(({ ago, ...item }) => ({ ...item, url: `https://example.invalid/${item.repo}/pull/${item.number}`, since: iso(clock - ago * minute) }));
const liveEvents = closedTasks.slice(0, 5).map((done, i) => {
  const at = Date.parse(done.stateAt!);
  return { seq: 50 - i, at, firstAt: at, n: 1, kind: 'task' as const, verb: 'completed', outcome: 'ok' as const, section: 'work' as const,
    subject: 'task:' + done.id, title: done.title, actor: null, projectId: done.projectId, taskId: done.id, sessionId: null, hostId: null,
    botId: null, experimentId: null, detail: null };
});
const openGroup = (key: string, label: string) => ({ key, label, count: openTasks.filter(row => row.projectId === key).length });
const liveReads = [
  ...shared.filter(row => row.op !== 'project_list'),
  liveProjects,
  hostsRead,
  response('live_host_history', {}, hostHistory, true),
  response('executions_runners', {}, { serverNow: clock, runs: [...activeRuns, ...pastRuns],
    spend: [runSpend('today', activeRuns.length, sumOf(activeRuns.map(run => run.tokens!))), runSpend('month', 412, 96_000_000)] }, true),
  response('executions_list', { needsYou: true }, { executions: [] }, true),
  response('live_tasks', { timezone: 'UTC' }, { open: openTasks, completed: closedTasks,
    groups: [openGroup(project, 'Synthetic project'), openGroup(shop, 'Synthetic shop')] }, true),
  response('delivery_status', {}, { source: 'key', refreshedAt: date, items: deliveries, samples: [], landing: 1 }, true),
  response('executions_ci', {}, { serverNow: clock, keyed: true, jobs: [], minutesToday: [{ runner: 'ubuntu-latest', hosted: true, minutes: 18, jobs: 6 }],
    runsUncounted: 0, runners: [{ name: 'fixture-runner-1', status: 'online', busy: true, labels: ['linux'] },
      { name: 'fixture-runner-2', status: 'online', busy: false, labels: ['linux'] }], problems: [] }, true),
  response('work_stalls_view', {}, { stalls: [{ taskId: questionTask.id, code: questionTask.code!, title: questionTask.title,
    reason: 'Waits for an answer', since: midnight - 2 * hour, kind: 'question', cause: 'question' }] }, true),
  response('analytics_live_indices', { triad: true }, liveIndices, true),
  response('route_health_list', {}, { serverNow: clock, routes: hostIds.map(host => ({ host, agentKind: 'claude', account: 'fixture-claude',
    project: '', state: 'healthy' as const, lastCause: '', detail: '', failures: 0, since: iso(liveFrom), provenBy: 'run' as const, note: 'working' })) }, true),
  response('balance_summary', {}, { running: activeRuns.length, queued: 2, hostsOut: 0,
    line: { now: '5 runs on 3 hosts.', running: [{ kind: 'claude', account: 'Synthetic Claude', count: activeRuns.length }], out: [], needsOwner: [] },
    groups: [{ kind: 'task', running: activeRuns.length, queued: 2, waits: [{ reason: 'waits for a free slot', count: 2 }] }] }, true),
] satisfies FixtureResponse[];

const accessOwner = { ...me, owner: true };
const accessLimits = { windowHours: 3, from: Date.parse(date) - 3_600_000, to: Date.parse(date) + 3_600_000 };
const checkedOk = { at: midnight, ok: true, text: 'Answered.' };
const accessItems: Ops['access_status']['reply']['items'] = [
  { id: 'account:fixture-claude', group: 'subscription', name: 'Synthetic Claude', provider: 'anthropic', kind: 'claude', state: 'works', stateText: 'Works',
    holder: me.email, intake: 'in', limit: { text: '62% left this week', leftPct: 62 }, lastCheck: checkedOk,
    hosts: hostIds.map(hostId => ({ hostId, binding: 'fixture-claude', readiness: 'ready', models: 3, stateText: 'Verified', observedAt: midnight })) },
  { id: 'account:fixture-codex', group: 'subscription', name: 'Synthetic Codex', provider: 'openai', kind: 'codex', state: 'needs-login', stateText: 'Sign in again on windows',
    holder: me.email, intake: 'in', lastCheck: { at: midnight, ok: false, text: 'The sign-in expired.' }, next: { action: 'login', label: 'Sign in', hostId: 'windows', binding: 'fixture-codex' },
    hosts: [{ hostId: 'windows', binding: 'fixture-codex', readiness: 'unavailable', reason: 'auth-expired', stateText: 'The provider requires sign-in', observedAt: midnight }] },
  { id: 'connection:fixture-models', group: 'model-key', name: 'Synthetic models', provider: 'openai', kind: 'key', state: 'works', stateText: 'Works',
    keys: 1, usedBy: ['fixture-writer'], lastCheck: checkedOk },
  { id: 'connection:fixture-search', group: 'service', name: 'Synthetic search', provider: 'tavily', kind: 'key', state: 'works', stateText: 'Works',
    keys: 1, usedBy: ['fixture-writer', 'fixture-researcher'], lastCheck: checkedOk },
];
const accessKeys = ([['fixture-models', 'Synthetic models', 'openai'], ['fixture-search', 'Synthetic search', 'tavily']] as const).map(([id, name, provider]) => ({
  id, name, provider, holder: me.email, access: { projects: [project] }, intake: 'in', comment: '', createdAt: liveFrom }));
const accessSubscription: Ops['subscription_limits']['reply']['subscriptions'][number] = {
  id: 'fixture-claude', name: 'Synthetic Claude', harness: 'claude', holder: me.email, intake: 'in', switchPct: null, planWeight: 1, lowPct: null, readings: [],
  periods: [{ period: 'week', pct: 38, left: 62, status: null, resetsAt: midnight + 60 * hour, readingAt: midnight, source: 'provider', burn: null,
    pace: 'on', low: false, firstEmpty: { state: 'not-before-end', at: null }, history: [], projection: [] }] };
const accessReads = [
  ...shared.filter(row => row.op !== 'boot' && row.op !== 'me' && row.op !== 'project_list'),
  liveProjects,
  response('boot', {}, { person: 'known', me: accessOwner, settings, cursor: 0 }, true),
  response('me', {}, accessOwner),
  hostsRead,
  response('connections_list', {}, { connections: accessKeys, providers: {} }, true),
  response('subscription_limits', accessLimits, { ...accessLimits, serverNow: clock, subscriptions: [accessSubscription], pools: [] }, true),
  response('people_list', { manage: true }, { people: [] }),
  response('spend_summary', { window: { from: '2026-11-01T00:00:00.000Z', to: '2026-11-02T00:00:00.000Z' }, by: 'purpose' }, {
    by: 'purpose', totals: { measures: {}, cost: [] }, rows: [], byPurpose: [], hidden: 0, unknown: 0,
    bought: { completedTasks: 0, conversationRuns: 0, taskCost: [], conversationCost: [], byProject: [] },
  }),
  response('problems_list', { state: 'open', includeSnoozed: false, minSeverity: 'normal', limit: 200 }, { problems: [], hasMore: false }),
  response('access_status', {}, { checkedAt: clock, counts: { works: 3, needYou: 1, notAdded: 0 }, items: accessItems }, true),
  response('access_grants', {}, { grants: [filesGrant],
    servers: [{ id: 'fixture-server', address: 'server.example.invalid', enrolledAt: liveFrom, checked: { at: midnight, ok: true, version: '0.0.0' } }] }, true),
  response('local_agents', {}, { agents: [{ name: 'Fixture desk agent', machine: 'fixture-laptop', harness: 'claude', state: 'connected',
    connectedAt: liveFrom, lastOkAt: midnight - 10 * minute, connections: [{ name: 'fleet', okAt: midnight - 10 * minute, okTool: 'task_get' }], missing: [] }] }, true),
] satisfies FixtureResponse[];

function liveAccessCase(path: keyof typeof liveAccessRoutes, responses: FixtureResponse[]) {
  const { scopeKey, landmark } = liveAccessRoutes[path];
  return { scopeKey, scenario: { flow: 'open', start: path, target: path, landmark, responses } };
}

export const liveFixture = {
  version: 1, clock, cases: [
    liveAccessCase('/live', [...liveReads,
      response('history_view', { section: 'work', eventTime: true, inspect: true, limit: 20 },
        { entries: liveEvents, nextCursor: null, scopeTitle: null }, true)]),
    liveAccessCase('/live?wall', [...liveReads,
      response('history_view', { section: 'work', fold: true, excludeVerbs: ['started', 'wrote', 'placed', 'not placed'], limit: 5 },
        { entries: liveEvents, nextCursor: null, scopeTitle: null }, true)]),
  ],
};

export const systemAccessFixture = {
  version: 1, clock, cases: [liveAccessCase('/system/access', accessReads)],
};

const historyHome = '/history';
const historyLab = '/history?section=lab';
const historyFailed = '/history?kind=run&outcome=failed';
const historyLandmark = '[data-ui=app-shell] [data-ui=history] [data-ui=history-list]';

type HistoryEntry = Ops['history_view']['reply']['entries'][number];
const historyEntry: HistoryEntry = {
  seq: 1, at: clock - 1_000, firstAt: clock - 1_000, n: 1, kind: 'run', verb: 'failed', outcome: 'failed',
  section: 'work', subject: 'execution:fixture-run', title: 'Synthetic check', actor: null,
  projectId: project, taskId: null, sessionId: null, hostId: null, botId: null, experimentId: null, detail: null,
};
const historyLabEntry: HistoryEntry = {
  ...historyEntry, seq: 2, section: 'lab', kind: 'lab', verb: 'decided', outcome: 'info',
  subject: 'experiment:fixture-experiment', title: 'Synthetic experiment',
};
const historyRead = (request: Ops['history_view']['request'], entries: HistoryEntry[]) =>
  response('history_view', { ...request, inspect: true }, { entries, nextCursor: null, scopeTitle: null }, true);
const historyCount = (filter: Ops['history_summary']['request']['filter'], events: number, errors: number) =>
  response('history_summary', { filter }, { events, errors, intervals: [] });
const historyBase = { timezone: 'UTC', since: clock - 300_000 };
const historyDefault = { ...historyBase, eventTime: true };
const historyLabFilter = { timezone: 'UTC', section: 'lab' as const };
const historyRuns = { ...historyBase, kinds: ['run' as const] };
const historyFailedRuns = { ...historyRuns, outcome: 'failed' as const };
// Seed the shell's saved route so switching tabs does not introduce a preference write.
const historySettings = { ...settings, lastViews: { history: historyHome } };
const historyDefaultReads = [
  ...shared.filter(row => row.op !== 'boot' && row.op !== 'person_settings_get'),
  response('boot', {}, { person: 'known', me, settings: historySettings, cursor: 0 }, true),
  response('person_settings_get', {}, historySettings),
  historyRead(historyDefault, [historyLabEntry, historyEntry]),
  historyCount(historyBase, 2, 1),
];

export const historyFixture = {
  version: 1, clock, cases: [
    { scopeKey: 'pages/history/app-shell:default', scenario: {
      start: historyHome, target: historyHome, flow: 'open', landmark: historyLandmark, responses: historyDefaultReads,
    } },
    { scopeKey: 'pages/history/app-shell:failed-runs', scenario: {
      start: historyLab, target: historyFailed, flow: 'history-filters', landmark: historyLandmark,
      responses: [...historyDefaultReads, historyRead({ ...historyLabFilter, eventTime: true }, [historyLabEntry]),
        historyCount(historyLabFilter, 1, 1),
        response('history_suggestions', { filter: historyBase }, { period: { since: historyBase.since }, suggestions: [
          { field: 'kind', value: 'run', label: 'Runs', count: 1 },
        ] }),
        response('history_suggestions', { filter: historyRuns }, { period: { since: historyBase.since }, suggestions: [
          { field: 'kind', value: 'run', label: 'Runs', count: 1 },
        ] }),
        historyRead({ ...historyRuns, eventTime: true }, [historyEntry]), historyCount(historyRuns, 1, 1),
        historyRead({ ...historyFailedRuns, eventTime: true }, [historyEntry]), historyCount(historyFailedRuns, 1, 1)],
    } },
  ],
};
