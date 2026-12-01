import { createSignal, For, Match, Show, Switch } from 'solid-js';
import { deliveryItems } from '../configure/data.ts';
import { prId } from '../configure/model.ts';
import { harborPR } from '../configure/paths.ts';
import { experiment, variants } from '../lab/lab-fixture.ts';
import {
  Button, ChangeRow, DataTable, DetailHead, DetailSection, DriftRow, Empty, ErrorBanner, FactCounts,
  LiveRow, Skeleton, states, type ChangeRowAction,
} from '../../../../../../src/index.ts';
import { bookCloseContext, bookOpenContext, historyChange } from '../routes.ts';
import {
  definitionExamples, fixtureComponents, fixtureExperiment, fixtureHostPath, fixtureHosts, hostStates,
  observedGroups, production, type Component,
} from './fixture.ts';
import { changesFocus, changesModes, changesPath, type ChangesMode } from './paths.ts';

const regions = ['.shell-main'];
const open = (path: string, focus: string) => bookOpenContext(path, focus, regions);
const harborPullRequest = deliveryItems.find(item => item.id === prId);

function HostState(p: { entry: Component; index: number; linked: boolean }) {
  const state = () => hostStates[p.entry.hosts[p.index]!] ?? ['Unknown', 'neutral'];
  return <Show when={p.linked} fallback={<span class={['badge', 't-' + state()[1]]}>{state()[0]}</span>}>
    <a class={['pins-cell', 't-' + state()[1]]} href={'#' + fixtureHostPath} data-book-focus="changes-component-host"
      aria-label={fixtureHosts[p.index] + ' · ' + state()[0] + ' · Open host versions'}
      onClick={e => {
        if (e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
        e.preventDefault();
        open(fixtureHostPath, 'changes-component-host');
      }}>{state()[0]}</a>
  </Show>;
}

function Components(p: { title: string; hosts: string[]; rows: Component[]; fixture?: boolean }) {
  return <DetailSection title={p.title} count={p.rows.length}>
    <DataTable label={p.title + ' pins and host readings'} stackAt={640}
      head={<tr><th scope="col">Component</th><th scope="col">Pinned</th>
        <th scope="col">Proposal</th><For each={p.hosts}>{name => <th scope="col">{name}</th>}</For></tr>}>
      <For each={p.rows}>{row => <tr>
        <th scope="row">{row.name}</th><td>{row.pin}</td><td>{row.candidate ?? 'None'}</td>
        <For each={p.hosts}>{(_, i) => <td><HostState entry={row} index={i()} linked={Boolean(p.fixture) && i() === 0} /></td>}</For>
      </tr>}</For>
    </DataTable>
  </DetailSection>;
}

function Release(p: { observed: boolean }) {
  return <DetailSection title="Release alignment">
    <ul class="live-list">
      <LiveRow kind="event" state={p.observed ? 'done' : 'waiting'}
        text={p.observed ? 'Release ' + production.version : 'Sample release 1.0.0'}
        facts={<span class="lr-fact" data-tip={p.observed ? 'Sample release label at 20:40 on 6 Dec' : undefined}>{p.observed ? '2 sample hosts aligned · 1 unconfirmed' : '1 behind · 1 installing · 1 refused'}</span>} />
    </ul>
  </DetailSection>;
}

function Observed() {
  return <>
    <p>Synthetic read-only snapshot using sample version {production.version}. No ordinary definition conflicts were sampled.</p>
    <FactCounts facts={{ lab: 1 }} tips={{ lab: '1 sample experiment' }} />
    <DetailSection title="Agent environment">
      <ul class="drift-rows" aria-label="Representative sample environment entries">
        <DriftRow name="Host tools" detail="Nine tools pinned in the sample environment"
          chip={{ text: 'In sync', tone: 'success' }} />
        <DriftRow name="Profiles" detail="24 sample profiles match the example configuration"
          chip={{ text: 'In sync', tone: 'success' }} />
      </ul>
    </DetailSection>
    <DetailSection title="Lab variants" count={1}>
      <ul class="change-rows">
        <ChangeRow name={experiment.title} kind="experiment" summary={variants.map(variant => variant.label).join(' · ')}
          chip={{ text: variants.length + ' variants', tone: 'neutral' }} href={'#' + fixtureExperiment}
          onOpen={() => open(fixtureExperiment, 'changes-open-lab')} />
      </ul>
    </DetailSection>
    <Release observed />
    <DetailSection title="Harbor pull request">
      <ul class="drift-rows">
        <Show when={harborPullRequest} keyed>{item =>
          <DriftRow name={'PR #' + item.number + ' · ' + item.title} href={'#' + harborPR}
            chip={{ text: states.delivery[item.stage].label, tone: states.delivery[item.stage].tone }} />
        }</Show>
      </ul>
    </DetailSection>
    <For each={observedGroups}>{group => <Components title={group.label} hosts={production.hosts} rows={group.components} />}</For>
  </>;
}

function Examples(p: { writable: boolean }) {
  const [receipt, setReceipt] = createSignal('');
  const action = (id: string, label: string, path: string, primary = false): ChangeRowAction => ({
    label, primary, returnFocus: id, onClick: () => open(path, id),
  });
  return <>
    <p>{p.writable ? 'Synthetic architect session. Definition actions record a local rehearsal.' :
      'Synthetic retained readback. Architect operations are unavailable in this read-only copy.'}</p>
    <FactCounts facts={{ need: 2, behind: 1, installing: 1, onWay: 1, lab: 1 }} tips={{
      need: 'Two definitions need attention', behind: 'One sample host behind', installing: 'One sample host installing',
      onWay: 'One definition awaits a release', lab: 'One sample experiment',
    }} />
    <DetailSection title="Definitions" count={definitionExamples.length}>
      <ul class="change-rows" aria-label="Synthetic definition drift">
        <For each={definitionExamples}>{row => {
          const key = 'changes-definition-' + row.id;
          const actions: ChangeRowAction[] = [
            ...(row.state === 'repository-changed' ? [action('changes-compare', 'Compare', row.path)] : []),
            ...(row.taskPath ? [action('changes-open-task', 'Open task', row.taskPath, true)] : []),
            ...(p.writable ? (row.actions ?? []).map(label => ({
              label, primary: label !== 'Keep mine',
              onClick: () => setReceipt(label + ' · ' + row.name + ' · local rehearsal recorded.'),
            })) : []),
          ];
          return <ChangeRow name={row.name} kind={row.kind} chip={{ text: row.chip[0], tone: row.chip[1] }}
            tone={row.tone} summary={row.summary} href={'#' + row.path} returnFocus={key} actions={actions}
            onOpen={() => open(row.path, key)} />;
        }}</For>
      </ul>
      <Show when={receipt()}><p role="status">{receipt()}</p></Show>
    </DetailSection>
    <DetailSection title="Lab variants" count={1}>
      <ul class="change-rows">
        <ChangeRow name="Document recognition comparison" kind="experiment" summary="Store-only and scoped to this Lab experiment."
          chip={{ text: 'Variant provenance', tone: 'neutral' }} href={'#' + fixtureExperiment}
          returnFocus="changes-open-lab" onOpen={() => open(fixtureExperiment, 'changes-open-lab')} />
      </ul>
    </DetailSection>
    <Release observed={false} />
    <Components title="Agent CLIs" hosts={fixtureHosts} rows={fixtureComponents} fixture />
    <DetailSection title="Agent environment">
      <ul class="drift-rows">
        <DriftRow name="Sample host tool" detail="The retained reading is behind the offered release."
          chip={{ text: 'Drifting', tone: 'attention' }} />
      </ul>
    </DetailSection>
  </>;
}

export function ChangesLink(p: { path?: string; label?: string; focus?: string }) {
  const path = () => p.path ?? changesPath;
  const focus = () => p.focus ?? changesFocus;
  return <a class="btn quiet" href={'#' + path()} data-book-focus={focus()} onClick={e => {
    if (e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    bookOpenContext(path(), focus(), ['.shell-main', '.work-idle', '.split-list', '.cat-tree .vl']);
  }}>{p.label ?? 'Changes'}</a>;
}

export function LibraryChanges(p: { path: string }) {
  const selected = new URLSearchParams(p.path.split('?')[1]).get('case') ?? 'observed';
  const mode: ChangesMode = changesModes.find(([id]) => id === selected)?.[0] ?? 'denied';
  const [result, setResult] = createSignal(mode);
  return <article class="detail stack library-changes" data-ui="detail" data-book-arrival data-library-changes tabindex={-1} aria-label="Library Changes">
    <DetailHead title="Changes" crumb="Library"
      state={mode === 'observed' ? 'Synthetic observation' : 'Synthetic rehearsal'}
      closeLabel="Close Changes and return to Library" onClose={() => bookCloseContext('/library', changesFocus)}
      actions={<Show when={mode === 'observed'}>
        <a class="btn quiet" href={'#' + changesPath + '?case=architect'} onClick={e => {
          if (e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
          e.preventDefault();
          history.replaceState(history.state, '', '#' + changesPath + '?case=architect');
          historyChange();
        }}>Definition rehearsal</a>
      </Show>} />
    <Switch>
      <Match when={result() === 'observed'}><Observed /></Match>
      <Match when={result() === 'architect' || result() === 'readonly'}><Examples writable={result() === 'architect'} /></Match>
      <Match when={result() === 'denied'}><Empty text="Changes requires architect access. No drift data is available to this caller." /></Match>
      <Match when={result() === 'empty'}><Empty text="No changes are reported in this fixture." /></Match>
      <Match when={result() === 'loading'}>
        <div role="status" aria-busy="true">Checking repository and host drift…<Skeleton rows={3} /></div>
      </Match>
      <Match when={result() === 'error'}>
        <ErrorBanner text="Changes could not be read. The sample source did not respond."
          onRetry={() => {
            setResult('loading');
            // The deterministic next fixture response is an empty successful read.
            requestAnimationFrame(() => requestAnimationFrame(() => setResult('empty')));
          }} />
      </Match>
    </Switch>
  </article>;
}
