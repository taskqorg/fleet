import { For, Show } from 'solid-js';
import { Button, DetailSection, Disclosure, duration, KvRow, Num, zonedTime } from '../../../../../../src/index.ts';
import { bookHasContext, bookOpenContext } from '../routes.ts';
import { focusPane } from './lab-navigation.ts';
import witness from './work-analysis-witness.json';

export const evidenceId = 'archive-work-7d';
export const sourceFocus = 'work-analysis-archive-host-job';
export const analysisSelectionFocus = 'select-work-analysis';
export const sourcePath = '/projects/ARC/setup?resources=costs&analysis=' + evidenceId;
const packet = 'https://fleet.example.invalid/results/00000000-0000-4000-8000-00000000020f';
export const evidenceUseCase = witness.lab.registryUseCase.id;
const date = (time: string) => zonedTime(Date.parse(time), 'Asia/Bangkok');
const knownGroups = witness.analytics.selectedGroups.filter(row => row.dimensions.pipeline === witness.lab.pipeline).toReversed();
const destination = '/lab/new?useCase=' + encodeURIComponent(evidenceUseCase) + '&evidence=' + evidenceId + '&fixture=editor';

const analysisURL = (path: string) => new URL(path, 'https://preview.invalid');

function writableEvidence(path: string) {
  const url = analysisURL(path);
  const query = url.searchParams;
  return url.pathname === '/projects/ARC/setup' && query.get('resources') === 'costs'
    && query.get('analysis') === evidenceId
    && [...query].every(([key, value]) => key === 'resources' || key === 'analysis' || key === 'analysisState' && value === 'editor');
}

export function analysisParent(path: string) {
  const url = analysisURL(path);
  if (!url.searchParams.has('analysis')) return;
  url.searchParams.delete('analysis');
  url.searchParams.delete('analysisState');
  return url.pathname + url.search;
}

export function originIsAttached(): boolean {
  return bookHasContext() && history.state?.bookEvidence === evidenceId && writableEvidence(history.state.bookFrom);
}

export function EvidenceFacts(p: { draft?: boolean; stale?: boolean }) {
  const query = witness.analytics.query;
  const run = witness.lab;
  const read = () => <>
    <KvRow label="Project and pipeline" value="ARC · sample-doc-classifier" />
    <KvRow label="Analysis window" value={date(query.window.from) + ' → ' + date(query.window.to) + ' (end excluded)'} />
    <KvRow label="Grouping" value="Pipeline and execution kind · system activity excluded" />
    <KvRow label="Selected cohort" value="Host jobs · sample-doc-classifier" />
    <KvRow label="Unknown attribution" value={<Num kind="count" m={{ value: witness.analytics.unknownAttributionRows, basis: 'measured' }} />} meta="Rows across the query" />
    <KvRow label="Source" value={<a href={packet} target="_blank" rel="noopener">Retained analytics readback</a>}
      meta="The aggregate supplies no execution link" />
    <KvRow label="Separate Lab run" value={<a href={run.canonicalExperiment} target="_blank" rel="noopener">ARC document recognition experiment</a>}
      meta={'Inconclusive · ' + run.trialCounts.succeeded + ' succeeded · ' + run.trialCounts.failed + ' failed'} />
  </>;
  return <>
    <Show when={p.draft} fallback={read()}>
      <Disclosure summary="Read-only source context">{read()}</Disclosure>
    </Show>
    <For each={p.draft ? knownGroups.filter(row => row.dimensions.kind === 'host_job') : knownGroups}>{row => {
      const counts = row.measures;
      const wall = counts.wall_ms;
      return <DetailSection title={row.dimensions.kind === 'host_job' ? 'Host jobs' : 'Agent runs'}>
        <KvRow label="Executions" value={<Num kind="count" m={counts.executions as { value: number; basis: 'measured' }} />} meta="Measured" />
        <KvRow label="Failed" value={<Num kind="count" m={counts.failed as { value: number; basis: 'measured' }} />} meta="Measured" />
        <KvRow label="Summed execution wall time"
          value={duration(wall.value / 1000).text}
          meta={wall.partial ? 'Partial · ' + wall.partial + ' · complete sum unavailable' : 'Measured'} />
      </DetailSection>;
    }}</For>
    <p class="lab-description">Execution wall time sums parallel work. It gives neither elapsed task time nor a quality score.</p>
    <Show when={p.stale}><p class="lab-description">Stale snapshot. Refresh the analysis before opening a draft.</p></Show>
  </>;
}

export function WorkAnalysisSource(p: { path: string }) {
  const parameters = () => analysisURL(p.path).searchParams;
  const selected = () => parameters().get('analysis') === evidenceId;
  const status = () => parameters().get('analysisState');
  const editor = () => writableEvidence(p.path);
  const scenarioPath = (state: string) => {
    const url = analysisURL(p.path);
    url.searchParams.set('analysisState', state);
    return url.pathname + url.search;
  };
  const select = () => {
    const url = analysisURL(p.path);
    url.searchParams.set('analysis', evidenceId);
    bookOpenContext(url.pathname + url.search, analysisSelectionFocus, ['[data-work-analysis-resources]']);
  };
  const open = () => {
    bookOpenContext(destination, sourceFocus, ['[data-work-analysis-resources]', '.split-list', '.split-view > .detail'], { bookEvidence: evidenceId });
    focusPane(destination, 'heading');
  };
  return <DetailSection title="ARC work analysis">
    <div data-work-analysis-source={selected() ? evidenceId : 'unselected'}>
      <Show when={selected()} fallback={
        <span data-book-focus={analysisSelectionFocus}><Button label="Select document recognition host jobs" icon="chart-no-axes-column"
          onClick={select} /></span>
      }>
        <Show when={status() !== 'unavailable'} fallback={<KvRow label="Analysis unavailable" value="No source snapshot was returned. Draft handoff is unavailable." />}>
          <Show when={status() !== 'stale'}>
            <Show when={editor()} fallback={<KvRow label="Lab read only" value="Draft creation requires the scoped Lab architect grant." />}>
              <div data-book-focus={sourceFocus}>
                <Button label="Open Lab draft (simulation)" icon="file-text" onClick={open} />
              </div>
            </Show>
          </Show>
          <p class="lab-description">Synthetic fixture. The sample Resources pane shows a local Lab handoff.</p>
          <EvidenceFacts stale={status() === 'stale'} />
        </Show>
        <Disclosure summary="Preview states">
          <div class="lab-actions">
            <Show when={!parameters().has('role') && !parameters().has('case')}><a href={'#' + sourcePath}>Editor simulation</a></Show>
            <a href={'#' + scenarioPath('reader')}>Read only</a>
            <a href={'#' + scenarioPath('stale')}>Stale</a>
            <a href={'#' + scenarioPath('unavailable')}>Unavailable</a>
          </div>
        </Disclosure>
      </Show>
    </div>
  </DetailSection>;
}
