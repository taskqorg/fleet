import { createMemo } from 'solid-js';
import { readBookPath } from '../routes.ts';
import { archiveBotPath } from '../bot-entry/paths.ts';
import { botPath } from '../bot-runs/paths.ts';
import { pipelineId as archivePipeline } from '../project/paths.ts';
import { projectFacetFixture } from '../project/data.ts';

// Invented fixture values. Entity slugs and repository seed descriptions are drawn from the pinned checkout or live walk.
export const project = { id: 'fleet', code: 'FLT', name: 'Fleet' };
export const pipelinePath = '/projects/FLT/pipelines';
export const codingTaskExecutor = { pipeline: 'coding-task', step: 'implement', agent: 'coding-worker' } as const;
export const groups = [
  { key: 'methods', label: 'Methods', icon: 'rows-3' },
  { key: 'pipelines', label: 'Pipelines', icon: 'network' },
  { key: 'agents', label: 'Agents', icon: 'bot' },
  { key: 'skills', label: 'Skills', icon: 'file-text' },
] as const;
export type Group = typeof groups[number]['key'];
export const kindByGroup = { agents: 'agent', skills: 'skill', methods: 'catalogue', pipelines: 'pipeline' } as const;
export type Kind = typeof kindByGroup[Group];
type Field = { label: string; value: string; base?: string };
type Definition = {
  group: Group; id: string; name: string; head: number; detail: string; source: string;
  field: Field; inherited: Field[]; outline?: { n: number; step: string; text: string; depth: number }[];
};
const archiveDefinition = projectFacetFixture('definition_get', { kind: 'pipeline', id: archivePipeline },
  { role: 'reader', state: null, fixtures: [] })?.data as { text: string; revision: number; outline: { n: number; text: string; depth: number }[] };

export const definitions: Definition[] = [
  { group: 'agents', id: 'antigravity-researcher', name: 'antigravity-researcher', head: 3,
    detail: 'Research agent for source discovery and verification.', source: 'Active store · repository seed',
    field: { label: 'Reasoning effort', value: 'High', base: 'Default' },
    inherited: [{ label: 'Role', value: 'Researcher' }, { label: 'Tool access', value: 'Project tools' }] },
  { group: 'agents', id: codingTaskExecutor.agent, name: codingTaskExecutor.agent, head: 2,
    detail: 'Implements and verifies coding tasks.', source: 'Active store · repository seed',
    field: { label: 'Work mode', value: 'Verification required', base: 'Default' },
    inherited: [{ label: 'Role', value: 'Coding worker' }] },
  { group: 'skills', id: 'design-first-ui', name: 'design-first-ui', head: 2,
    detail: 'Design visible Fleet interface changes in isolated scene previews.', source: 'Repository skill',
    field: { label: 'Instructions', value: 'Walk the live app, then capture the private preview.' },
    inherited: [{ label: 'File', value: 'SKILL.md' }] },
  { group: 'methods', id: 'catalogue', name: 'Catalogue: web-research', head: 7,
    detail: 'Methods for finding and checking sources.', source: 'Active store · shared catalogue',
    field: { label: 'Recommended for Fleet', value: 'Basic source discovery', base: 'Shared recommendation' },
    inherited: [{ label: 'Capability', value: 'Web research' }, { label: 'Scope', value: 'Shared' }] },
  { group: 'pipelines', id: codingTaskExecutor.pipeline, name: codingTaskExecutor.pipeline, head: 3,
    detail: 'Single-agent coding task.', source: 'Active store · repository seed',
    field: { label: 'Verification', value: 'Required', base: 'Standard' },
    inherited: [{ label: 'Trigger', value: 'On demand' }, { label: 'Executor', value: 'Agent' }],
    outline: [{ n: 1, step: codingTaskExecutor.step, text: 'Implement and verify the task.', depth: 0 }] },
  { group: 'pipelines', id: 'coding-task-reviewed', name: 'coding-task-reviewed', head: 2,
    detail: 'Reviewed coding task.', source: 'Active store · repository seed',
    field: { label: 'Review', value: 'Independent review', base: 'Standard' },
    inherited: [{ label: 'Executor', value: 'Agent' }],
    outline: [{ n: 1, step: 'implement', text: 'Implement with coding-worker.', depth: 0 },
      { n: 2, step: 'review', text: 'Review and apply the findings.', depth: 0 }] },
  { group: 'pipelines', id: archivePipeline, name: archivePipeline, head: archiveDefinition.revision,
    detail: 'Synthetic document recognition definition.', source: 'ARC project sample',
    field: { label: 'Definition JSON', value: archiveDefinition.text },
    inherited: [{ label: 'Project', value: 'Archive Demo' }],
    outline: archiveDefinition.outline.map((line, index) => ({ ...line, step: 'step-' + (index + 1) })) },
  { group: 'pipelines', id: 'worker-agent', name: 'worker-agent', head: 2,
    detail: 'Run the configured worker profile.', source: 'Active store · repository seed',
    field: { label: 'Executor profile', value: 'coding-worker', base: 'Project default' },
    inherited: [{ label: 'Trigger', value: 'On demand' }],
    outline: [{ n: 1, step: 'worker', text: 'Run the worker agent.', depth: 0 }] },
];
export const runs = [
  { id: 'run-1042', label: 'Run 1042', pipelineId: 'coding-task', revision: 2, state: 'succeeded', at: '28 Nov, 17:25', cost: '$0.09' },
  { id: 'run-1041', label: 'Run 1041', pipelineId: 'coding-task', revision: null, state: 'failed', at: '28 Nov, 16:10', cost: null },
  { id: 'run-1040', label: 'Run 1040', pipelineId: 'coding-task', revision: 9, state: 'succeeded', at: '27 Nov, 10:05', cost: null },
  { id: 'run-1039', label: 'Run 1039', pipelineId: 'coding-task-reviewed', revision: 1, state: 'succeeded', at: '26 Nov, 15:40', cost: null },
  ...Array.from({ length: 16 }, (_, i) => ({
    id: 'run-' + (1037 - i), label: 'Run ' + (1037 - i), pipelineId: 'coding-task', revision: 2,
    state: i % 5 === 0 ? 'failed' as const : 'succeeded' as const, at: (25 - i) + ' Nov, 14:02', cost: null,
  })),
  { id: 'run-1038', label: 'Run 1038', pipelineId: 'worker-agent', revision: 1, state: 'succeeded', at: '26 Nov, 14:02', cost: null },
] as const;
export type Run = typeof runs[number];
export const libraryPath = (group: Group, id?: string) => '/library/' + group + (id ? '/' + id : '');
export const definitionFor = (kind: string, id: string) => definitions.find(d => kindByGroup[d.group] === kind && d.id === id);
export const codingWorkerPath = libraryPath('agents', codingTaskExecutor.agent);
export const codingWorkerReadError = (q: URLSearchParams) => q.get('cardAccess') === 'denied' || q.get('role') === 'denied'
  ? 'This agent definition is not visible in this fixture.'
  : q.get('cardAccess') === 'unavailable' || q.get('role') === 'unavailable'
    ? 'This agent definition could not be resolved in this fixture.' : undefined;
export const revisionValue = (d: Definition, revision: number) => revision === d.head ? d.field.value : (d.field.base ?? d.field.value);
export const effectiveCases = ['current', 'stale', 'missing'] as const;

const applied = [
  { name: 'Shared rules', source: 'specq', revision: 'Pinned', fields: ['Tool boundaries'] },
  { name: 'Role', source: 'Researcher', revision: 'R4', fields: ['Job instructions'] },
  { name: 'Agent definition', source: 'antigravity-researcher', revision: 'R3', fields: ['Reasoning effort'] },
  { name: 'Project override', source: 'Fleet', revision: 'R15', fields: ['Source scope'] },
];
const catalogueBots = [
  { scope: 'FLT', path: botPath },
  { scope: 'ARC', path: archiveBotPath },
] as const;
export type CatalogueBot = typeof catalogueBots[number];

type Request = { bots?: 'ready' | 'loading' | 'empty' | 'error'; kind?: string; id?: string; pipelineId?: string; runId?: string; projectId?: string; revision?: number; baseRevision?: number; content?: unknown; draft?: boolean; days?: number; message?: string;
  from?: { revision?: number; repository?: boolean }; to?: { revision?: number } };
type FixtureReply = { data?: unknown; error?: string; status: number };
const reply = (data: unknown): FixtureReply => ({ data, status: 200 });
const issue = (error: string, status: number): FixtureReply => ({ error, status });
const revisions = (d: Definition) => [d.head, d.head - 1].map((revision, index) => ({
  revision, message: index === 0 ? 'Update ' + d.field.label.toLowerCase() : 'Initial retained revision',
  actor: index === 0 ? 'Fixture architect' : 'Repository seed', at: index === 0 ? '28 Nov, 18:10' : '25 Nov, 11:30',
}));

// Local responses for this Library scene. No app service hooks or transport.
function fixtureReply(name: string, data: Request): FixtureReply {
  if (name === 'library_view') {
    if (data.bots === 'loading') return { status: 202 };
    if (data.bots === 'error') return issue('Bots could not load in this fixture.', 503);
    return reply({ agents: [], skills: [], methods: [], pipelines: [], sample: definitions,
      bots: data.bots === 'empty' ? [] : catalogueBots });
  }
  if (name === 'project_view') return reply({ pipelines: [], sample: definitions.filter(d => d.group === 'pipelines' && d.id !== archivePipeline) });
  if (name === 'project_pipeline_view') {
    const d = data.pipelineId !== archivePipeline ? definitionFor('pipeline', data.pipelineId ?? '') : undefined;
    return d ? reply({ pipelineId: d.id, revision: d.head, description: d.detail, outline: d.outline, sample: d, sampleRuns: runs.filter(r => r.pipelineId === d.id) }) : issue('Pipeline unavailable', 404);
  }
  if (name === 'pipeline_get') {
    const run = runs.find(r => r.id === data.runId);
    return data.projectId === project.id && run
      ? reply({ sample: run, definitions: run.revision !== null ? [{ kind: 'pipeline', id: run.pipelineId, revision: run.revision }] : [] })
      : issue('Run unavailable for this project', 404);
  }
  if (name === 'agent_effective') {
    const d = definitionFor('agent', data.id ?? '');
    if (!d || data.projectId !== project.id) return issue('Effective layers unavailable', 404);
    const researcher = d.id === 'antigravity-researcher';
    return reply({ layers: applied.map((l, index) => index === 2 ? { ...l, revision: 'R' + d.head, source: d.id }
      : index === 1 && !researcher ? { ...l, source: 'Coding worker' } : l),
      result: { harness: researcher ? 'Antigravity' : 'Codex', model: researcher ? 'Gemini' : 'Configured model',
        effort: researcher ? 'High' : 'Default', scope: 'Fleet sources' } });
  }
  if (name === 'agent_compatibility' && data.id !== 'antigravity-researcher')
    return reply({ rows: [{ harness: 'Codex', version: 'Unknown', state: 'Not checked', note: 'No host or account observation for this combination.' }] });
  if (name === 'agent_compatibility') return reply({ rows: [
    { harness: 'Antigravity', version: '0.3.1', state: 'Checked', note: 'Read and search tools passed on the sample host.' },
    { harness: 'Antigravity', version: 'Unknown', state: 'Not checked', note: 'No host or account observation for this combination.' },
  ] });
  const d = definitionFor(data.kind ?? '', data.id ?? '');
  if (!d) return issue('Definition unavailable', 404);
  const revision = data.revision ?? d.head;
  if (name === 'definition_get') return revisions(d).some(r => r.revision === revision)
    ? reply({ id: d.id, kind: data.kind, head: d.head, revision, text: revisionValue(d, revision), state: 'synced',
        sample: d, outline: d.outline?.map(step => ({ ...step,
          text: revision < d.head && d.id === codingTaskExecutor.pipeline ? 'Run standard checks.' : step.text })) })
    : issue('This exact revision is unavailable in the preview', 404);
  if (name === 'definition_diff') {
    const left = data.from?.revision === undefined ? d.field.base ?? d.field.value : revisionValue(d, data.from.revision);
    const right = revisionValue(d, data.to?.revision ?? d.head);
    return reply({ unified: left === right ? '' : '− ' + d.field.label + '\n- ' + left + '\n+ ' + right, fields: [] });
  }
  if (name === 'definition_history') return reply({ revisions: revisions(d), nextBefore: null });
  if (name === 'definition_usage') return reply({ sample: d.group === 'agents'
    ? [{ label: d.id === 'coding-worker' ? 'coding-task' : 'Fleet', detail: 'Recorded consumer · 30 days' }]
    : [{ label: 'Fleet', detail: 'Project pipeline · 30 days' }] });
  if (['definition_draft_put', 'definition_draft_discard', 'definition_save'].includes(name)) {
    const q = new URL(readBookPath(), 'https://preview.invalid').searchParams;
    if (d.id === archivePipeline || q.get('role') !== 'editor' || q.has('rev') || q.has('from')) return issue('This fixture is read only', 403);
  }
  if (name === 'definition_draft_put') return reply({ draft: { baseRevision: data.baseRevision }, problems: [] });
  if (name === 'definition_draft_discard') return reply({ discarded: true });
  if (name === 'definition_save') return issue('The active revision changed while you were editing.', 409);
  return issue('Operation unavailable in the Library preview', 404);
}

export function useFixture<T = unknown>(name: string, request: () => Request | null) {
  const result = createMemo(() => {
    const data = request();
    return data ? fixtureReply(name, data) : null;
  });
  return { get data() { return result()?.data as T | undefined; }, get error() { return result()?.error; } };
}

export async function writeFixture(name: string, request: Request) {
  const response = fixtureReply(name, request);
  if (response.error) throw Object.assign(Error(response.error), { status: response.status });
  return response.data;
}
