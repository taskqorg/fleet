import { createMemo, onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { DetailHead, DetailSection, Empty, Icon, KvRow, Num, ProjectTile, StateBadge, StepList, type EntityCardSource } from '../../../../../../src/index.ts';
import { bookCloseContext, bookHasContext, bookOpenContext, historyChange, readBookPath } from '../routes.ts';
import { experimentPath, trialKey } from '../lab/lab-fixture.ts';
import { executionPath, executionStepPath, labRunCode, labRunFocus, readExecution, runRecord, trialRun,
  type ExecutionRead, type RecordedRun } from './fixture.ts';

export const runForTrial = (trial: string, mode: string) =>
  trial === trialKey && (mode === 'readonly' || mode === 'editor') ? trialRun : undefined;

function currentLabEvidence() {
  const address = new URL(readBookPath(), 'https://preview.invalid');
  return address.pathname === experimentPath && address.searchParams.get('pane') === 'plan'
    && runForTrial(address.searchParams.get('trial') ?? '', address.searchParams.get('fixture') ?? 'readonly');
}

export function labRunCards(fallback: EntityCardSource): EntityCardSource {
  const path = '#' + executionPath;
  return {
    ...fallback,
    useCard(ref) {
      if (ref.kind === 'execution' && ref.id === trialRun.runId) {
        if (!currentLabEvidence()) return { data: null, error: 'Run unavailable in this fixture scope.' };
        return { error: null, data: {
          kind: 'execution', id: trialRun.runId, code: labRunCode, projectId: trialRun.projectId,
          title: 'Recorded pipeline run', state: 'succeeded', path,
          facts: [{ label: 'Owner', value: 'Execution detail', type: 'text' },
            { label: 'Scope', value: 'ARC · Read-only synthetic record', type: 'text' }],
        } };
      }
      return fallback.useCard(ref);
    },
    open(to, launch) {
      if (to === path) {
        if (currentLabEvidence()) bookOpenContext(executionPath, labRunFocus, ['[data-lab-pane]', '.lab-list .vl']);
        return;
      }
      fallback.open?.(to, launch);
    },
  };
}

export function ExecutionOwner(p: { path: string }) {
  const page = createMemo(() => readExecution(p.path));
  const readable = () => page().state === 'read';
  const close = () => readable()
    ? bookCloseContext(experimentPath + '?tab=trials&filter=pass&trial=' + trialKey + '&pane=plan', labRunFocus)
    : bookCloseContext('/lab');
  const selectStep = (label: string) => {
    if (!readable()) return;
    history.replaceState(history.state, '', '#' + executionStepPath(label, page().step));
    historyChange();
  };
  return <RecordedRunDetail read={page()} run={runRecord} close={close} selectStep={selectStep} />;
}

function RecordedFact(p: { label: string; value: JSX.Element; note?: string }) {
  return <KvRow label={p.label} value={<span class="recorded-run-value">
    <span>{p.value}</span>
    <Show when={p.note}><span class="muted">{p.note}</span></Show>
  </span>} />;
}

export function RecordedRunDetail(p: {
  read: ExecutionRead; run: RecordedRun; close: () => void; selectStep: (step: string) => void;
}) {
  const readable = () => p.read.state === 'read';
  let heading: HTMLSpanElement | undefined;
  onSettled(() => { if (!bookHasContext()) heading?.focus({ preventScroll: true }); });
  return <article class="detail" data-ui="detail" data-execution-owner data-execution-target={readable() ? p.read.target.kind : undefined}
    aria-label="Execution detail" tabindex={-1}>
    <DetailHead title={<span ref={heading} data-book-arrival tabindex={-1}>{readable() ? 'Recorded pipeline run' : 'Run unavailable'}</span>}
      crumb={readable() ? p.run.projectCode + ' · ' + p.run.code : undefined}
      closeLabel={readable() ? 'Close run and return to Trial plan' : 'Close unavailable run'}
      onClose={p.close}
      state={<span class="muted"><Icon name="shield" /> Read only · Synthetic fixture</span>} />
    <Show when={readable()} fallback={<DetailSection title="Run access">
      <Empty text={p.read.state === 'denied'
        ? 'The current fixture grant cannot read this run.'
        : 'No retained run evidence matches this selection.'} />
    </DetailSection>}>
      <DetailSection title="Provenance">
        <KvRow lead={<ProjectTile code={p.run.projectCode} size="sm" />} label="Project" value={p.run.projectCode} />
        <RecordedFact label="Origin" value={p.run.origin} />
        <KvRow label="Run state" value={<StateBadge family="execution" state={p.run.state} />} />
        <RecordedFact label="Read state" value="Recorded · fixture" note="Available in the current preview" />
        <RecordedFact label="Run duration" value={<Num m={p.run.duration} kind="duration" />}
          note="Synthetic measurement" />
        <RecordedFact label="Cost basis" value="Unavailable" note="No pricing record in this fixture" />
      </DetailSection>
      <DetailSection title="Run steps">
        <StepList label="Recorded run steps" items={p.run.steps} open={p.read.step?.id} onOpen={p.selectStep}>
          <Show when={p.read.step} keyed>{step => <div class="stack" data-recorded-step={step.slug}>
            <RecordedFact label="Step evidence" value={step.id} note="Fresh execution in this run" />
            <RecordedFact label="Native execution" value="Unavailable" note="No native execution reference in this fixture" />
          </div>}</Show>
        </StepList>
      </DetailSection>
    </Show>
  </article>;
}
