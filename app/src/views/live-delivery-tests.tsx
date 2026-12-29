import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type {
  DeliveryTestComparison, DeliveryTestGroupSample, DeliveryTestPhase,
} from '../../../contracts/generated/ops.ts';
import { Button, Disclosure, Icon, measuredSeconds, timeOf, utcClock } from '../../../packages/ui/src/index.ts';
import { useOp, type OpRead } from '../store.ts';

type Measurement = Pick<DeliveryTestPhase, 'now' | 'median' | 'delta' | 'samples'>;

const phaseNames: Record<string, string> = {
  wait: 'Runner wait',
  preparation: 'Preparation',
  compile: 'Compilation',
  execution: 'Test execution',
  remaining: 'Remaining job time',
};
const timing = (value?: number) => value == null ? 'Unavailable' : measuredSeconds(value);
const clock = (value?: string) => {
  const ms = timeOf(value);
  return ms == null ? 'Unavailable' : utcClock(ms, true);
};
const outcome = (value: string) => ({ pass: 'Passed', fail: 'Failed', skip: 'Skipped' })[value] ?? 'Outcome unavailable';
const change = (delta: number) => (delta > 0 ? '+' : '') + measuredSeconds(delta);

function current<T>(read: OpRead<T>) {
  return read.state === 'current' && !read.awaitingReply && !read.stale && !read.error ? read.data : null;
}

function FoldLabel(p: { children: JSX.Element }) {
  return <span class="dt-fold-label"><Icon name="chevron-right" />{p.children}</span>;
}

function MeasureHead(p: { comparable: boolean }) {
  return <div class="dt-measure-head" aria-hidden="true">
    <span>Now</span>
    <Show when={p.comparable}><span>Median</span><span>Change</span></Show>
  </div>;
}

function Measures(p: { value: Measurement }) {
  return <dl class="dt-measures">
    <div><dt class="sr-only">Now</dt><dd><Show when={p.value.now != null} fallback={<><span aria-hidden="true">–</span><span class="sr-only">Unavailable</span></>}>{timing(p.value.now)}</Show></dd></div>
    <Show when={p.value.median != null}>
      <div><dt class="sr-only">Median</dt><dd>{timing(p.value.median)}</dd></div>
      <div><dt class="sr-only">Change</dt><dd>{p.value.delta == null ? 'Unavailable' : change(p.value.delta)}</dd></div>
    </Show>
  </dl>;
}

function SampleCount(p: { value: Measurement }) {
  return <Show when={p.value.now != null && p.value.samples != null}>
    <small class="dt-count">{p.value.samples} comparable {p.value.samples === 1 ? 'run' : 'runs'}</small>
  </Show>;
}

function TestOutcome(p: { test: DeliveryTestComparison }) {
  const label = () => p.test.outcome === 'pass' && p.test.newToHistory ? 'New to comparison' : outcome(p.test.outcome);
  return <small class={p.test.outcome === 'fail' ? 'dt-failure' : undefined}>
    {label()}<Show when={p.test.outcome !== 'pass' && p.test.newToHistory}> · New to comparison</Show>
  </small>;
}

function SampleTree(p: { samples: DeliveryTestGroupSample[]; group: string }) {
  const tree = createMemo(() => {
    const ids = new Set(p.samples.map(sample => sample.id));
    const children = new Map<number | undefined, DeliveryTestGroupSample[]>();
    for (const sample of p.samples) {
      const parent = sample.parent != null && ids.has(sample.parent) ? sample.parent : undefined;
      const siblings = children.get(parent);
      if (siblings) siblings.push(sample);
      else children.set(parent, [sample]);
    }
    return children;
  });
  function Branch(b: { parent?: number }) {
    return <ul class="dt-members">
      <For each={tree().get(b.parent)}>{(sample, index) => <li>
          <div class="dt-member">
            <div>
              <strong>{sample.test ?? `Subtest ${index() + 1}`}</strong>
              <small class={sample.outcome === 'fail' ? 'dt-failure' : undefined}>{outcome(sample.outcome)}</small>
              <Show when={sample.group !== p.group}><small>{sample.group}</small></Show>
            </div>
            <span class="dt-elapsed">{timing(sample.elapsed)}</span>
            <Show when={sample.start || sample.end || sample.pauses?.length || sample.repeat > 1}>
              <small>
                <Show when={sample.start || sample.end}>{clock(sample.start)} – {clock(sample.end)}</Show>
                <Show when={sample.repeat > 1}> · Repeat {sample.repeat}</Show>
              </small>
              <For each={sample.pauses}>{pause =>
                <small>Pause {clock(pause.pause)} · Resume {clock(pause.cont)}</small>
              }</For>
            </Show>
          </div>
          <Show when={tree().has(sample.id)}><Branch parent={sample.id} /></Show>
        </li>}</For>
    </ul>;
  }
  return <Branch />;
}

export function LiveDeliveryTests(p: { run: number; attempt: number; existingJobUrl?: string; haveActions: boolean; opened?: boolean; children?: JSX.Element }) {
  const [selected, select] = createSignal<DeliveryTestComparison>();
  const reportRead = useOp('delivery_test_report', () => ({ run: p.run, attempt: p.attempt }), { revalidate: true });
  const report = () => current(reportRead);
  const groupRead = useOp('delivery_test_report', () => {
    const test = selected(), job = report()?.job;
    if (!test || job == null) return null;
    return { run: p.run, attempt: p.attempt, job, group: test.group, stream: test.stream };
  }, { revalidate: true });
  const group = () => current(groupRead);
  const members = () => {
    const test = selected();
    return report()?.tests?.filter(member => member.stream === test?.stream && member.group === test?.group) ?? [];
  };
  const unavailable = () => reportRead.error || groupRead.status === 404 || groupRead.status === 403;
  const hasReport = () => report()?.tests != null || report()?.phases?.length || report()?.state === 'partial';
  // A failed job is opened for its failing tests: they lead the recorded ones.
  const failed = (test: DeliveryTestComparison) => test.outcome === 'fail';
  const recorded = () => report()?.tests?.toSorted((a, b) => Number(failed(b)) - Number(failed(a))) ?? [];
  const phases = () => report()?.phases ?? [];
  const sourceLink = () => {
    const r = report();
    if (r?.sourceRun && r.sourceAttempt) return `https://github.com/taskqorg/fleet/actions/runs/${r.sourceRun}/attempts/${r.sourceAttempt}`;
  };
  const jobLink = () => {
    const r = report();
    const exact = `https://github.com/taskqorg/fleet/actions/runs/${p.run}/job/${r?.job}`;
    return r?.url === exact && exact !== p.existingJobUrl ? exact : undefined;
  };
  let opener: HTMLElement | undefined;
  let scroll: { card: Element; top: number } | undefined;
  function open(test: DeliveryTestComparison, event: MouseEvent) {
    opener = event.currentTarget as HTMLElement;
    const card = opener.closest('.chart-details');
    scroll = card ? { card, top: card.scrollTop } : undefined;
    select(test);
  }
  function back() {
    select(undefined);
    requestAnimationFrame(() => {
      if (scroll) scroll.card.scrollTop = scroll.top;
      opener?.focus({ preventScroll: scroll != null });
    });
  }
  return <>
    <Show when={p.haveActions || !unavailable() && jobLink()}>
      <div class="cd-actions">
        {p.children}
        <Show when={!unavailable() && jobLink()}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">Exact job</a>}</Show>
      </div>
    </Show>
    <Show when={!unavailable()} fallback={<p class="muted" role="status">CI test report unavailable.</p>}>
      <Show when={p.opened && (!report() || report()?.state === 'missing')}>
        <p class="muted" role="status">{report() ? 'No test report is stored for this attempt.' : 'Loading test report…'}</p>
      </Show>
      <Show when={report()?.state === 'ambiguous'}><p class="muted">Multiple go-test jobs. Test report unavailable.</p></Show>
      <Show when={report()?.state === 'reused'}>
        <p class="muted">Tests reused. <Show when={sourceLink()} fallback="Original attempt unavailable.">{url =>
          <a href={url()} target="_blank" rel="noopener noreferrer">Original CI attempt</a>
        }</Show></p>
      </Show>
      <Show when={report()?.state === 'cancelled' && !hasReport()}><p class="muted">Tests cancelled. Report unavailable.</p></Show>
      <Show when={hasReport()}>
        <Disclosure open={p.opened} summary={<>
          <FoldLabel><strong>Tests</strong></FoldLabel>
          <span class="muted">{report()?.state === 'partial' ? 'Partial report' :
            report()?.state === 'cancelled' ? 'Cancelled · partial' :
              `${timing(report()?.execution)} run · ${timing(report()?.compile)} compile`}</span>
        </>} summaryClass="dt-summary dt-tests-summary" onToggle={open => { if (!open) select(undefined); }}>
          <div class="dt-report">
            <div class="dt-overview" hidden={selected() != null}>
              <Show when={report()?.leadingPhase}>{phase =>
                <section class="dt-phase" aria-label="Largest measured phase increase">
                  <div class="dt-row-label"><small>Largest phase increase</small><strong>{phaseNames[phase().phase]}</strong></div>
                  <div class="dt-phase-values">
                    <MeasureHead comparable />
                    <Measures value={phase()} />
                  </div>
                  <SampleCount value={phase()} />
                </section>
              }</Show>
              <Show when={report()?.conclusion === 'failure'}><p class="dt-failure">CI job failed.</p></Show>
              <Show when={report()?.state === 'cancelled'}><p class="muted">CI job cancelled.</p></Show>
              <Show when={report()?.increases?.length} fallback={
                <p class="muted">{report()?.state === 'complete' ? (report()?.tests?.some(test => test.median != null)
                  ? 'No comparable test met the pilot thresholds.' : 'Too few comparable runs for a test ranking.') :
                  'Ranking unavailable. Only recorded observations are shown.'}</p>
              }>
                <section aria-label="Observed test increases">
                  <div class="dt-grid dt-ranking-head"><h3>Test increases</h3><MeasureHead comparable /></div>
                  <ul class="dt-ranks"><For each={report()?.increases}>{test =>
                    <li>
                      <div>
                        <Button kind="quiet" icon="chevron-right" label={test.test} name={`${test.test}, open group ${test.group}`} onClick={event => open(test, event)} />
                        <small>{test.package}</small>
                      </div>
                      <Measures value={test} />
                    </li>
                  }</For></ul>
                </section>
              </Show>
              <Show when={report()?.tests?.length}>
                <Disclosure open={recorded().some(failed)} summary={<FoldLabel>Recorded tests</FoldLabel>}>
                  <div class="dt-grid"><MeasureHead comparable={report()?.tests?.some(test => test.median != null) ?? false} /></div>
                  <ul class="dt-ranks"><For each={recorded()}>{test =>
                    <li>
                      <div>
                        <Button kind="quiet" icon="chevron-right" label={test.test} name={`${test.test}, open group ${test.group}, repeat ${test.repeat}`} onClick={event => open(test, event)} />
                        <small>{test.package}<Show when={test.repeat > 1}> · Repeat {test.repeat}</Show></small>
                        <Show when={test.outcome !== 'pass' || test.newToHistory || test.samples === 0}>
                          <Show when={test.outcome !== 'pass' || test.newToHistory} fallback={<small>No prior comparable sample</small>}>
                            <TestOutcome test={test} />
                          </Show>
                        </Show>
                      </div>
                      <Measures value={test} />
                    </li>
                  }</For></ul>
                </Disclosure>
              </Show>
              <Disclosure summary={<FoldLabel>Job phases</FoldLabel>}>
                <div class="dt-grid"><MeasureHead comparable={phases().some(phase => phase.median != null)} /></div>
                <ul class="dt-ranks"><For each={phases()}>{phase =>
                  <li><div><strong>{phaseNames[phase.phase]}</strong><SampleCount value={phase} /></div><Measures value={phase} /></li>
                }</For></ul>
              </Disclosure>
              <Disclosure summary={<FoldLabel>How to read the timings</FoldLabel>}>
                <p class="muted">Runner wait is outside the job. Test timings can overlap. The changes are observations and cannot be added to job or Delivery stage time.</p>
                <p class="muted">Median uses 5–12 prior comparable successful measurements. Pilot thresholds are 2× and +5 s.</p>
              </Disclosure>
            </div>
            <Show when={selected()}>{test =>
              <section class="dt-group" aria-label="Test group">
                <header>
                  <Button label="Return to test report" icon="arrow-left" iconOnly kind="quiet" onClick={back} />
                  <h3 tabindex={-1} ref={el => requestAnimationFrame(() => el.focus())}>{test().package} · {test().group}</h3>
                </header>
                <Show when={group()?.groupTiming}>{t =>
                  <p class="muted"><Show when={t().lastToFinish}>Last to finish · </Show>{clock(t().start)} – {clock(t().end)}</p>
                }</Show>
                <MeasureHead comparable={members().some(member => member.median != null)} />
                <ul class="dt-members">
                  <For each={members()}>{member =>
                    <li class="dt-member">
                      <div>
                        <strong>{member.test}</strong>
                        <TestOutcome test={member} />
                        <Show when={member.repeat > 1}><small>Repeat {member.repeat}</small></Show>
                      </div>
                      <Measures value={member} />
                      <SampleCount value={member} />
                    </li>
                  }</For>
                </ul>
                <Show when={group()?.groupSamples?.length} fallback={
                  <p class="muted" role="status">{groupRead.error || group() ? 'Group timings unavailable.' : 'Loading group…'}</p>
                }>
                  <Show when={group()?.groupTiming?.overlap != null} fallback={<p class="muted">Delay overlap unavailable.</p>}>
                    <p class="muted">Group window overlap with {phaseNames[report()?.leadingPhase?.phase ?? '']}: {timing(group()?.groupTiming?.overlap)}</p>
                  </Show>
                  <Disclosure summary={<FoldLabel>Intervals and subtests</FoldLabel>}>
                    <SampleTree samples={group()?.groupSamples ?? []} group={test().group} />
                  </Disclosure>
                </Show>
              </section>
            }</Show>
          </div>
        </Disclosure>
      </Show>
    </Show>
  </>;
}
