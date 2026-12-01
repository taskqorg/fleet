import { createMemo } from 'solid-js';
import { readBookPath } from '../routes.ts';

// Slugs, routes and example labels identify a synthetic Lab sample.
// All fixture authors, scores, retries, costs, dates, results and state changes are invented.
export const useCase = {
  id: 'archive:document-recognition',
  name: 'Document recognition',
  purpose: 'Classify synthetic document samples and check the extracted fields against labelled answers.',
};
export const project = { id: 'archive', code: 'ARC', name: 'ARC', color: 'blue' };
export const pipeline = 'sample-doc-classifier';
export const experimentId = '00000000-0000-4000-8000-00000000020d';
export const experiment = { id: experimentId, title: 'Document recognition comparison' };
export const experimentPath = '/lab/' + experimentId;
export const useCasePath = '/lab/use-case:' + encodeURIComponent(useCase.id);
export const collectionPath = '/lab/suite:fleet-projects';
export const launcherPath = '/lab/new?useCase=' + encodeURIComponent(useCase.id);
export const projectPath = '/projects/ARC/pipelines/' + pipeline + '?tab=experiments';
export const personalPath = '/lab/mine';
export const personalId = 'draft-document-check';
export const draftId = 'draft-archive-comparison';
export const analysisDraftId = 'draft-archive-work-analysis';

export type Mode = 'readonly' | 'editor' | 'denied' | 'empty' | 'stale';
export const modeOf = (value: string | null | undefined): Mode =>
  value === 'editor' || value === 'denied' || value === 'empty' || value === 'stale' ? value : 'readonly';
export const variants = [
  { id: 'sample-variant-a', label: 'Antigravity · Gemini', source: 'Antigravity subscription', harness: 'Antigravity', runtime: '1.2.0', model: 'Gemini', strategy: 'Candidate' },
  { id: 'baseline', label: 'Baseline', source: 'Reference pipeline', harness: 'Codex', runtime: 'Unknown', model: 'Configured model', strategy: 'Baseline' },
] as const;
export type BaseState = 'pass' | 'fail' | 'running' | 'partial';
export type Trial = {
  id: string; example: string; variant: typeof variants[number]['id']; state: BaseState;
  score: number | null; seconds: number | null; cost: number | null; reason?: string;
};
const examples = Array.from({ length: 6 }, (_, i) => 'arc-docs-0' + (i + 1) + '@1');
export const trialKey = 'arc-docs-01-agy';
export const failedKey = 'arc-docs-02-agy';
export const runningKey = 'arc-docs-03-base';
export const trials: Trial[] = examples.flatMap((example, index) => variants.map((variant, v) => {
  const id = 'arc-docs-0' + (index + 1) + (v === 0 ? '-agy' : '-base');
  const state = id === failedKey ? 'fail' : id === runningKey ? 'running' : index === 4 && v === 1 ? 'partial' : 'pass';
  return { id, example, variant: variant.id, state, score: state === 'fail' || state === 'running' ? null : v === 0 ? 1 : 0.83,
    seconds: state === 'running' ? null : (v === 0 ? 54 : 71) + index * 2, cost: v === 0 ? 0.03 : null,
    ...(state === 'fail' ? { reason: 'Extractor returned incomplete fields.' } : state === 'partial' ? { reason: 'One repeat lacks usable evidence.' } : {}) };
}));
export const report = { name: 'Field completeness', rubric: 'Document field check · R3', reviewer: 'Project assessment fixture',
  input: examples[0], trial: trialKey, conclusion: 'All labelled fields matched for this sample.', qualifier: 'One synthetic sample. Coverage across record types remains unknown.' };
export const recommendation = { scope: 'ARC · Document recognition', current: 'Baseline · R2',
  reason: 'Keep the baseline while exception handling is checked across the remaining samples.',
  source: 'Project recommendation fixture' };

type CellState = 'queued' | 'cancelled';
export type Draft = { id: string; title: string; goal: string; analysis?: { source: string; useCaseId: string; hypothesis: string } };
const cellStates = new Map<string, CellState>();
const saved: { shared?: Draft; private?: Draft; analysis?: Draft } = {};
type FixtureReply = { data?: unknown; error?: string; status: number };
const reply = (data: unknown): FixtureReply => ({ data, status: 200 });
const error = (error: string, status: number): FixtureReply => ({ error, status });
const readMode = () => modeOf(new URL(readBookPath(), 'https://lab-preview.invalid').searchParams.get('fixture'));

// Scoped Lab fixture replies. Mutations stay in the document's memory.
function fixtureReply(name: string, b: Record<string, unknown>): FixtureReply {
  const mode = modeOf(typeof b.fixture === 'string' ? b.fixture : readMode());
  if (mode === 'denied') return error('This fixture cannot read the selected Lab scope', 403);
  switch (name) {
    case 'lab_view':
      return reply({ sample: { useCase, experiment, project } });
    case 'lab_leaderboard':
      return reply({ sample: { recommendation, variants, examples } });
    case 'project_pipeline_view':
      return b.projectId === project.id && b.pipelineId === pipeline ? reply({ sample: { experiment, useCase, project } }) : error('Scoped pipeline unavailable', 404);
    case 'lab_personal_list':
      return reply({ sample: mode === 'empty' || mode === 'readonly' && !b.existing ? [] :
        [saved.private ?? { id: personalId, title: 'Document check variant', goal: 'Check unreadable cases separately.' }] });
    case 'lab_experiment_get':
      if (b.experimentId === analysisDraftId && saved.analysis) return reply({ sampleDraft: saved.analysis });
      if (b.experimentId === draftId && saved.shared) return reply({ sampleDraft: saved.shared });
      if (b.experimentId !== experimentId || mode === 'empty') return error('Experiment unavailable in this scope', 404);
      return reply({ sample: { ...experiment, trials, report, recommendation, cellStates: Object.fromEntries(cellStates) } });
    case 'pipeline_get': {
      const trial = trials.find(t => t.id === b.runId);
      return trial && b.projectId === project.id ? reply({ sample: { trial, report: trial.id === trialKey ? report : null } }) : error('Trial plan unavailable', 404);
    }
    case 'lab_experiment_create':
      if (mode !== 'editor') return error('This fixture has read-only access', 403);
      if (b.projectId !== project.id || b.pipelineId !== pipeline || typeof b.title !== 'string' || !b.title.trim()) return error('Choose a valid project, pipeline and title', 400);
      if (b.analysisRef !== undefined) {
        if (b.analysisRef !== 'archive-work-7d' || b.useCaseId !== useCase.id || typeof b.hypothesis !== 'string' || !b.hypothesis.trim())
          return error('Review the scoped source and enter a hypothesis', 400);
        saved.analysis = { id: analysisDraftId, title: b.title, goal: typeof b.goal === 'string' ? b.goal : '',
          analysis: { source: b.analysisRef, useCaseId: b.useCaseId, hypothesis: b.hypothesis } };
        return reply({ experimentId: analysisDraftId });
      }
      saved.shared = { id: draftId, title: b.title, goal: typeof b.goal === 'string' ? b.goal : '' };
      return reply({ experimentId: draftId });
    case 'lab_personal_save':
      if (mode !== 'editor' || b.submit) return error('Private editing only', 403);
      if (b.project !== project.id || b.pipeline !== pipeline || typeof b.variant !== 'string' || !b.variant.trim()) return error('Choose a valid project, pipeline and variant', 400);
      saved.private = { id: personalId, title: b.variant, goal: 'Private fixture in this document.' };
      return reply({ id: personalId, variant: b.variant, project: project.id, pipeline });
    case 'lab_cell_action': {
      if (mode !== 'editor') return error('This fixture has read-only access', 403);
      if (b.experimentId !== experimentId || typeof b.cell !== 'string') return error('Trial unavailable', 404);
      const trial = trials.find(t => t.id === b.cell), state = cellStates.get(b.cell);
      if (b.action === 'retry' && trial?.state === 'fail' && !state) { cellStates.set(b.cell, 'queued'); return reply({ state: 'queued' }); }
      if (b.action === 'cancel' && (state === 'queued' || !state && trial?.state === 'running')) { cellStates.set(b.cell, 'cancelled'); return reply({ state: 'cancelled' }); }
      return error('Trial state changed. Read the cell again.', 409);
    }
    default: return error('Operation unavailable in the Lab preview', 404);
  }
}

export function useFixture<T = unknown>(name: string, request: () => Record<string, unknown> | null) {
  const result = createMemo(() => {
    const body = request();
    return body ? fixtureReply(name, body) : null;
  });
  return { get data() { return result()?.data as T | undefined; }, get error() { return result()?.error; } };
}

export async function writeFixture<T>(name: string, data: Record<string, unknown>): Promise<T> {
  const response = fixtureReply(name, data);
  if (response.error) throw Object.assign(Error(response.error), { status: response.status });
  return response.data as T;
}
