import { createSignal, onCleanup, Show } from 'solid-js';
import {
  Button, ConfigurationComparison, DetailSection, Empty,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { comparisonRows, dates, minimumTasks, periods } from './fixture.ts';

const projects = [{ id: 'fleet', name: 'Fleet' }, { id: 'example', name: 'Example project' }];

export default function ComparisonScene(props: SceneProps) {
  const [period, setPeriod] = createSignal('7d');
  const [project, setProject] = createSignal<string | null>(props.path.endsWith('-empty') ? 'example' : 'fleet');
  const [split, setSplit] = createSignal<'none' | 'harness' | 'host' | 'both'>(props.path.endsWith('-split') ? 'both' : 'none');
  const [lab, setLab] = createSignal(false);
  let link: HTMLAnchorElement | undefined;
  let returnScroll = 0;
  const scrollArea = () => {
    const page = document.querySelector('.configuration-comparison');
    return page && page.scrollHeight > page.clientHeight ? page : page?.closest('.shell-main');
  };
  let scrollOwner: Element | null | undefined;
  function returnFromLab() {
    if (!lab()) return;
    setLab(false);
    requestAnimationFrame(() => {
      link?.focus({ preventScroll: true });
      scrollOwner?.scrollTo(0, returnScroll);
    });
  }
  window.addEventListener('popstate', returnFromLab);
  onCleanup(() => window.removeEventListener('popstate', returnFromLab));
  const data = () => ({
    minimumTasks,
    rows: comparisonRows(period(), project(), split()).map(row => ({
      ...row,
      harness: row.label || undefined,
      recovered: row.recovery,
      billed: { value: null, basis: 'unavailable' as const, reason: 'No billed USD reported for this sample' },
      subscription: { value: row.usd / row.tasks, basis: 'estimated' as const },
      modelTimeMs: row.api === null
        ? { value: null, basis: 'unavailable' as const, reason: 'No model API duration reported' }
        : { value: row.api * 60_000 / row.tasks, basis: 'measured' as const },
      elapsedMs: { value: row.elapsed * 60_000 / row.tasks, basis: 'measured' as const },
    })),
  });

  return <article class="detail stack">
    <Show when={!lab()} fallback={
      <DetailSection title="Lab">
        <Empty text="Controlled comparison uses the same cases for each variant." />
        <Button label="Return to Spend" icon="arrow-left" iconOnly onClick={() => history.back()} />
      </DetailSection>
    }>
      <ConfigurationComparison projects={projects} project={project()} onProject={setProject} periods={periods}
        period={period()} onPeriod={setPeriod} dates={dates[period()]} split={split()} onSplit={setSplit} data={data()}
        labLink={<a class="lab-link" ref={link} href="/lab" onClick={event => {
          event.preventDefault();
          scrollOwner = scrollArea();
          returnScroll = scrollOwner?.scrollTop ?? 0;
          history.pushState(null, '', '#/lab');
          setLab(true);
        }}>Controlled comparisons in Lab</a>} />
    </Show>
  </article>;
}
