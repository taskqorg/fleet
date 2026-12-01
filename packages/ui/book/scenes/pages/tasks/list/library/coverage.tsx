import { createSignal, For, Match, onSettled, Show, Switch } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Button, Choice, DetailHead, DetailSection, Icon, KvRow } from '../../../../../../src/index.ts';

const agent = '/library/agents/antigravity-researcher';
const skill = '/library/skills/design-first-ui';
const method = '/library/methods/catalogue';
export const coverage = {
  variant: {
    id: 'DB-LIBRARY-AGENT-VARIANT', title: 'Sample research variant', section: 'Lab variants', action: 'Open sample variant',
    owner: agent, tab: 'configuration', route: '/library/agents/sample-researcher-variant?coverage=variant', icon: 'network',
  },
  assignment: {
    id: 'DB-LIBRARY-SKILL-ASSIGN', title: 'Skill assignment', section: 'Add to agents', action: 'Open assignment preview',
    owner: skill, tab: 'rollout', route: skill + '?tab=rollout&coverage=assignment', icon: 'bot',
  },
  recommendation: {
    id: 'DB-LIBRARY-METHOD-RECOMMEND', title: 'Project recommendation', section: 'Project recommendation', action: 'Inspect recommendation',
    owner: method, tab: 'configuration', route: method + '?tab=configuration&coverage=recommendation', icon: 'folder-open',
  },
  'model-class': {
    id: 'DB-LIBRARY-MODEL-CLASS', title: 'Model class', section: 'Model class', action: 'Inspect planned model class',
    owner: agent, tab: 'configuration', route: agent + '?tab=configuration&coverage=model-class', icon: 'layers-2',
  },
} as const;

export type CoverageKind = keyof typeof coverage;
export type CoverageRole = 'reader' | 'editor';
export const coverageKinds = Object.keys(coverage) as CoverageKind[];
const destinations = coverageKinds.map(kind => ({ kind, url: new URL(coverage[kind].route, 'https://fixture.invalid') }));
export function coverageAt(path: string, query: URLSearchParams): CoverageKind | undefined {
  return destinations.find(({ kind, url }) => query.get('coverage') === kind
    && url.pathname === path && url.searchParams.get('tab') === query.get('tab'))?.kind;
}
export const coverageOpener = (kind: CoverageKind) => 'library-coverage-' + kind;
export type CoverageLinks = (
  to: string, focusKey: string, text: string, kind: CoverageKind,
) => JSX.Element;

export function CoverageEntry(p: { owner: string; tab: string; link: CoverageLinks }) {
  return <For each={coverageKinds.filter(k => coverage[k].owner === p.owner && coverage[k].tab === p.tab)}>
    {kind => <DetailSection title={coverage[kind].section}>
      <KvRow icon={coverage[kind].icon} label={({
        variant: 'Variant provenance', assignment: 'Named agents and category scopes',
        recommendation: 'Scope, source and assessment', 'model-class': 'Planned definition',
      })[kind]} value={p.link(coverage[kind].route, coverageOpener(kind), coverage[kind].action, kind)} />
    </DetailSection>}
  </For>;
}

type Fact = readonly [string, JSX.Element];
function Facts(p: { title: string; rows: readonly Fact[] }) {
  return <DetailSection title={p.title}><For each={p.rows}>{([label, value]) => <KvRow label={label} value={value} />}</For></DetailSection>;
}

function Receipt(p: { children: JSX.Element }) {
  let status: HTMLElement | undefined;
  onSettled(() => { status?.focus(); });
  return <KvRow label="Local receipt" value={<span role="status" tabindex={-1} ref={el => { status = el; }}>{p.children}</span>} />;
}

function Variant() {
  return <>
    <Facts title="Illustrative provenance" rows={[
      ['Variant of', 'antigravity-researcher'],
      ['Experiment', 'Sample research comparison'],
      ['Relationship', 'Synthetic parent and experiment reference'],
    ]} />
    <Facts title="Compatibility evidence" rows={[
      ['Observed base agent · R1', 'Antigravity · gemini-3.8-flash-low · checked'],
      ['Harness version', 'Unavailable in the sampled base compatibility row'],
      ['Sample variant', 'Unknown · no qualification or host evidence'],
      ['Visible live agents', 'No recorded variant relationship in the sampled Library view'],
    ]} />
  </>;
}

const assignmentScopes = [
  { id: 'name', label: 'By name' }, { id: 'category', label: 'By category' }, { id: 'unavailable', label: 'Unavailable category' },
];
function Assignment(p: { role: CoverageRole }) {
  const [scope, setScope] = createSignal('name');
  const [reviewed, setReviewed] = createSignal(false);
  const [recorded, setRecorded] = createSignal(false);
  const valid = () => scope() !== 'unavailable';
  const target = () => scope() === 'name' ? 'Sample research agent' : scope() === 'category' ? 'Sample Research category' : 'Sample unavailable category';
  return <>
    <Facts title="Rollout readback" rows={[
      ['design-first-ui', '6 active references among 32 store agents · 6 repository references'],
      ['Observed targets', 'design category · 26 missing agents in the sampled rollout'],
      ['Authority required', 'Architect · assignment effects unverified live'],
    ]} />
    <DetailSection title="Assignment scope">
      <div class="library-actions"><Choice label="Assignment scope" options={assignmentScopes} value={scope()} onChange={next => {
        setScope(next); setReviewed(false); setRecorded(false);
      }} /></div>
      <KvRow label="Target" value={target()} />
      <Show when={p.role === 'editor'} fallback={<KvRow label="Change action" value="Read only · scope inspection" />}>
        <Show when={!reviewed()}><div class="library-actions"><Button label="Preview simulated assignment" onClick={() => setReviewed(true)} /></div></Show>
      </Show>
    </DetailSection>
    <Show when={reviewed() && p.role === 'editor'}>
      <Facts title="Simulated eligibility" rows={valid()
        ? scope() === 'name'
          ? [['Sample research agent', 'Would apply in this fixture']]
          : [['Sample research agent', 'Would apply in this fixture'], ['Sample design agent', 'Skipped · already assigned']]
        : [['Sample unavailable category', 'Unavailable · no matching fixture agents']]}/>
      <Show when={recorded()} fallback={<div class="library-actions">
        <Button label="Record simulated assignment" kind="primary" disabledReason={!valid() ? 'No eligible fixture agent' : undefined}
          onClick={() => { if (valid()) setRecorded(true); }} />
        <Button label="Cancel simulation" kind="quiet" onClick={() => { setReviewed(false); setRecorded(false); }} />
      </div>}>
        <Receipt>Recorded for this view only.</Receipt>
      </Show>
    </Show>
  </>;
}

const projectChoice = [{ id: 'fleet', label: 'FLT' }, { id: 'archive', label: 'ARC' }];
function Recommendation(p: { role: CoverageRole }) {
  const [project, choose] = createSignal('fleet');
  const [reviewed, setReviewed] = createSignal(false);
  const [local, setLocal] = createSignal(false);
  const archive = () => project() === 'archive';
  const selected = () => archive() ? 'sample-doc-classifier-codex-sub-gpt62' : 'search-basic';
  return <>
    <DetailSection title="Scope">
      <div class="library-actions"><Choice label="Evidence project" options={projectChoice} value={project()}
        onChange={next => { choose(next); setReviewed(false); setLocal(false); }} /></div>
      <KvRow label="Catalogue capability" value="web-research" />
    </DetailSection>
    <Facts title="Recommendation readback" rows={[
      ['Effective method', selected()],
      ['Source', archive() ? 'Project selection' : 'Shared default'],
      ['Method capability', archive() ? 'document-recognition' : 'web-research'],
      ['Shared default', 'search-basic'],
      ['Call precedence', 'Explicit method · project recommendation · shared default'],
    ]} />
    <Facts title="Assessment evidence" rows={[
      ['Basis', archive() ? 'Lab · metric assessment' : 'Usage · search-basic'],
      ['Evidence', archive() ? 'Assessment experiment recorded' : 'No assessment experiment reported'],
      ['Promotion source', 'No source experiment reported'],
    ]} />
    <DetailSection title="Change recommendation">
      <KvRow label="Available candidate" value="Basic source discovery · search-basic" />
      <Show when={p.role === 'editor'} fallback={<KvRow label="Change action" value="Read only · scoped evidence" />}>
        <Show when={!reviewed()}><div class="library-actions"><Button label="Review simulated recommendation"
          disabledReason={!archive() ? 'Already effective for FLT' : undefined}
          onClick={() => { if (archive()) setReviewed(true); }} /></div></Show>
      </Show>
      <Show when={p.role === 'editor' && reviewed()}>
        <Show when={local()} fallback={<>
          <KvRow label="ARC preview" value="Select search-basic for ARC in this fixture" />
          <div class="library-actions">
            <Button label="Record simulated recommendation" kind="primary" onClick={() => setLocal(true)} />
            <Button label="Cancel simulation" kind="quiet" onClick={() => { setReviewed(false); setLocal(false); }} />
          </div>
        </>}>
          <Receipt>ARC · search-basic selected in this view only.</Receipt>
        </Show>
      </Show>
    </DetailSection>
  </>;
}

function ModelClass() {
  return <>
    <Facts title="Example class order · Coding" rows={[
      ['1 · Antigravity', 'gemini-3.8-flash-low'],
      ['2 · Codex', 'gpt-6.2-sol'],
      ['3 · Claude', 'opus'],
    ]} />
    <Facts title="Effective selection" rows={[
      ['Caller-visible order', 'Unknown · no current model-class read'],
      ['Chosen harness and model', 'Unknown · host readiness and requirements apply'],
      ['Authority', 'Existing definition authority in the work-allocation target'],
      ['Current profile evidence', 'antigravity-researcher names its harness and model directly'],
    ]} />
  </>;
}

export function CoverageDetail(p: { kind: CoverageKind; role: CoverageRole; onClose: () => void }) {
  const scope = () => p.kind === 'model-class' ? 'Planned · contract example' : p.kind === 'variant' ? 'Fixture provenance · read only'
    : p.role === 'editor' ? 'Simulation · local only' : 'Read only · evidence snapshot';
  let heading: HTMLElement | undefined;
  onSettled(() => { heading?.focus({ preventScroll: true }); });
  return <article class="detail library-pane library-coverage-pane" data-ui="detail" data-library-scroll data-coverage={p.kind} tabindex={-1}>
    <DetailHead crumb="Library" title={<span id="surface-title" tabindex={-1} ref={el => { heading = el; }}>{coverage[p.kind].title}</span>}
      state={<span class="library-access"><Icon name="shield" />{scope()}</span>} onClose={p.onClose} closeLabel="Close and return to definition" />
    <div class="stack">
      <Switch>
        <Match when={p.kind === 'variant'}><Variant /></Match>
        <Match when={p.kind === 'assignment'}><Assignment role={p.role} /></Match>
        <Match when={p.kind === 'recommendation'}><Recommendation role={p.role} /></Match>
        <Match when={p.kind === 'model-class'}><ModelClass /></Match>
      </Switch>
    </div>
  </article>;
}
