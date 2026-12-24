// Invented and deterministic: the figures of the picture the owner chose (Q-FLT-2172, option A).
import type { MethodCompareRow } from '../../../../../src/index.ts';

const row = (id: string, name: string, revision: number, code: string, x: Partial<MethodCompareRow> = {}): MethodCompareRow => ({
  id, name, revision, trials: 0, expectedTrials: 24, failedTrials: 0, score: null, wallMs: null, cost: null, priced: 0,
  experiment: { code, href: '#/lab' }, ...x,
});
const usd = (billedUsd: number) => ({ billedUsd, subscriptionUsd: 0 });

const ready = [
  row('fdesign', 'Task-bound design', 18, 'E-FLT-9001', { trials: 24, priced: 24, score: 0.88, cost: usd(0.42), wallMs: 404_000 }),
  row('scene-first', 'Scene-first pipeline', 7, 'E-FLT-9002', { trials: 24, priced: 24, score: 0.81, cost: usd(0), wallMs: 266_000 }),
  row('guided-prototype', 'Guided prototype', 3, 'E-FLT-9003'),
];

/** What the page shows, by the scene's route. */
export const cases: Record<string, { methods: MethodCompareRow[] | null; context: string; partial?: boolean }> = {
  '/lab/method': { methods: ready, context: 'Same task set · owner rubric' },
  '/lab/method-partial': {
    methods: [{ ...ready[0]!, trials: 12, priced: 9, failedTrials: 12, cost: usd(0.31) }, { ...ready[1]!, newerUnscored: 'E-FLT-9010' }, { ...ready[2]!, scoredApart: true }],
    context: 'Partial results · uneven trial coverage · owner rubric', partial: true,
  },
  '/lab/method-unmeasured': { methods: ready.map(x => row(x.id, x.name, x.revision!, '', { experiment: undefined })), context: 'No comparable trials yet' },
  '/lab/method-long': {
    methods: [{ ...ready[0]!, name: 'Task-bound design with interactive scene comparison and an exact-revision owner decision', trials: 1248, expectedTrials: 1248, priced: 1248, cost: usd(125.38), wallMs: 3_504_000 }, ...ready.slice(1)],
    context: 'Same task set · owner rubric',
  },
  '/lab/method-loading': { methods: null, context: '' },
};
