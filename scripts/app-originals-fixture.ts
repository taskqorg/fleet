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

function board<K extends 'task' | 'session'>(scopeKind: K, scopeId: string) {
  return response('work_board_get', { scopeKind, scopeId }, { scopeKind, scopeId, projectId: scopeKind === 'task' ? project : null, roster: [], messages: [], headSeq: 0,
    summary: { threadsTotal: 0, threadsByStatus: {}, tasksTotal: 0, tasksByStatus: {}, membersTotal: 0, membersByState: {},
      messagesTotal: 0, blockersCount: 0, screenshotsCount: 0, harnessCounts: {} } });
}

const conversationResponses = [
  ...shared,
  board('session', session),
  response('questions_list', { state: 'open', forPeople: true }, { questions: [] }),
  response('entity_refs', { refs: [{ kind: 'question', id: question.id }] },
    { items: [{ ref: 0, kind: 'question', id: question.id, code: 'Q-TST-1', title: text, state: 'open' }] }, true),
  response('session_view', { sessionId: session, includeQuestionArtifactIds: true }, {
    head: { id: session, code: null, title: 'Synthetic design conversation', state: 'idle', activeExecutionId: null,
      projectId: null, projectCode: null, botId: null, archivedAt: null, createdAt: Date.parse(date), cost: [], agent },
    composer: { sessionId: session, activeExecutionId: null, reason: null }, questions: [question],
    triggers: { triggers: [], presets: [], canManage: false, passMs: 0 },
    context: { sessionId: session, swarm: [], tasks: [] }, executions: { rows: [], total: 0, nextBefore: null },
  }, true),
  response('thread_entries', { key: { session }, resolve: true, full: false, limit: 100 }, {
    key: { session }, entries: [], first: null, last: null, hasBefore: false, hasAfter: false, feedCursor: 0, sessionIds: [],
  }, true),
] satisfies FixtureResponse[];

const taskResponses = [
  ...shared,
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
  response('history_view', { taskId: task }, { entries: [], nextCursor: null, scopeTitle: taskTitle }),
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

// The reply the coordinator gives a quiet day with triad: true (go/coordinator/live_indices.go, live_triad.go):
// whole past UTC hours, one Cost & Waste point per hour, no lead samples yet and no agent work in the last three hours.
const liveFrom = Date.parse('2026-10-31T00:00:00Z'), liveHours = (Date.parse(date) - liveFrom) / 3_600_000;
const liveIndices: Ops['analytics_live_indices']['reply'] = {
  from: '2026-10-31T00:00:00Z', to: date, flow: [], cost: [], notes: [],
  lead: [], leadMilestones: { onSite: 0, merged: 0, done: 0 }, recentAgentWorkMs: 0, recentAgentWorkAt: clock,
  waste: Array.from({ length: liveHours }, (_, hour) => ({
    from: new Date(liveFrom + hour * 3_600_000).toISOString().replace('.000Z', 'Z'), deliveredUsd: 0, inProgressUsd: 0,
    failedUsd: 0, unattributedUsd: null, incompleteRuns: 0, releases: 0, releaseCoverageReason: '' })),
};
const hostsRead = response('hosts_list', {}, { hosts: [], serverNow: clock, staleAfterMs: 90_000 }, true);
const liveReads = [
  ...shared,
  hostsRead,
  response('executions_runners', {}, { serverNow: clock, runs: [], spend: [] }, true),
  response('executions_list', { needsYou: true }, { executions: [] }, true),
  response('task_page', { filter: { state: ['queued', 'in_progress', 'waiting', 'held', 'paused'] }, group: 'project', groupCounts: true, limit: 200 }, { tasks: [], ...emptyPage }, true),
  response('task_page', { filter: { state: ['completed'] }, sort: '-changed', limit: 200 }, { tasks: [], ...emptyPage }, true),
  response('delivery_status', {}, { source: 'none', items: [], samples: [], landing: 0 }, true),
  response('executions_ci', {}, { serverNow: clock, keyed: false, jobs: [], minutesToday: [], runsUncounted: 0, runners: null, problems: [] }, true),
  response('work_stalls_view', {}, { stalls: [] }, true),
  response('history_view', { section: 'work', limit: 5 }, { entries: [], nextCursor: null, scopeTitle: null }, true),
  response('analytics_live_indices', { triad: true }, liveIndices, true),
  response('route_health_list', {}, { routes: [], serverNow: clock }, true),
  response('balance_summary', {}, { running: 0, queued: 0, hostsOut: 0,
    line: { now: 'Nothing running.', running: [], out: [], needsOwner: [] }, groups: [] }, true),
] satisfies FixtureResponse[];

const accessOwner = { ...me, owner: true };
const accessLimits = { windowHours: 3, from: Date.parse(date) - 3_600_000, to: Date.parse(date) + 3_600_000 };
const accessReads = [
  ...shared.filter(row => row.op !== 'boot' && row.op !== 'me'),
  response('boot', {}, { person: 'known', me: accessOwner, settings, cursor: 0 }, true),
  response('me', {}, accessOwner),
  hostsRead,
  response('connections_list', {}, { connections: [], providers: {} }, true),
  response('subscription_limits', accessLimits, { ...accessLimits, serverNow: clock, subscriptions: [], pools: [] }, true),
  response('people_list', { manage: true }, { people: [] }),
  response('spend_summary', { window: { from: '2026-11-01T00:00:00.000Z', to: '2026-11-02T00:00:00.000Z' }, by: 'purpose' }, {
    by: 'purpose', totals: { measures: {}, cost: [] }, rows: [], byPurpose: [], hidden: 0, unknown: 0,
    bought: { completedTasks: 0, conversationRuns: 0, taskCost: [], conversationCost: [], byProject: [] },
  }),
  response('problems_list', { state: 'open', includeSnoozed: false, minSeverity: 'normal', limit: 200 }, { problems: [], hasMore: false }),
  response('access_status', {}, { checkedAt: clock, counts: { works: 0, needYou: 0, notAdded: 0 }, items: [] }, true),
  response('access_grants', {}, { grants: [], servers: [] }, true),
  response('local_agents', {}, { agents: [] }, true),
] satisfies FixtureResponse[];

function liveAccessCase(path: keyof typeof liveAccessRoutes, responses: FixtureResponse[]) {
  const { scopeKey, landmark } = liveAccessRoutes[path];
  return { scopeKey, scenario: { flow: 'open', start: path, target: path, landmark, responses } };
}

export const liveFixture = {
  version: 1, clock, cases: [
    liveAccessCase('/live', liveReads),
    liveAccessCase('/live?wall', liveReads),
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
  response('history_view', request, { entries, nextCursor: null, scopeTitle: null }, true);
// Seed the shell's saved route so switching tabs does not introduce a preference write.
const historySettings = { ...settings, lastViews: { history: historyHome } };
const historyDefaultReads = [
  ...shared.filter(row => row.op !== 'boot' && row.op !== 'person_settings_get'),
  response('boot', {}, { person: 'known', me, settings: historySettings, cursor: 0 }, true),
  response('person_settings_get', {}, historySettings),
  historyRead({}, [historyLabEntry, historyEntry]),
];

export const historyFixture = {
  version: 1, clock, cases: [
    { scopeKey: 'pages/history/app-shell:default', scenario: {
      start: historyHome, target: historyHome, flow: 'open', landmark: historyLandmark, responses: historyDefaultReads,
    } },
    { scopeKey: 'pages/history/app-shell:failed-runs', scenario: {
      start: historyLab, target: historyFailed, flow: 'history-filters', landmark: historyLandmark,
      responses: [...historyDefaultReads, historyRead({ section: 'lab' }, [historyLabEntry]),
        historyRead({ kinds: ['run'] }, [historyEntry]), historyRead({ kinds: ['run'], outcome: 'failed' }, [historyEntry])],
    } },
  ],
};
