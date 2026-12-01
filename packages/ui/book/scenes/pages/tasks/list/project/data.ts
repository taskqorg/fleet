import type { Ops } from '../../../../../../src/index.ts';
import { now, stamp, prTitle, projectId, resultCode, taskCode, taskId } from './model.ts';
import { archiveId, fleetId, fixtureMethod, outputCode, outputId, pipelineId, simulatedFile } from './paths.ts';

const settings = { environments: [{ hostId: 'fixture-linux' }], roles: { pm: 'fixture-pm' } };
export const archive = { id: archiveId, code: 'ARC', name: 'Archive Demo', description: 'Document recognition', color: 'sky', settings };
export const fleet = { id: fleetId, code: 'FLT', name: 'Fleet', description: 'Project activity', color: 'rose', settings };
export const resultFixtureId = '00000000-0000-4000-8000-000000000202';
const taskDAM = { id: '00000000-0000-4000-8000-000000000213', code: 'T-ARC-8187', projectId: archiveId,
  title: 'Check the sample recognition output', state: 'in_progress', priority: 'normal', sessionId: null,
  stateAt: stamp, updatedAt: stamp, changedAt: stamp, createdAt: stamp, agent: 'Fixture worker', count: 1,
  progress: { executions: 1, byState: { running: 1 } }, cost: [], questions: [], dependencies: [],
  executions: [], sortKey: [archiveId, stamp, 'T-ARC-8187'] };
const taskTST = { ...taskDAM, id: taskId, code: taskCode, title: prTitle, projectId, state: 'paused', pauseReason: 'held',
  heldByName: 'Fixture holder', sortKey: [projectId, stamp, taskCode] };
const older = (min: number) => +now - min * 60_000;
const experiment = (i: number, goal: string) => ({
  id: 'experiment-fixture-' + i, goal, state: 'completed', variants: ['Baseline', 'Structured review'],
  createdAt: new Date(older(60 * 24 * i)).toISOString(), updatedAt: new Date(older(60 * 24 * i)).toISOString(), decidedAt: null,
});
const experiments = [
  experiment(1, 'Compare structured field extraction on the synthetic sample'),
  experiment(2, 'Check border cases for formatted labels'),
  experiment(3, 'Compare plain text and labelled records'),
];
const ranking = [
  { variantLabel: 'Structured review', pipelineId, scoreMean: .94, succeededTrials: 5, trials: 5,
    failedTrials: 0, wallMsMedian: 34000, costUsd: .15, latestExperimentId: experiments[0].id },
  { variantLabel: 'Baseline', pipelineId: 'fixture-baseline', scoreMean: .79, succeededTrials: 4, trials: 5,
    failedTrials: 1, wallMsMedian: 19000, costUsd: .1, latestExperimentId: experiments[1].id },
];
const group = {
  capability: 'document-recognition', useCaseId: 'archive:document-recognition', inUse: fixtureMethod, inUseSource: 'project',
  pipelines: [
    { pipelineId, methodId: fixtureMethod, name: 'Document recognition', status: 'recommended', trials: 5, best: ranking[0], lastAt: new Date(older(60)).toISOString() },
    { pipelineId: 'fixture-baseline', methodId: 'fixture-baseline', name: 'Baseline reader', status: 'experimental', trials: 5, best: ranking[1], lastAt: new Date(older(180)).toISOString() },
  ], experiments: experiments.length,
};
const heldView = { ...group, useCaseId: null };
const question = {
  id: '00000000-0000-4000-8000-000000000214', code: 'Q-ARC-8188', projectId: archiveId, taskId: taskDAM.id,
  executionId: null, sessionId: null, text: 'Review the sample recognition criteria', options: ['Reviewed', 'Needs changes'],
  askedBy: 'Fixture agent', askedAt: new Date(older(52)).toISOString(), answer: null, answeredBy: null, answeredAt: null, state: 'open',
  kind: 'operator_decision', addressedTo: 'other-reader@example.invalid',
};
export const outputText = JSON.stringify({ summary: 'Synthetic recognition output', records: [{ file: simulatedFile.name, label: 'Harbor north gate', status: 'Sample only' }] }, null, 2) + '\n';
export const outputArtifact = { id: outputId, code: outputCode, projectId: archiveId, taskId: null, executionId: null,
  name: 'output.json', summary: 'Synthetic recognition output', mediaType: 'application/json', size: new TextEncoder().encode(outputText).length,
  state: 'stored', copies: [], createdAt: older(20), scope: 'project', availability: 'available', seq: 235,
  sha256: '', required: false, role: 'original', error: null, legacyId: null, derivedFromArtifactId: null, previousArtifactId: null };
const receipt = { ...outputArtifact, id: resultFixtureId, code: resultCode, projectId, taskId, executionId: null, taskCode,
  name: 'delivery-receipt.txt', summary: 'Delivery receipt result', mediaType: 'text/plain', size: 28 };
const evidence = (id: string) => ({
  id: '00000000-0000-4000-8000-000000000215', projectId: id, code: id === projectId ? 'C-TST-9001' : 'C-ARC-8189',
  state: 'idle', profileId: 'fixture-pm', title: 'Discuss the sample with the PM', activityAt: new Date(older(45)).toISOString(),
});
const noWork = { waiting: [], waitingTotal: 0, decisions: [], inWork: [], inWorkTotal: 0, pipelines: [], results: [], resultsTotal: 0,
  conversations: [], conversationsTotal: 0, delivery: [], merged: 0, lastMergedAt: null };
const pr = {
  projectId, repo: 'example/harbor', number: 41, stage: 'mq_wait', title: prTitle, opened: stamp, since: new Date(older(28)).toISOString(),
};
const workCounts = [
  { projectId: archiveId, questions: 1, working: 1, inFlight: 2 },
  { projectId, questions: 0, working: 1, inFlight: 1 },
  { projectId: fleetId, questions: 0, working: 0, inFlight: 1 },
];
const outline: Ops['project_pipeline_view']['reply']['outline'] = [
  { n: 1, depth: 0, text: 'Read the synthetic document from the project input' },
  { n: 2, depth: 0, text: 'Extract the label and preserve the source filename' },
  { n: 3, depth: 0, text: 'Write one JSON record for each input' },
] as Ops['project_pipeline_view']['reply']['outline'];

const event = (seq: number, projectId: string, min: number, title: string, kind: string, verb: string, ref: Record<string, unknown> = {}) => ({
  seq, at: older(min), firstAt: older(min), n: 1, kind, verb, outcome: kind === 'lab' ? 'ok' : 'info',
  section: kind === 'lab' ? 'lab' : 'projects', subject: 'fixture-' + seq, title, actor: 'Fixture operator',
  projectId, taskId: null, sessionId: null, hostId: null, botId: null, experimentId: null, detail: {}, ...ref,
});
const history = [
  event(13, archiveId, 16, 'Recognition settings', 'settings', 'updated'),
  event(12, fleetId, 18, 'Project definition', 'settings', 'updated'),
  event(11, projectId, 24, prTitle, 'task', 'paused', { taskId }),
  event(10, archiveId, 135, 'Sample recognition', 'lab', 'completed', { experimentId: experiments[0].id }),
  event(9, archiveId, 1500, 'Baseline sample comparison', 'lab', 'completed', { experimentId: experiments[1].id }),
  event(8, archiveId, 3000, 'Plain text comparison', 'lab', 'completed', { experimentId: experiments[2].id }),
];
type Body = Record<string, unknown>;
type Row = Record<string, unknown>;
type Answer = { data: unknown; status?: number };
const answer = (data: unknown, status = 200): Answer => ({ data, status });
const failed = (message: string, status: number) => answer({ message }, status);
const catalogueById = new Map([archive, fleet].map(p => [p.id,p]));
const pending = new Map<string, { projectId: string; revision: number; contentSha: string }>();
let added: Row | null = null;
let ran = false;
const runRequests = new Set<string>();
const runId = 'fixture-project-pipeline-run-235';

export function projectFacetFixture(op: string, req: Body, opts: { role: 'holder' | 'reader'; state: string | null; fixtures: Row[] }): Answer | undefined {
  const { role, state } = opts;
  const scoped = req.projectId;
  switch (op) {
    case 'project_list':
      return answer({ projects: state === 'empty-catalogue' ? [] : [...opts.fixtures, archive, fleet, ...(added && role === 'holder' ? [added] : [])] });
    case 'projects_view': {
      const empty = state === 'empty-catalogue';
      const projects = req.projectIds;
      const selected = (id: string) => !Array.isArray(projects) || projects.includes(id);
      return answer({ catalogue: empty ? [] : workCounts, lines: empty ? [] : workCounts.filter(c => selected(c.projectId)),
        waiting: !empty && selected(archiveId) ? [question] : [], waitingTotal: !empty && selected(archiveId) ? 1 : 0,
        delivery: !empty && selected(projectId) ? [pr] : [] });
    }
    case 'project_view': {
      if (state === 'unavailable') return failed('Project observation unavailable in this fixture.', 503);
      if (state === 'empty' || scoped === fleetId || scoped === added?.id) return answer(noWork);
      if (scoped === archiveId) return answer({ ...noWork, waiting: [question], waitingTotal: 1, inWork: [taskDAM], inWorkTotal: 1,
        pipelines: [group], conversations: [evidence(archiveId)], conversationsTotal: 1,
        results: [outputArtifact], resultsTotal: 1 });
      if (scoped === projectId) return answer({ ...noWork, inWork: [taskTST], inWorkTotal: 1, pipelines: [heldView],
        results: [receipt], resultsTotal: 1, conversations: [evidence(projectId)], conversationsTotal: 1, delivery: [pr] });
      return answer(noWork);
    }
    case 'project_context':
    case 'project_detail': {
      const p = catalogueById.get(String(scoped)) ?? (added?.id === scoped && role === 'holder' ? added : undefined);
      return p ? answer({ ...p, revision: 1, contentSha: 'f'.repeat(64), content: { settings: { ...p, ...(p.settings as Row ?? {}) }, contextFiles: [] },
        context: [], unknownKeys: [], settings: p.settings ?? {} }) : undefined;
    }
    case 'project_pipeline_view': {
      if (state === 'unavailable') return failed('The pipeline source did not answer in this fixture.', 503);
      if (state === 'missing' || ![archiveId,projectId].includes(String(scoped)) || ![pipelineId,'fixture-baseline'].includes(String(req.pipelineId)))
        return failed('Pipeline not found for this project', 404);
      const empty = state === 'empty';
      const active = req.pipelineId === pipelineId;
      return answer({ pipelineId: req.pipelineId, description: 'Read an invented label file and return one structured record per input.',
        reads: 'Document files', returns: 'JSON records', outline: empty ? [] : outline, revision: 2,
        method: active && scoped === archiveId && !empty ? fixtureMethod : null, capability: 'document-recognition', inUse: active,
        useCaseId: scoped === archiveId ? group.useCaseId : null, ranking: empty ? [] : ranking, experiments: empty ? [] : experiments,
        use: [] });
    }
    case 'history_view': {
      if (req.taskId || req.sessionId) return undefined;
      if (state === 'unavailable') return failed('History observation unavailable in this fixture.', 503);
      const ids = req.projectIds, kinds = req.kinds;
      return answer({ nextCursor: null, scopeTitle: null, entries: state === 'empty' ? [] : history.filter(row =>
        (!Array.isArray(ids) || ids.includes(row.projectId)) && (!Array.isArray(kinds) || kinds.includes(row.kind))) });
    }
    case 'project_create': {
      if (role !== 'holder') return failed('The fixture reader has no create grant.', 422);
      if (typeof req.requestId !== 'string') return failed('Missing fixture request identity.', 400);
      const cached = pending.get(req.requestId);
      if (cached) return answer(cached);
      const content = req.content as { settings?: Row } | undefined;
      const settings = content?.settings;
      if (!settings || typeof req.id !== 'string' || !/^[a-z][a-z0-9-]{1,29}$/.test(req.id) || typeof settings.name !== 'string' || !settings.name.trim())
        return failed('Enter a name and a project ID using 2–30 lowercase letters, digits or hyphens.', 400);
      if (opts.fixtures.some(x=>x.id===req.id) || catalogueById.has(req.id) || added)
        return failed('This fixture already has a project with that identity, or its one simulated create is already stored.', 409);
      added = { id: req.id, code: 'NEW', name: settings.name.trim(), description: settings.description, domain: settings.domain, color: 'sand', settings: {} };
      const write = { projectId: req.id, revision: 1, contentSha: 'f'.repeat(64) };
      pending.set(req.requestId,write);
      return answer(write);
    }
    case 'pipeline_run': {
      const inputs = req.inputs as { path?: string; artifactId?: string }[] | undefined;
      if (role !== 'holder' || scoped !== archiveId || req.methodId !== fixtureMethod || inputs?.length !== 1 ||
        inputs[0].artifactId !== simulatedFile.id || !inputs[0].path?.endsWith(simulatedFile.name))
        return failed('This fixture runs only its generated sample file under the holder role.', 422);
      if (typeof req.requestId !== 'string' || !req.requestId) return failed('Missing fixture request identity.', 400);
      const replay = runRequests.has(req.requestId);
      runRequests.add(req.requestId);
      ran = true;
      if (state === 'retry-after-admission' && !replay) return failed('Simulated reply lost after admission. Retry the same request.', 503);
      return answer({ id: runId, state: 'succeeded' });
    }
    case 'pipeline_get':
      if (req.runId !== runId || scoped !== archiveId || !ran) return failed('No simulated run for this project.', 404);
      return answer({ id: runId, state: 'succeeded', startedAt: older(1), durationMs: 3500,
        definition: { steps: [{id:'read', kind:'api', description:'Read generated input'}, {id:'record', kind:'api', description:'Write sample record'}] },
        plan: { entries: ['read','record'].map(id => ({id, activation: 'ready', execution: { state:'succeeded', durationMs: id==='read'?900:2600 }})) },
        canonicalResult: { stepId:'record', artifact: { artifactId: outputId } } });
    case 'artifact_list': {
      const include = req.projectIds, exclude = req.excludeProjectIds;
      const q = typeof req.q === 'string' ? req.q.toLowerCase().trim() : '';
      const rows = [outputArtifact, receipt].filter(row =>
        (!req.projectId || req.projectId === row.projectId) && (!Array.isArray(include) || include.includes(row.projectId)) &&
        (!Array.isArray(exclude) || !exclude.includes(row.projectId)) && (!req.taskId || ('taskId' in row && row.taskId === req.taskId)) &&
        (!req.mediaType || row.mediaType.startsWith(String(req.mediaType))) && (!q || [row.name,row.summary,row.code].join(' ').toLowerCase().includes(q)));
      const artifacts = Array.isArray(req.states) && !req.states.includes('stored') ? [] : rows;
      return answer({ artifacts, nextBefore: null, counts: { stored: rows.length } });
    }
    case 'artifact_get': return req.artifactId === outputId ? answer(outputArtifact) : undefined;
    case 'entity_resolve':
      if (req.code === outputCode) return answer({ id: outputId, currentCode: outputCode, code: outputCode, type: 'R', superseded: false });
      if (req.code === taskDAM.code) return answer({ id: taskDAM.id, currentCode: taskDAM.code, code: taskDAM.code, type: 'T', superseded: false });
      return undefined;
    case 'entity_card':
      if (req.id === archiveId || req.code === 'ARC') return answer({ ...archive, id:archiveId, uuid:archiveId, kind:'project', title:archive.name, state:null, facts:[] });
      if (req.id === fleetId || req.code === 'FLT') return answer({ ...fleet, id:fleetId, uuid:fleetId, kind:'project', title:fleet.name, state:null, facts:[] });
      if (req.code === outputCode || req.id === outputId)
        return answer({ ...outputArtifact, uuid: outputId, type: 'R', kind: 'result', title: outputArtifact.summary, facts: [] });
      if (req.code === taskDAM.code || req.id === taskDAM.id)
        return answer({ ...taskDAM, uuid: taskDAM.id, type: 'T', kind: 'task', facts: [] });
      return undefined;
    case 'task_page': {
      const f = (req.filter as { projectId?: string[] } | undefined)?.projectId;
      const rows = [taskTST,taskDAM].filter(t => !f?.length || f.includes(t.projectId));
      return answer({ tasks: rows, nextAfter: null, counts: { paused: Number(rows.includes(taskTST)), in_progress: Number(rows.includes(taskDAM)) }, total: rows.length, groups: [] });
    }
    case 'task_get': return req.taskId === taskDAM.id ? answer({ ...taskDAM, openQuestions: 0 }) : undefined;
    case 'definition_get': {
      if (req.kind !== 'pipeline' || req.id !== pipelineId) return undefined;
      const content = { id:pipelineId, version:2, resultStep:'record', description:'Read synthetic labels and write JSON records.',
        steps:[{ id:'read', kind:'api', tool:'fixture-read' },{ id:'record', kind:'api', tool:'fixture-record' }] };
      return answer({ kind:'pipeline', id:pipelineId, path:'Document recognition', scope:'shared', revision:2, head:2,
        state:'in-sync', text:JSON.stringify(content,null,2), content:{pipeline:content}, meta:{revision:2,message:'Synthetic definition fixture'}, outline });
    }
    case 'list_spend': return answer({ rows: [] });
    case 'access_grants': return answer({ servers: [], grants: [] });
    case 'project_apps': return answer({ apps: [] });
  }
}
