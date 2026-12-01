import type { EntityCardSource } from '../../../../../../src/index.ts';
import { bookOpenContext, readBookPath } from '../routes.ts';

const trialId = 'arc-docs-01-agy';
const experimentPath = '/lab/00000000-0000-4000-8000-00000000020d';
export const outcomeFocus = 'lab-recorded-outcome';
export const outcomeReturn = experimentPath + '?tab=trials&filter=pass&trial=' + trialId + '&pane=plan';

export const outcome = {
  code: 'R-ARC-8180',
  id: '00000000-0000-4000-8000-00000000020e',
  project: 'ARC',
  path: '/projects/ARC/results/R-ARC-8180',
  title: 'Synthetic document recognition outcome',
  name: 'sample-outcome.json',
  example: 'arc-docs-01@1',
  variant: 'Antigravity · Gemini',
} as const;

export const outcomeText = JSON.stringify({
  summary: outcome.title,
  example: outcome.example,
  variant: outcome.variant,
  state: 'Passed',
  rubric: 'Document field check · R3',
  sample: { recordType: 'Fictional index card', match: 'Two synthetic labels matched' },
}, null, 2) + '\n';

export function trialEvidence(id: string, mode: string) {
  return {
    sourceRunReason: 'This fixture retains no source execution reference.',
    outcome: id === trialId && (mode === 'readonly' || mode === 'editor') ? outcome : undefined,
    outcomeReason: mode === 'stale'
      ? 'The stale plan cannot establish a current outcome artifact.'
      : 'No outcome artifact was retained for this trial fixture.',
  };
}

function atOutcomeOrigin() {
  const address = new URL(readBookPath(), 'https://preview.invalid');
  const mode = address.searchParams.get('fixture') ?? 'readonly';
  return address.pathname === experimentPath && address.searchParams.get('pane') === 'plan'
    && !!trialEvidence(address.searchParams.get('trial') ?? '', mode).outcome;
}

export function labEvidenceCards(fallback?: EntityCardSource): EntityCardSource {
  const target = '#' + outcome.path;
  return {
    ...fallback,
    useCard(ref) {
      if (ref.kind === 'result' && (ref.id === outcome.id || ref.code === outcome.code) && atOutcomeOrigin())
        return { error: null, data: {
          kind: 'result', id: outcome.id, code: outcome.code, state: 'stored', title: outcome.title,
          projectId: outcome.project, path: target, facts: [
            { label: 'Owner', value: 'ARC Project Results', type: 'text' },
            { label: 'Evidence', value: 'Sample trial outcome · synthetic fixture', type: 'text' },
          ],
        } };
      return fallback?.useCard(ref) ?? { data: null, error: 'Details are not available here' };
    },
    open(path) {
      if (path === target) {
        if (atOutcomeOrigin()) bookOpenContext(outcome.path, outcomeFocus, ['[data-lab-pane]', '.lab-list .vl']);
        return;
      }
      fallback?.open?.(path);
    },
  };
}
