import type { StepItem } from '../../../../../../src/index.ts';
import { msMeasured } from '../../../../../../src/index.ts';

const runId = 'fixture-archive-trial-run-23602';
export const labRunCode = 'RUN-FIX-23602';
const scope = { projectId: 'archive-fixture', runId } as const;
export const executionPath = '/executions/' + runId;
export const labRunFocus = 'lab-recorded-run';

const stepRecords = [
  { id: 'Prepare sample', slug: 'prepare', kind: 'program', executor: 'Fixture reader', ms: 4800 },
  { id: 'Read document', slug: 'read', kind: 'agent', executor: 'Sample document reader', ms: 36100 },
  { id: 'Record outcome', slug: 'record', kind: 'program', executor: 'Fixture recorder', ms: 7100 },
] as const;
type Step = { id: string; slug: string };
export type ExecutionTarget = { projectId: string; runId: string } & (
  { kind: 'pipeline_run' } | { kind: 'pipeline_step'; stepId: Step['slug'] }
);
export const trialRun: ExecutionTarget = { ...scope, kind: 'pipeline_run' };

type ReadCase = 'read' | 'denied' | 'unavailable';
export type ExecutionRead = {
  state: ReadCase;
  target: ExecutionTarget;
  step?: Step;
};

function executionAddress(path: string): ExecutionRead | undefined {
  const address = new URL(path, 'https://preview.invalid');
  if (address.pathname !== executionPath) return undefined;
  const requestedStep = address.searchParams.get('step');
  const step = stepRecords.find(row => row.slug === requestedStep);
  const mode = address.searchParams.get('fixture');
  const unsupported = (mode !== null && mode !== 'read') || (requestedStep !== null && !step);
  const state: ReadCase = mode === 'denied' ? 'denied' : unsupported ? 'unavailable' : 'read';
  const target: ExecutionTarget = step ? { ...scope, kind: 'pipeline_step', stepId: step.slug } : trialRun;
  return { state, target, step: state === 'read' ? step : undefined };
}

export type RecordedRun = {
  code: string;
  projectCode: string;
  origin: string;
  state: 'preparing' | 'running' | 'waiting' | 'succeeded' | 'failed' | 'cancelled';
  duration: ReturnType<typeof msMeasured>;
  steps: StepItem[];
};

export const runRecord: RecordedRun = {
  code: labRunCode,
  projectCode: 'ARC',
  origin: 'Document recognition · arc-docs-01@1',
  state: 'succeeded',
  duration: msMeasured(48000),
  steps: runSteps(),
};

export function readExecution(path: string): ExecutionRead {
  const addressed = executionAddress(path);
  if (!addressed) throw new Error('Unregistered run owner address');
  return addressed;
}

export function executionRoute(path: string) {
  return path.split('?')[0] === executionPath;
}

export function executionStepPath(label: string, active?: Step) {
  const next = stepRecords.find(row => row.id === label);
  return next && next.slug !== active?.slug ? executionPath + '?step=' + next.slug : executionPath;
}

function runSteps(): StepItem[] {
  return stepRecords.map(step => ({
    id: step.id, kind: step.kind, executor: step.executor, reads: '', writes: '',
    activation: 'selected',
    run: { state: 'succeeded', note: 'Fresh · this fixture run', time: msMeasured(step.ms),
      cost: { value: null, basis: 'unavailable' } },
  }));
}
