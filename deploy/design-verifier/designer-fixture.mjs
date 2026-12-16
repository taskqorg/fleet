import { isDeepStrictEqual } from 'node:util';
import { historyFixture, liveFixture, systemAccessFixture, setupLandmarks } from '../../scripts/app-originals-fixture.ts';
import { checkSetupReplyShapes } from './designer-setup-replies.mjs';
import { imageScenarioOK, resolveImages, validateImages } from './worker/image-journey.mjs';

const maxFixture = 256 * 1024;
export const maxDesignerCases = 8;
const scope = /^[a-z0-9-]+\/[a-z0-9-]+\/[a-z0-9-]+:[a-z0-9-]+$/;
const states = new Set(['preparing','running','waiting','succeeded','failed','cancelled']);
const exactKeys = (value, keys) => value && Object.keys(value).sort().join(',') === keys;
const object = value => value && typeof value === 'object' && !Array.isArray(value);
const text = value => typeof value === 'string' && value.trim().length > 0;
const count = value => Number.isSafeInteger(value) && value >= 0;
const strings = value => Array.isArray(value) && value.every(item => typeof item === 'string');
const empty = value => Array.isArray(value) && value.length === 0;
// Project identities follow idPattern and project_code_set. access_grant_ask uses grant:<UUIDv4>.
const projectId = /^[a-z][a-z0-9-]{0,79}$/;
const grantUUID = '[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}';
const filesGrantId = new RegExp('^grant:' + grantUUID + '$');
const setupRoute = new RegExp('^/projects/([A-Z][A-Z0-9]{1,4})/setup(?:\\?grant=(grant%3A' + grantUUID + '))?$');
const grantStates = new Set(['asked', 'provisioning', 'ready', 'failed', 'declined', 'withdrawn', 'revoking', 'revoked']);
const liveAccessCases = new Map([...liveFixture.cases, ...systemAccessFixture.cases].map(item => [item.scenario.target, item]));

function appRoute(path, prefix) {
  return typeof path === 'string' && path.startsWith(prefix) && path.length <= 240 &&
    !/[\\#\x00-\x20]/.test(path) && new URL(path, 'http://fleet.invalid').href === 'http://fleet.invalid' + path;
}

export function isHistoryCase(scopeKey, scenario) {
  return scopeKey.startsWith('pages/history/') || scenario.flow === 'history-filters' ||
    [scenario.start, scenario.target].some(path => typeof path === 'string' && /^\/history(?:[/?#]|$)/.test(path));
}

export function historyCaseOK(scopeKey, scenario) {
  const reference = historyFixture.cases.find(item => item.scopeKey === scopeKey)?.scenario;
  if (!reference || ['start', 'target', 'landmark', 'flow'].some(key => scenario[key] !== reference[key]) ||
      Object.hasOwn(scenario, 'proof')) return false;

  const quiet = scenario.responses.some(({ op, request }) => op === 'history_view' && request?.excludeSection === 'system');
  const expected = quiet ? reference.responses.map(row => row.op === 'history_view' && !row.request.section ?
    { ...row, request: { ...row.request, excludeSection: 'system' } } : row) : reference.responses;
  const seen = new Set();
  for (const { op, request, reply, required } of scenario.responses) {
    const index = expected.findIndex(row => row.op === op && isDeepStrictEqual(row.request, request));
    if (index < 0 || seen.has(index) || !object(reply) || expected[index].required && required !== true ||
        op === 'history_view' && (!Array.isArray(reply.entries) || !reply.entries.length ||
          reply.entries.some(entry => !object(entry) || typeof entry.title !== 'string' ||
            request.section && entry.section !== request.section ||
            request.excludeSection === 'system' && entry.section !== 'work' && entry.section !== 'lab' ||
            request.kinds && !request.kinds.includes(entry.kind) ||
            request.outcome && entry.outcome !== request.outcome))) return false;
    seen.add(index);
  }
  return expected.every((row, index) => !row.required || seen.has(index));
}

function checkLiveAccess({ scopeKey, scenario }, reference) {
  const { start, target, landmark, responses } = scenario;
  if (start !== target || scopeKey !== reference.scopeKey || landmark !== reference.scenario.landmark ||
      Object.hasOwn(scenario, 'proof'))
    throw new Error('Live, Wall and Access must use their canonical route, scope and landmark');

  const allowed = new Set(reference.scenario.responses.map(row => row.op));
  for (const [index, row] of responses.entries()) {
    if (!allowed.has(row.op) || !object(row.reply) ||
        responses.slice(0, index).some(prior => prior.op === row.op && isDeepStrictEqual(prior.request, row.request)))
      throw new Error('Live, Wall or Access fixture contains an invalid or duplicate read');
  }
  const required = target === '/system/access' ? ['access_status', 'access_grants', 'local_agents'] :
    ['hosts_list', 'analytics_live_indices'];
  // Each required read keeps the exact request the view sends (Live asks analytics_live_indices for {triad: true}).
  const requestOf = op => reference.scenario.responses.find(row => row.op === op && row.required)?.request;
  if (['boot', ...required].some(op => !responses.some(row => row.op === op && row.required &&
      isDeepStrictEqual(row.request, requestOf(op)))))
    throw new Error('Live, Wall or Access fixture is missing a required read');
}

function checkSetupReplies(boot, context, projectsView, view, apps, project) {
  const me = boot.me;
  if (boot.person !== 'known' || !count(boot.cursor) || !object(me) ||
      !text(me.email) || !(me.name === null || typeof me.name === 'string') || !strings(me.roles) ||
      typeof me.owner !== 'boolean' || !(me.grantsVersion === null || typeof me.grantsVersion === 'string') ||
      !count(me.changeLogRetentionDays))
    throw new Error('Setup fixture is missing required boot identity or cursor data');

  const authored = context.content?.settings;
  if (context.id !== project || !object(context.settings) ||
      (Object.hasOwn(context.settings, 'id') && context.settings.id !== project) ||
      !object(authored) || authored.id !== project || !text(authored.name) || !strings(authored.contextFiles) ||
      !Array.isArray(context.content.contextFiles) || !context.content.contextFiles.every(f => text(f?.path) && typeof f.text === 'string') ||
      !Array.isArray(context.context) || !context.context.every(f => text(f?.path) && typeof f.text === 'string' && typeof f.sha256 === 'string') ||
      !strings(context.unknownKeys) || !count(context.revision) || !text(context.contentSha))
    throw new Error('Setup fixture is missing its project context or names another project');

  const projectCounts = rows => Array.isArray(rows) && rows.every(row => row?.projectId === project &&
    [row.questions, row.working, row.inFlight].every(count));
  // This fixture compares the Files grant. Unrelated rows must use the empty operation replies.
  if (!projectCounts(projectsView.catalogue) || !projectCounts(projectsView.lines) ||
      !empty(projectsView.waiting) || projectsView.waitingTotal !== 0 || !empty(projectsView.delivery) ||
      (Object.hasOwn(projectsView, 'setup') && (!object(projectsView.setup) || Object.keys(projectsView.setup).some(id => id !== project))) ||
      !['waiting', 'decisions', 'inWork', 'pipelines', 'results', 'conversations', 'delivery'].every(key => empty(view[key])) ||
      !['waitingTotal', 'inWorkTotal', 'resultsTotal', 'conversationsTotal', 'merged'].every(key => view[key] === 0) ||
      view.lastMergedAt !== null || Object.hasOwn(view, 'pm') || !empty(apps.apps))
    throw new Error('Setup fixture has incomplete or unrelated project view data');
}

function checkSetup({ scopeKey, scenario }) {
  const { start, target, landmark, responses } = scenario;
  const route = appRoute(target, '/projects/') && setupRoute.exec(target);
  const state = route?.[2] ? 'files-grant' : 'overview';
  if (!route || route[1] === 'ALL' || /[IO]/.test(route[1]) || /^[0-9A-F]+$/.test(route[1]) ||
      start !== target || scopeKey !== 'pages/projects/setup:' + state ||
      landmark !== setupLandmarks[state] || Object.hasOwn(scenario, 'proof'))
    throw new Error('Setup must use its canonical project route, scope and landmark');

  const [, code, encodedGrant] = route;
  const list = responses.find(r => r.op === 'project_list');
  const projects = list?.reply?.projects;
  const project = Array.isArray(projects) && projects.length === 1 && projects[0];
  if (project?.code !== code || typeof project.id !== 'string' || !projectId.test(project.id) || !text(project.name))
    throw new Error('Setup project list must bind the route code to one project');
  const projectRequest = { projectId: project.id };
  const reads = [
    ['boot', {}, true], ['project_list', {}, true], ['projects_view', {}, true],
    ['project_context', projectRequest, true], ['project_view', projectRequest, true],
    ['access_grants', projectRequest, true], ['project_apps', projectRequest, true],
    ['me', {}], ['person_settings_get', {}], ['nav_counts', {}], ['system_versions', {}],
    ['changes_since', {}], ['changes_since', { cursor: 0, limit: 1000 }],
  ];
  const seen = new Set();
  for (const { op, request, reply, required } of responses) {
    const index = reads.findIndex(([name, args]) => name === op && isDeepStrictEqual(request, args));
    if (index < 0 || seen.has(index) || reads[index][2] && !required || !object(reply))
      throw new Error('Setup fixture contains an invalid or duplicate read');
    seen.add(index);
  }
  if (reads.some(([, , required], index) => required && !seen.has(index)))
    throw new Error('Setup fixture is missing a required read');

  const reply = op => responses.find(r => r.op === op).reply;
  checkSetupReplies(reply('boot'), reply('project_context'), reply('projects_view'), reply('project_view'), reply('project_apps'), project.id);
  const { grants, servers } = reply('access_grants');
  const grant = Array.isArray(grants) && grants.length === 1 && grants[0];
  if (!empty(servers) || grant?.projectId !== project.id || grant.kind !== 'files' || grant.level !== 'read' ||
      typeof grant.id !== 'string' || !filesGrantId.test(grant.id) || encodedGrant && grant.id !== decodeURIComponent(encodedGrant) ||
      !grantStates.has(grant.state) || !text(grant.server) || !text(grant.requestId) || !text(grant.askedBy) ||
      typeof grant.reason !== 'string' || typeof grant.user !== 'string' || !count(grant.createdAt) || !strings(grant.recipe) ||
      (Object.hasOwn(grant, 'probe') && (!count(grant.probe?.at) || typeof grant.probe.ok !== 'boolean')) ||
      !Array.isArray(grant.scope?.paths) || !grant.scope.paths.length ||
      !grant.scope.paths.every(path => typeof path === 'string' && path.startsWith('/')))
    throw new Error('Setup fixture must contain the routed project’s Files grant');
  checkSetupReplyShapes(responses);
  const boot = reply('boot');
  const fallback = responses.find(r => r.op === 'person_settings_get')?.reply;
  if ((!boot.settings && !fallback) || [boot.settings, fallback].some(settings => settings && settings.email !== boot.me.email))
    throw new Error('Setup fixture must provide a settings source for the boot identity');
  return { id: project.id, code, grant };
}

// Synthetic database model, not a claim about production. These records model
// ThreadMembersOfTask, ThreadComposerSessions and SessionViewExecutions.
function modeledComposer(proof, id, project, task, sessionIds) {
  if (!exactKeys(proof, 'runs,sessions') || !Array.isArray(proof.sessions) || !Array.isArray(proof.runs) ||
      proof.sessions.length > 64 || proof.runs.length > 256) throw new Error('Conversation needs complete modeled sessions and runs');
  const sessions = new Map();
  for (const s of proof.sessions) {
    if (!exactKeys(s, 'archivedAt,createdAt,firstTaskId,id,projectId,taskId') || typeof s.id !== 'string' || !s.id ||
        sessions.has(s.id) || !Number.isSafeInteger(s.createdAt) ||
        !(s.archivedAt === null || Number.isSafeInteger(s.archivedAt))) throw new Error('Invalid modeled session');
    sessions.set(s.id, s);
  }
  const current = sessions.get(id);
  if (!current || current.projectId !== project || (!task && (current.taskId !== null || current.firstTaskId !== null)) ||
      (task && current.taskId !== task && !(current.taskId === null && current.firstTaskId === task)))
    throw new Error('Modeled current session is outside the thread');
  const seen = new Set(); let last = -1;
  for (const r of proof.runs) {
    if (!exactKeys(r, 'id,kind,observation,projectId,seq,sessionId,state,taskId') || r.kind !== 'agent_run' ||
        typeof r.id !== 'string' || !r.id || seen.has(r.id) || !sessions.has(r.sessionId) || !states.has(r.state) ||
        !['confirmed','unconfirmed'].includes(r.observation) || !Number.isSafeInteger(r.seq) || r.seq <= last)
      throw new Error('Invalid modeled agent run');
    const owner = sessions.get(r.sessionId);
    if (task ? !(r.taskId === task || r.taskId === null && (owner.taskId === task || owner.taskId === null && owner.firstTaskId === task)) : r.sessionId !== id || r.taskId !== null)
      throw new Error('Modeled run is outside the thread');
    seen.add(r.id); last = r.seq;
  }
  const memberSessions = new Set(proof.runs.map(r => r.sessionId));
  if (new Set(sessionIds).size !== sessionIds.length || sessionIds.some(x => !memberSessions.has(x)) ||
      memberSessions.size !== sessionIds.length) throw new Error('Thread run membership differs from modeled records');
  const eligible = task ? [...sessions.values()].filter(s => s.projectId === project && s.archivedAt === null &&
    (s.taskId === task || s.taskId === null && (s.id === id || memberSessions.has(s.id))))
    .sort((a,b) => b.createdAt - a.createdAt || b.id.localeCompare(a.id)) : [sessions.get(id)].filter(Boolean);
  const ids = new Set(eligible.map(s => s.id));
  const active = [...proof.runs].reverse().find(r => ids.has(r.sessionId) && r.observation === 'confirmed' &&
    !['succeeded','failed','cancelled'].includes(r.state) && (!task || r.state === 'running' && r.projectId === project));
  return { target: active?.sessionId ?? eligible[0]?.id ?? null, active: active?.id ?? null,
    latest: [...proof.runs].reverse().find(r => r.sessionId === id) };
}

export function checkFixture(fixture) {
  if (fixture?.version === 2) {
    checkImageFixture(fixture);
    return;
  }
  if (!exactKeys(fixture, 'cases,clock,version') || fixture.version !== 1 ||
      !Number.isSafeInteger(fixture.clock) ||
      fixture.clock < 946684800000 || fixture.clock > 4102444800000 ||
      !Array.isArray(fixture.cases) || !fixture.cases.length || fixture.cases.length > 2 ||
      new Set(fixture.cases.map(c => c?.scopeKey)).size !== fixture.cases.length ||
      Buffer.byteLength(JSON.stringify(fixture)) > maxFixture)
    throw new Error('Expected a bounded version 1 synthetic fixture');

  const setup = [];
  for (const item of fixture.cases) {
    const scenario = item?.scenario;
    if (!exactKeys(item, 'scenario,scopeKey') || typeof item.scopeKey !== 'string' || !scope.test(item.scopeKey) ||
        !(exactKeys(scenario, 'flow,landmark,responses,start,target') || exactKeys(scenario, 'flow,landmark,proof,responses,start,target')) ||
        typeof scenario.landmark !== 'string' || !scenario.landmark.trim() || scenario.landmark.length > 240 ||
        /[\u0000-\u001f\u2028\u2029]/.test(scenario.landmark) ||
        !Array.isArray(scenario.responses) || scenario.responses.length > 48 ||
        !scenario.responses.every(f => exactKeys(f, 'op,reply,request,required') && typeof f.required === 'boolean' &&
          typeof f.op === 'string' && /^[a-z_]{1,60}$/.test(f.op) && f.request && typeof f.request === 'object' && !Array.isArray(f.request) &&
          Buffer.byteLength(JSON.stringify(f.request)) <= 64 * 1024))
      throw new Error('Invalid normal app case or operation replies');
    if (isHistoryCase(item.scopeKey, scenario)) {
      if (!historyCaseOK(item.scopeKey, scenario)) throw new Error('History must use its canonical route, scope, landmark and fixture reads');
      continue;
    }
    if (scenario.flow === 'open') {
      const reference = liveAccessCases.get(scenario.target);
      if (reference) checkLiveAccess(item, reference);
      else setup.push(checkSetup(item));
      continue;
    }
    const task = scenario.flow === 'task-details';
    if (!task && scenario.flow !== 'direct' ||
        ![scenario.start, scenario.target].every(path => task ?
          appRoute(path, '/projects/') && /^\/projects\/[A-Za-z0-9_-]+\/tasks\/T-[A-Za-z0-9-]+$/.test(path) :
          appRoute(path, '/conversations/')) ||
        scenario.start !== scenario.target ||
        !scenario.responses.some(r => r.required && r.op === (task ? 'task_get' : 'session_view')) ||
        !scenario.responses.some(r => r.required && r.op === 'boot'))
      throw new Error('The case must prove a supported read at its normal route');
    if (!task) {
      const match = /^\/conversations\/([A-Za-z0-9_-]+)$/.exec(scenario.target);
      if (!match) throw new Error('Conversation route must name a single conversation');
      const code = /^C-[A-Z0-9]+-\d+$/i.test(match[1]) ? match[1] : null;
      const resolved = code && scenario.responses.find(r => r.required && r.op === 'entity_resolve' && String(r.request.code).toUpperCase() === code.toUpperCase());
      if (code && (!resolved || String(resolved.reply?.code).toUpperCase() !== code.toUpperCase() || resolved.reply?.type !== 'C'))
        throw new Error('Conversation code must resolve to the displayed conversation');
      const id = code ? resolved.reply.id : match[1];
      const view = scenario.responses.find(r => r.required && r.op === 'session_view' && r.request.sessionId === id);
      if (typeof id !== 'string' || !id || !view || view.reply?.head?.id !== id)
        throw new Error('Conversation route, request and returned head must identify the same conversation');
      const reply = view.reply, target = reply.composer?.sessionId;
      if (!reply.composer || (target != null && (typeof target !== 'string' || !target)) ||
          reply.context?.sessionId !== id || !Array.isArray(reply.questions) ||
          reply.questions.some(q => typeof q?.sessionId !== 'string' || !q.sessionId || (q.sessionId !== id && q.sessionId !== target)))
        throw new Error('Conversation context and questions must belong to the visible session or its composer target');
      const entries = scenario.responses.find(r => r.required && r.op === 'thread_entries' &&
        r.request.key?.session === id && r.request.resolve === true &&
        (r.reply?.key?.session === id || typeof r.reply?.key?.task === 'string'));
      if (!entries || !Array.isArray(entries.reply.sessionIds))
        throw new Error('The conversation must include its actual thread key');
      const threadTask = entries.reply.key.task;
      const rows = reply.executions?.rows;
      if (!Array.isArray(rows) || !Number.isSafeInteger(reply.executions?.total) || reply.executions.total < rows.length ||
          view.request.executionsBefore != null || !rows.every(r => Number.isSafeInteger(r.seq)))
        throw new Error('Conversation needs its latest visible execution page');
      const proof = scenario.proof;
      let model;
      if (!proof && !threadTask && reply.executions.total === 0 && entries.reply.sessionIds.length === 0) {
        model = { target: id, active: null, latest: undefined };
      } else {
        model = modeledComposer(proof, id, reply.head.projectId, threadTask, entries.reply.sessionIds);
      }
      if ((target ?? null) !== model.target || (reply.composer.activeExecutionId ?? null) !== model.active)
        throw new Error('Composer target or active run differs from modeled thread records');
      const visibleAgent = rows.find(r => r.kind === 'agent_run');
      if (visibleAgent && (!model.latest || visibleAgent.id !== model.latest.id || visibleAgent.state !== model.latest.state || visibleAgent.seq !== model.latest.seq))
        throw new Error('Visible latest agent differs from modeled records');
      if (!visibleAgent && model.latest && (!rows.length || !rows.every(row => row.seq > model.latest.seq) || reply.executions.total <= rows.length))
        throw new Error('Modeled latest agent is not behind the page boundary');
      const expectedState = model.latest?.state ?? 'idle';
      const expectedActive = visibleAgent && ['preparing','running','waiting'].includes(visibleAgent.state) ? visibleAgent.id : null;
      if (reply.head.state !== expectedState || (reply.head.activeExecutionId ?? null) !== expectedActive)
        throw new Error('Conversation state must match its newest modeled agent run');
    }
    if (item.scopeKey !== (task ? 'pages/tasks/app-shell:details' : 'pages/conversations/app-shell:default'))
      throw new Error('Case scope must match the normal route');
    if (task) {
      const [, , projectCode, , taskCode] = scenario.target.split('/');
      const resolved = scenario.responses.find(r => r.required && r.op === 'entity_resolve' && r.request.code === taskCode);
      const details = scenario.responses.find(r => r.required && r.op === 'task_get' && r.request.taskId === resolved?.reply?.id);
      const projectList = scenario.responses.find(r => r.op === 'project_list' &&
        r.reply?.projects?.some(p => p.code === projectCode && p.id === details?.reply?.projectId));
      if (!resolved || resolved.reply.code !== taskCode || resolved.reply.type !== 'T' ||
          !details || details.reply.id !== resolved.reply.id || !projectList)
        throw new Error('Task route, resolved code, project and Details fixture must name the same task');
    }
  }
  if (setup.length === 2) {
    if (!isDeepStrictEqual(setup[0], setup[1]))
      throw new Error('Setup overview and selected Files grant must describe the same project and grant');
  }
}

function imageScenario(item) {
  const { start, target, responses, flow } = item.scenario;
  return { start, target, responses, ...item.journey, surface: flow === 'task-details' ? 'task' : 'conversation' };
}

function checkImageFixture(fixture) {
  if (!exactKeys(fixture, 'cases,clock,images,version') || !Array.isArray(fixture.cases) ||
      fixture.cases.length !== maxDesignerCases ||
      new Set(fixture.cases.map(item => item?.scopeKey)).size !== fixture.cases.length ||
      Buffer.byteLength(JSON.stringify(fixture)) > maxFixture)
    throw new Error('Expected the eight-case version 2 normal-route image fixture');
  validateImages(fixture.images);
  for (const item of fixture.cases) {
    if (!exactKeys(item, 'journey,scenario,scopeKey') || !item.scenario ||
        !(exactKeys(item.journey, 'entry,flow,image,resultCode,resultTitle') ||
          exactKeys(item.journey, 'entry,flow,image,resultCode,resultTitle,thumbnail')))
      throw new Error('Invalid fixed image journey');
    const image = imageScenario(item);
    const area = image.surface === 'task' ? 'tasks' : 'conversations';
    const baseScope = 'pages/' + area + '/app-shell:' + (area === 'tasks' ? 'details' : 'default');
    checkFixture({ version: 1, clock: fixture.clock, cases: [{ scopeKey: baseScope, scenario: item.scenario }] });
    if (!imageScenarioOK(image) || item.scopeKey !== 'pages/' + area + '/image-viewer:' + image.flow.slice('image-'.length))
      throw new Error('Image scope must match its normal route and fixed gesture');
    const media = resolveImages(image, fixture.images);
    const resultID = media.image.path.split('/').at(-1);
    const thumbnailID = media.thumbnail?.path.split('/').at(-1);
    if (image.surface === 'conversation' && !image.responses.some(row => row.op === 'session_view' && row.required &&
        row.request.includeQuestionArtifactIds === true && row.reply?.questions?.some(q => q.artifactIds?.includes(resultID))))
      throw new Error('Image fixture must opt in to Conversation question artifact IDs');

    const matchesResult = result => result?.kind === 'result' && result.id === resultID &&
      result.code === image.resultCode && result.title === image.resultTitle &&
      result.state === 'stored' && result.mediaType === 'image/png' &&
      (thumbnailID ? result.preview?.view === 'image' && result.preview.resultId === thumbnailID :
        !result.preview || result.preview.resultId === resultID);
    const matchesRef = ref => ref?.id === resultID || ref?.kind === 'result' && ref.code === image.resultCode;
    if (!image.responses.some(row => row.op === 'entity_refs' && row.required &&
        Array.isArray(row.reply?.items) && row.reply.items.some(result =>
          matchesResult(result) && Number.isInteger(result.ref) && matchesRef(row.request.refs?.[result.ref]))) ||
        image.entry === 'entity' && !image.responses.some(row => row.op === 'entity_card' && row.required &&
          matchesRef(row.request) && matchesResult(row.reply)))
      throw new Error('Image fixture must resolve the selected stored result and exact preview through normal operations');
  }
}

export function designerRenderScenario(item, fixture) {
  if (fixture.version === 1) return item.scenario;
  const scenario = imageScenario(item);
  return { ...scenario, ...resolveImages(scenario, fixture.images), landmark: item.scenario.landmark };
}
