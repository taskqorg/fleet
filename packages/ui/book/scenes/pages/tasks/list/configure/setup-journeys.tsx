import { createSignal, For, Match, onSettled, Show, Switch } from 'solid-js';
import { Button, Choice, DecisionBlock, DetailSection, ErrorBanner, KvRow, TextField, bytes } from '../../../../../../src/index.ts';
import { NOW as previewClock } from "../../../../../clock.ts";
import { bookCloseContext, bookOpenContext } from '../routes.ts';
import { ConfigureLink } from './links.tsx';

export const setupJourneys = ['intake', 'retention'] as const;
type Journey = typeof setupJourneys[number];
const title = { intake: 'YouTrack intake', retention: 'Artifact rules' } as const;
const focusKey = (journey: Journey) => 'setup-journey:' + journey;
const reader = '[data-setup-reader]';
const focusAfter = (selector: string) => requestAnimationFrame(() =>
  document.querySelector<HTMLElement>('[data-setup-journey] ' + selector)?.focus({ preventScroll: true }));
const editPath = (path: string, journey?: Journey) => {
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  if (journey) params.set('journey', journey);
  else params.delete('journey');
  return base + (params.size ? '?' + params.toString() : '');
};
export function setupJourney(path: string) {
  const name = new URLSearchParams(path.split('?')[1]).get('journey');
  return setupJourneys.find(n => n === name);
}
export function closeSetupJourney(path: string, journey: Journey) {
  bookCloseContext(editPath(path), focusKey(journey));
}

export function SetupJourneyRows(p: { path: string }) {
  return <DetailSection title="Intake and retention">
    <For each={setupJourneys}>{journey =>
      <KvRow icon={journey === 'intake' ? 'inbox' : 'archive'} label={title[journey]}
        meta={journey === 'intake' ? 'Binding status unknown in the sampled read' : 'Empty in the sampled setting'}
        value={<ConfigureLink label={journey === 'intake' ? 'View intake' : 'View retention'} focus={focusKey(journey)}
          to={editPath(p.path, journey)}
          onFollow={() => bookOpenContext(editPath(p.path, journey), focusKey(journey), [reader, '[data-configure]'])} />} />
    }</For>
  </DetailSection>;
}

const accessCases = ['reader', 'unavailable', 'eligible', 'missing-grant', 'missing-reviewer', 'stale'] as const;
type Access = 'unknown' | typeof accessCases[number];
const entryState = (path: string): Access => {
  const value = new URLSearchParams(path.split('?')[1]).get('setupAccess');
  return accessCases.find(sample => sample === value) ?? 'unknown';
};
export function SetupJourney(p: { path: string; kind: Journey }) {
  let heading: HTMLHeadingElement | undefined;
  onSettled(() => {
    const frame = requestAnimationFrame(() => heading?.focus({ preventScroll: true }));
    return () => cancelAnimationFrame(frame);
  });
  const access = () => entryState(p.path);
  const close = () => closeSetupJourney(p.path, p.kind);
  return <section class="stack" aria-label={title[p.kind]} data-setup-journey={p.kind}>
    <h2 tabindex={-1} ref={heading}>{title[p.kind]}</h2>
    <Switch>
      <Match when={access() === 'unavailable'}>
        <ErrorBanner text={p.kind === 'intake' ? 'The intake binding could not be read. Its status is unknown.' : 'The artifact rules could not be read. Their state is unknown.'} />
      </Match>
      <Match when={p.kind === 'intake'}><Intake access={access()} close={close} /></Match>
      <Match when={p.kind === 'retention'}><Retention access={access()} close={close} /></Match>
    </Switch>
  </section>;
}

function Intake(p: { access: Access; close: () => void }) {
  const owner = () => ['eligible', 'missing-grant', 'missing-reviewer'].includes(p.access);
  const grant = () => p.access !== 'missing-grant';
  const reviewer = () => p.access !== 'missing-reviewer';
  const [binding, setBinding] = createSignal<'Unbound' | 'Bound' | 'Paused' | 'Disconnected'>('Unbound');
  const [stage, setStage] = createSignal<'read' | 'proposal' | 'preview' | 'disconnect'>('read');
  const [selector, setSelector] = createSignal('issues');
  const eligible = () => owner() && grant() && reviewer();
  const scope = () => selector() === 'issues' ? 'Two selected sample issues' : 'Entire sample project';
  return <>
    <DetailSection title="Connection and binding">
      <KvRow label="Binding" value={owner() || p.access === 'reader' ? binding() : 'Unknown'} />
      <KvRow label="Authority" value={owner() ? 'Fixture owner' : p.access === 'reader' ? 'Read only' : 'Unknown'}
        meta="Live binding requires owner authority." />
      <Show when={p.access === 'unknown'}><p class="muted">This Setup read did not establish a connection, reviewer mapping, or binding.</p></Show>
      <Show when={p.access === 'reader'}><p class="muted">The sample can be read with this fixture role. An owner is required to prepare and bind intake.</p></Show>
    </DetailSection>
    <Show when={owner()}>
      <DetailSection title="Binding prerequisites">
        <KvRow label="YouTrack project grant" value={grant() ? 'Eligible in fixture' : 'Required'}
          meta="The connection must be granted for this Fleet project and selector." />
        <KvRow label="Authorized reviewer" value={reviewer() ? 'Mapped in fixture' : 'Mapping required'}
          meta="Map a YouTrack reviewer to a Fleet person with access to this project." />
        <KvRow label="Webhook verifier" value="Present in fixture"
          meta="The bearer stays in the YouTrack secret settings." />
      </DetailSection>
      <Show when={!eligible()}><p role="status">Resolve the missing prerequisite before previewing or binding intake.</p></Show>
      <Show when={eligible()}>
        <Switch>
          <Match when={stage() === 'proposal' || stage() === 'preview'}>
            <DetailSection title={stage() === 'preview' ? 'Binding preview · simulation' : 'Local proposal'}>
              <KvRow label="YouTrack project" value="Sample intake" />
              <KvRow label="PM bot" value="Fleet project PM · fixture" />
              <Choice label="Issue scope" options={[{ id: 'issues', label: 'Selected issues' }, { id: 'whole', label: 'Whole project' }]}
                value={selector()} onChange={value => { setSelector(value); setStage('proposal'); }} />
              <KvRow label="Selection" value={scope()}
                meta={selector() === 'issues' ? 'DEMO-12 and DEMO-14 · invented' : 'Whole-project scope requires issue search in the grant.'} />
              <Show when={stage() === 'preview'}><p role="status" data-intake-progress tabindex={-1}>Fixture checks passed for this scope and reviewer. No binding has been applied.</p></Show>
              <div class="row fixture-actions">
                <Show when={stage() === 'preview'} fallback={<Button label="Preview binding" kind="primary" onClick={() => { setStage('preview'); focusAfter('[data-intake-progress]'); }} />}>
                  <Button label="Simulate bind" kind="primary" onClick={() => { setBinding('Bound'); setStage('read'); focusAfter('[data-intake-progress]'); }} />
                </Show>
                <Button label="Cancel proposal" kind="quiet" onClick={p.close} />
              </div>
            </DetailSection>
          </Match>
          <Match when={stage() === 'disconnect'}>
            <DetailSection title="Disconnect · simulation">
              <p data-intake-disconnect tabindex={-1}>Disconnecting stops webhook intake and reconciliation for this binding. Existing task links are retained.</p>
              <div class="row fixture-actions">
                <Button label="Simulate disconnect" kind="primary" onClick={() => { setBinding('Disconnected'); setStage('read'); focusAfter('[data-intake-progress]'); }} />
                <Button label="Keep binding" kind="quiet" onClick={() => { setStage('read'); focusAfter('[data-intake-progress]'); }} />
              </div>
            </DetailSection>
          </Match>
          <Match when={binding() === 'Unbound'}>
            <Button label="Prepare local proposal" kind="primary" onClick={() => { setStage('proposal'); focusAfter('[data-ui=choice] button'); }} />
          </Match>
          <Match when={binding() === 'Bound' || binding() === 'Paused'}>
            <p role="status" data-intake-progress tabindex={-1}>{binding() === 'Bound' ? 'Bound in simulation by the fixture owner.' : 'Intake trigger paused in simulation. The binding remains.'}</p>
            <div class="row fixture-actions">
              <Show when={binding() === 'Bound'}><Button label="Simulate pause" onClick={() => { setBinding('Paused'); focusAfter('[data-intake-progress]'); }} /></Show>
              <Button label="Review disconnect" kind="quiet" onClick={() => { setStage('disconnect'); focusAfter('[data-intake-disconnect]'); }} />
            </div>
          </Match>
          <Match when={binding() === 'Disconnected'}><p role="status" data-intake-progress tabindex={-1}>Disconnected in simulation. Existing task links were retained in the fixture.</p></Match>
        </Switch>
      </Show>
    </Show>
  </>;
}

const retentionSample = [
  { name: 'sample-report.pdf', age: 52, size: 1024 * 1024 },
  { name: 'sample-table.csv', age: 39, size: 12 * 1024 },
  { name: 'sample-note.txt', age: 18, size: 2 * 1024 },
];
type Rule = { generation: number; days: number };
function Retention(p: { access: Access; close: () => void }) {
  const authorized = () => p.access === 'eligible' || p.access === 'stale';
  const [rule, setRule] = createSignal<Rule>({ generation: 1, days: 30 });
  const [days, setDays] = createSignal('30');
  const [preview, setPreview] = createSignal<Rule | null>(null);
  const [confirmed, setConfirmed] = createSignal<Rule | null>(null);
  const [stale, setStale] = createSignal(false);
  const [simulateEdit, setSimulateEdit] = createSignal(p.access === 'stale');
  const matches = () => retentionSample.filter(item => item.age > (preview()?.days ?? 0));
  const invalid = () => !/^\d+$/.test(days()) || !Number.isSafeInteger(Number(days()));
  const changed = () => !invalid() && Number(days()) !== rule().days;
  const stage = (age: number, keepPreview = false) => {
    setRule(current => ({ generation: current.generation + 1, days: age }));
    setDays(String(age));
    setConfirmed(null);
    if (!keepPreview) { setPreview(null); setStale(false); }
  };
  const makePreview = () => {
    if (invalid() || changed()) return;
    setPreview(rule());
    setStale(false);
    setConfirmed(null);
    focusAfter('[data-retention-preview]');
  };
  const confirm = () => {
    if (invalid() || changed()) return;
    const changedWhileReviewing = simulateEdit();
    if (changedWhileReviewing) {
      setSimulateEdit(false);
      stage(rule().days === 45 ? 30 : 45, true);
    }
    const checked = preview();
    if (changedWhileReviewing || !checked || checked.generation !== rule().generation) {
      setStale(true);
      focusAfter('[data-retention-rejection]');
      return;
    }
    setConfirmed(checked);
    focusAfter('[data-retention-confirmed]');
  };
  return <>
    <DetailSection title="Project settings projection">
      <KvRow label="Artifact rules" value="Empty in the sampled setting" meta="Existing Setup read" />
      <KvRow label="Preview and confirm" value={authorized() ? 'Granted to fixture architect' : 'Authority required'}
        meta="Fleet requires an architect or a full-access operator." />
    </DetailSection>
    <Show when={authorized()}>
      <DetailSection title="Staged sample rule · simulation">
        <KvRow label="Scope" value="Fleet · Lab results" />
        <KvRow label="Action" value="Move to sample archive" />
        <KvRow label="Rule generation" value={rule().generation} meta={'Staged by fixture project owner · older than ' + rule().days + ' days'} />
        <TextField label="Proposed age in days" type="number" value={days()} onChange={setDays}
          error={invalid() ? 'Enter a whole number of days, zero or greater.' : undefined} />
        <div class="row fixture-actions">
          <Show when={changed()} fallback={<Button label={stale() ? 'Recompute preview' : 'Preview impact'} kind="primary"
            disabledReason={invalid() ? 'Enter a valid age first' : undefined} onClick={makePreview} />}>
            <Button label="Stage sample rule" kind="primary" onClick={() => stage(Number(days()))} />
          </Show>
          <Button label="Cancel and return to Setup" kind="quiet" onClick={p.close} />
        </div>
      </DetailSection>
      <Show when={preview()} keyed>{checked =>
        <DetailSection title="Impact preview · simulation">
          <KvRow label="Previewed by" value={<span data-retention-preview tabindex={-1}>Fixture architect</span>} meta={'Generation ' + checked.generation + ' · older than ' + checked.days + ' days'} />
          <KvRow label="Matching sample results" value={matches().length} />
          <KvRow label="Total sample size" value={bytes(matches().reduce((sum, item) => sum + item.size, 0)).text} />
          <For each={matches()}>{item => <KvRow label={item.name} value={bytes(item.size).text} />}</For>
          <Show when={stale()}>
            <div data-retention-rejection tabindex={-1}><ErrorBanner text="Confirmation rejected. The staged rule changed after this preview. Recompute impact for the current generation." /></div>
          </Show>
          <Show when={confirmed()} fallback={
            <Show when={!stale() && !invalid() && !changed()}>
              <DecisionBlock question={'Confirm generation ' + checked.generation + ' for Fleet Lab results?'}
                askedBy="Fixture architect" addressedTo="Fixture approver" since={previewClock} now={previewClock} timeInRow
                typed={false} options={[{ label: 'Simulate confirmation', primary: true }, { label: 'Cancel' }]}
                context="This rehearsal records a confirmation. It does not move any artifacts."
                onAnswer={answer => { if (answer === 'Cancel') p.close(); else confirm(); }} />
            </Show>
          }>{receipt => <p role="status" data-retention-confirmed tabindex={-1}>Generation {receipt().generation} confirmed in simulation by the fixture approver · architect access.</p>}</Show>
        </DetailSection>
      }</Show>
    </Show>
  </>;
}
