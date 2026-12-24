// Method for a purpose (/lab/methods/<project>/<purpose>; docs/design-system/pages/laboratory.md, Method for a purpose):
// the one read is `catalogue` with the capability, the one write `recommendation_set_scoped`.
import { createMemo, Show } from 'solid-js';
import { Empty, ErrorBanner, MethodCompare, type MethodCompareRow } from '../../../packages/ui/src/index.ts';
import type { CatalogueComparison, CatalogueMethodView } from '../../../contracts/generated/ops.ts';
import { op, OpError } from '../api.ts';
import { useLocation } from '../router.ts';
import { useOp } from '../store.ts';
import { jobName } from './project-overview.tsx';

/** Where the active recommendation comes from (catalogue recommendationSource). */
const SOURCE: Record<string, string> = { 'project-selected': 'Project choice', project: 'Project recommendation', shared: 'Shared default' };
/** The evaluator's kind (`kind:ref:form`) as people name the rubric. */
const RUBRIC: Record<string, string> = { human: 'owner rubric', judge: 'judge rubric', script: 'scripted checks', typed: 'labelled answers' };

const rowOf = (m: CatalogueMethodView): MethodCompareRow => {
  const e = m.evidence;
  return {
    id: m.id, name: m.name, revision: m.revision,
    trials: e?.trials ?? 0, expectedTrials: e?.expectedTrials ?? 0, failedTrials: e?.failedTrials ?? 0, score: e?.score ?? null, wallMs: e?.wallMsMedian ?? null,
    cost: e?.cost ? { ...e.cost, estimated: e.costEstimated } : null, priced: e?.pricedTrials ?? 0,
    measuredOn: e?.revisions.some(r => r !== m.revision) ? e.revisions : undefined,
    newerUnscored: e?.newerUnscoredCode, scoredApart: e?.scoredApart,
    experiment: e?.experimentCode ? { code: e.experimentCode, href: `/lab/${encodeURIComponent(e.experimentCode)}` } : undefined,
  };
};

const contextOf = (c: CatalogueComparison | undefined, uneven: boolean) => {
  if (!c) return 'No comparable trials yet';
  const rubric = RUBRIC[c.evaluator.split(':')[0]] ?? 'same rubric';
  if (c.tasks < c.plannedTasks) return `Partial results · ${c.tasks} of ${c.plannedTasks} tasks can be compared · ${rubric}`;
  return uneven ? `Partial results · uneven trial coverage · ${rubric}` : `Same task set · ${rubric}`;
};

/** A refused or unanswered write in plain words. */
const refusalOf = (e: unknown) => {
  if (!(e instanceof OpError) || e.status === 0) return 'Fleet did not answer, so the change may or may not be saved. The active recommendation above shows what is saved.';
  if (e.status === 400) return 'This method can no longer be chosen for this purpose. Choose another one.';
  if (e.status === 403) return 'You may not change the recommendation of this project.';
  if (e.status === 404) return 'This project is not available to you any more.';
  return `Fleet could not save the choice: ${e.message}`;
};

export function LabMethod(props: { projectId: string; capability: string }) {
  const [, go] = useLocation();
  const doc = useOp('catalogue', () => ({ projectId: props.projectId, capability: props.capability }), { quiet: 5000 });
  const projects = useOp('project_list', {});
  const project = createMemo(() => { const p = projects.data?.projects.find(x => x.id === props.projectId); return String(p?.name ?? props.projectId); });
  const methods = createMemo(() => doc.data?.methods.map(rowOf) ?? null);
  const uneven = createMemo(() => methods()?.some(m => m.trials < m.expectedTrials) ?? false);
  const apply = async (methodId: string) => {
    try {
      await op('recommendation_set_scoped', { projectId: props.projectId, methodId, capability: props.capability });
    } catch (e) {
      throw new Error(refusalOf(e));
    } finally { doc.reload(); }
  };
  return <Show when={!(doc.error && !doc.data)} fallback={<ErrorBanner text={doc.error!} onRetry={doc.reload} />}>
    <Show when={methods()?.length !== 0} fallback={<Empty text={`${project()} has no method for ${jobName(props.capability)}.`} />}>
      <Show when={doc.error}>{text => <ErrorBanner text={text()} onRetry={doc.reload} />}</Show>
      <MethodCompare project={project()} purpose={jobName(props.capability)}
        recommended={(doc.data?.recommendedMethod as string | null | undefined) ?? null} source={SOURCE[String(doc.data?.recommendationSource)]}
        methods={methods()} context={contextOf(doc.data?.comparison, uneven())} partial={!!doc.data?.comparison && (uneven() || doc.data.comparison.tasks < doc.data.comparison.plannedTasks)}
        canChange={!!doc.data?.canRecommend} onApply={apply}
        onOpenExperiment={(href, opener) => go(href, { retainSource: true, opener })} />
    </Show>
  </Show>;
}
