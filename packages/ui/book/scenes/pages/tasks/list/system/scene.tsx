import { createContext, createEffect, createMemo, For, Match, Show, Switch, useContext } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  Button, CatalogueTree, Choice, DetailHead, DetailSection, Empty, EntityCode, ErrorBanner, Icon, KvRow,
  ListDetail, ShellActions, StateBadge, TabBar, type CatalogueTreeNode, type EntityCardSource, type IconName,
} from '../../../../../../src/index.ts';
import { AccountRow, BalancingShortcut, cardSource as sharedResourceCards, DecisionFacts, HostRow, ProjectReference, QuotaView, RunReference } from '../balancing/scene.tsx';
import { accounts, hosts, ownerSamples, snapshotAt } from '../balancing/fixture.ts';
import { accountSummary, quotaMode } from '../balancing/representation.ts';
import { advance, closeTo, current, focusPane, parsed, replaceKeepingArrival, restoreEntry, withQuery } from './navigation.ts';
import { account, base, cards, connection, finding, host, hostIndex, machine, person, problem, systemCatalogue } from './fixture.ts';

import { ProjectAccess } from '../project-access.tsx';
import { problemFixtures, problemRoot, problemWorkCards } from './problem-fixture.ts';
import { IntakeEvidence, StoreEvidence, VersionEvidence } from './system-gap-evidence.tsx';
import { OnboardingBody, onboardingKind, onboardingRoutes, type OnboardingKind, type OnboardingMode } from './onboarding-body.tsx';

const root = (name: string) => name === 'hosts' ? hostIndex : base + '/' + name;
const catalogue: { id: string; label: string; icon: IconName }[] = [
  { id: 'problems', label: 'Problems', icon: 'circle-alert' },
  { id: 'access', label: 'Access', icon: 'shield' },
  { id: 'hosts', label: 'Hosts', icon: 'panels-top-left' },
  { id: 'accounts', label: 'Accounts & Limits', icon: 'gauge' },
  { id: 'connections', label: 'Connections', icon: 'network' },
  { id: 'agents', label: 'Agents · Environments', icon: 'bot' },
  { id: 'runners', label: 'Runners', icon: 'play' },
  { id: 'spend', label: 'Spend', icon: 'gauge' },
  { id: 'people', label: 'People', icon: 'shield' },
];
const hostTabs = [
  ['readiness', 'Readiness'], ['environments', 'Environments'], ['slots', 'Slots'], ['tools', 'Tools'],
  ['disk', 'Disk'], ['store', 'Store'], ['readings', 'Readings'], ['versions', 'Versions'],
];
const accessTabs = [['subscriptions', 'Subscriptions'], ['services', 'Services'], ['servers', 'Servers'], ['local-agents', 'Local agents']];
const personTabs = [['authority', 'Authority'], ['shares', 'Result shares']];
const problemTabs = [['summary', 'Summary'], ['task', 'Task'], ['conversation', 'Conversation']];
const Route = createContext<() => string>();
const useURL = () => {
  const path = useContext(Route)!;
  return () => parsed(path());
};
const mode = (url: URL) => url.searchParams.get('fixture') ?? '';
const themedPath = (path: string, url: URL) => withQuery(path, { fixture: mode(url) || undefined });
const address = (path: string) => '#' + path;
const active = (url: URL, key: string, values: string[][]) => values.find(([id]) => id === url.searchParams.get(key))?.[0] ?? values[0]![0]!;
const setSelection = (field: string, value: string) => replaceKeepingArrival(withQuery(current(), { [field]: value }));

function Link(p: { to: string; focusKey: string; children: JSX.Element }) {
  const bookFocus = () => p.focusKey === 'open-host' || p.focusKey === 'open-account' ? p.focusKey : undefined;
  return <a class="row-link system-link" href={address(p.to)} data-system-key={p.focusKey} data-book-focus={bookFocus()} onClick={e => {
    if (e.button !== 0 || e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return;
    e.preventDefault();
    advance(p.to, p.focusKey, 'heading', bookFocus());
  }}>{p.children}</a>;
}
function Case(p: { value: string; children: JSX.Element }) {
  const url = useURL();
  return <Show when={mode(url()) !== p.value} fallback={<span class="muted">{p.children}</span>}>
    <Link to={withQuery(current(), { fixture: p.value || undefined })} focusKey={'fixture-' + p.value}>{p.children}</Link>
  </Show>;
}

export const systemCards: EntityCardSource = {
  useCard: ref => {
    const work = problemWorkCards.find(card => card.kind === ref.kind && (ref.id ? card.id === ref.id : card.code === ref.code));
    if (work) return { data: { ...work, path: address(work.path!) }, error: null };
    const row = cards.find(card => card.kind === ref.kind && (ref.id ? card.id === ref.id : card.code === ref.code));
    return row
      ? { data: { ...row, path: address(themedPath(row.path!, parsed(current()))), facts: [] }, error: null }
      : sharedResourceCards.useCard(ref);
  },
  open: address => {
    const key = document.activeElement?.closest<HTMLElement>('[data-system-key]')?.dataset.systemKey;
    const path = address.slice(1);
    if (key && problemWorkCards.some(card => card.path === path)) advance(path, key, undefined, key);
    else if (key && cards.some(card => themedPath(card.path, parsed(current())) === path)) advance(path, key, 'heading');
    else if (Object.hasOwn(ownerSamples, path)) sharedResourceCards.open?.(address);
  },
};

function Pane(p: { title: string; crumb?: string; fallback?: string; opener?: string; retained?: boolean; children: JSX.Element }) {
  const url = useURL();
  return <article class="detail system-preview-pane" data-system-pane data-ui="detail" tabindex={-1} aria-label={p.title}>
    <DetailHead crumb={p.crumb} title={<span data-system-key="heading" tabindex={-1}>{p.title}</span>}
      onClose={p.fallback ? () => closeTo(themedPath(p.fallback!, url()), p.opener ?? 'overview') : undefined}
      state={<span class="system-scope"><Icon name="shield" /> {p.retained ? 'Retained evidence' : 'Synthetic preview'} · read only</span>} />
    {p.children}
  </article>;
}

function Panel(p: { items: string[][]; children: JSX.Element }) {
  const url = useURL();
  return <div role="tabpanel" aria-label={p.items.find(([id]) => id === active(url(), 'tab', p.items))?.[1]}>{p.children}</div>;
}
function Tabs(p: { label: string; items: string[][] }) {
  const url = useURL();
  const tabs = createMemo(() => p.items.map(([id, label]) => ({ id: id!, label: label! })));
  return <TabBar label={p.label} cls="detail-tabs" tabs={tabs()}
    value={active(url(), 'tab', p.items)} onChange={value => setSelection('tab', value)} />;
}
function Filter(p: { label: string; items: string[][] }) {
  const url = useURL();
  return <div class="system-filter"><Choice label={p.label}
    options={p.items.map(([id, label]) => ({ id: id!, label: label! }))}
    value={active(url(), 'filter', p.items)} onChange={value => setSelection('filter', value)} /></div>;
}
function Rows(p: { title: string; rows: [string, JSX.Element][] }) {
  return <DetailSection title={p.title}><For each={p.rows}>{([label, value]) => <KvRow label={label} value={<span class="system-value">{value}</span>} />}</For></DetailSection>;
}
function Open(p: { label: string; path: string; id: string }) {
  const url = useURL();
  return <Link to={themedPath(p.path, url())} focusKey={'open-' + p.id}>Open {p.label}<Icon name="chevron-right" /></Link>;
}
function HostCode() {
  return <span data-system-key="card-host"><EntityCode kind="host" code="sample-linux" id="sample-linux" /></span>;
}

function Overview(p: { close?: boolean }) {
  return <Pane title="System" fallback={p.close ? systemCatalogue : undefined}>
    <Rows title="Readiness" rows={[
      ['Runner capability', 'Unknown · no current probe'],
      ['Sample Linux host', <HostCode />],
      ['Account intake', 'Unknown · account list alone does not establish intake'],
      ['Service check', <Open path={connection} id="connection" label="sample service" />],
    ]} />
    <Rows title="Open findings" rows={[
      ['Runtime timeout', <Open path={finding} id="finding" label="environment finding" />],
      ['Follow-up', <Open path={problem} id="problem" label="P-9001" />],
    ]} />
    <Rows title="Spend" rows={[
      ['Sample period', <Open path={root('spend')} id="spend" label="spend" />],
      ['Coverage', 'Estimated and unpriced usage present'],
    ]} />
  </Pane>;
}
function HostPane() {
  const url = useURL();
  const tab = () => active(url(), 'tab', hostTabs);
  return <Pane title="Sample Linux host" retained={tab() === 'store' || tab() === 'versions'} crumb="Hosts" fallback={root('hosts')} opener="open-host">
    <Tabs label="Host inspection" items={hostTabs} />
    <Panel items={hostTabs}><Switch>
      <Match when={tab() === 'readiness'}>
        <Rows title="Runtime readiness" rows={[
          ['Host contact', mode(url()) === 'stale' ? 'Stale · last contact 15:10' : 'Sample contact · 18:59'],
          ['Execution', 'Unknown · runner probe unavailable'],
          ['Tool detection', 'Stale · last report 15:10'],
          ['Account intake', 'Unknown · separate account observation required'],
          ['Reading time', '6 December 2026, 19:10'],
        ]} />
        <Rows title="Related evidence" rows={[
          ['Environment finding', <Open path={finding} id="finding" label="environment finding" />],
          ['Subscription evidence', <Open path={account} id="account" label="sample-primary subscription" />],
          ['Evidence alternatives', <span class="system-options"><Case value="">Sample reading</Case><Case value="stale">Stale reading</Case></span>],
        ]} />
      </Match>
      <Match when={tab() === 'environments'}><Rows title="Assigned environment" rows={[
        ['Configured', 'Sample Linux'],
        ['Runtime capability', 'Unknown · deployment evidence unavailable'],
        ['Finding', <Open path={finding} id="finding" label="environment finding" />],
      ]} /></Match>
      <Match when={tab() === 'slots'}><Rows title="Worker slots" rows={[['Configured', '4'], ['Available now', 'Unknown · runner observation unavailable']]} /></Match>
      <Match when={tab() === 'tools'}><Rows title="Reported tools" rows={[['Runner CLI', 'Reported at 15:10 · stale'], ['Model capability', 'Unknown']]} /></Match>
      <Match when={tab() === 'disk'}><Rows title="Host disk" rows={[['Disk free', '120 GiB · sample reading at 18:59'], ['Fleet allocation', 'Unknown']]} /></Match>
      <Match when={tab() === 'store'}><StoreEvidence /></Match>
      <Match when={tab() === 'readings'}><Rows title="Host readings" rows={[['Contact', 'Sample reading at 18:59'], ['Runner telemetry', 'Unknown · sample lacks a current reading']]} /></Match>
      <Match when={tab() === 'versions'}><VersionEvidence /></Match>
    </Switch></Panel>
  </Pane>;
}

function Accounts() {
  const url = useURL();
  const stale = () => mode(url()) === 'stale';
  const filtered = () => url().searchParams.get('filter') === 'unconfirmed'
    ? accounts.filter(account => accountSummary(account, stale(), quotaMode(current())).eligibility === 'Unknown') : accounts;
  return <Pane title="Accounts & Limits" fallback={systemCatalogue} opener="tree:accounts">
    <Filter label="Account state" items={[[ 'all', 'All accounts' ], [ 'unconfirmed', 'Unconfirmed' ]]} />
    <DetailSection title="Account records" action={<QuotaView path={url().pathname + url().search} />}>
      <div class="bal-resource-view">
        <ul class="bal-list" aria-label="Fleet account records">
          <For each={filtered()}>{account => <AccountRow account={account} readonly details stale={stale()} quota={quotaMode(url().pathname + url().search)} />}</For>
        </ul>
      </div>
      <div class="system-options"><Case value="">Retained readings</Case><Case value="stale">Stale readings</Case></div>
    </DetailSection>
    <Rows title="Subscription evidence" rows={[
      ['sample-primary', <Open path={account} id="account" label="sample-primary subscription" />],
    ]} />
  </Pane>;
}
function Account() {
  const url = useURL();
  const selected = accounts.find(entry => entry.name === 'sample-primary');
  return <Pane title="sample-primary" retained crumb="Accounts & Limits" fallback={root('accounts')} opener="open-account">
    <Show when={selected} fallback={<Empty text="The retained account record is unavailable." />}>
      {record => <IntakeEvidence policyAt={snapshotAt}
        card={<AccountRow account={record()} readonly details stale={mode(url()) === 'stale'} quota={quotaMode(url().pathname + url().search)} />} />}
    </Show>
  </Pane>;
}

function Environments() {
  const filters = [['all', 'All findings'], ['open', 'Open findings']];
  return <Pane title="Agents · Environments" fallback={systemCatalogue} opener="tree:agents">
    <Filter label="Finding state" items={filters} />
    <Rows title="Findings" rows={[['Runtime timeout', <Open path={finding} id="finding" label="environment finding" />]]} />
  </Pane>;
}
function Finding() {
  return <Pane title="Runtime timeout" crumb="Agents · Environments" fallback={root('agents')} opener="open-finding">
    <Rows title="Finding" rows={[
      ['Observation', 'A sample runner did not report within its check window.'],
      ['Where', <HostCode />],
      ['Controlled by', 'Runner configuration · effective change unknown'],
      ['Problem', <Open path={problem} id="problem" label="P-9001" />],
    ]} />
  </Pane>;
}
function Problems() {
  const url = useURL();
  const selectedPhase = () => url().searchParams.get('filter');
  const visible = () => problemFixtures.filter(row => selectedPhase() === 'open' ? row.phase === 'Open'
    : selectedPhase() === 'resolved' ? row.phase === 'Closed' : true);
  return <Pane title="Problems" fallback={systemCatalogue} opener="tree:problems">
    <Filter label="Problem phase" items={[[ 'all', 'All problems' ], [ 'open', 'Open problems' ], [ 'resolved', 'Resolved' ]]} />
    <Rows title="Problem records" rows={visible().map(row => [row.phase,
      <Open path={row.path} id={row.path === problem ? 'problem' : row.path.split('/').at(-1)!} label={row.title} />])} />
  </Pane>;
}
function Problem() {
  const url = useURL();
  const record = () => problemFixtures.find(row => row.path === url().pathname)!;
  const work = () => record().linkedWork;
  const discussion = () => record().discussion;
  const tabs = () => record().phase === 'Closed' ? [problemTabs[0]!]
    : problemTabs.filter(([id]) => id === 'summary' || (id === 'task' ? !!work() : !!discussion() || record().path === problem));
  const tab = () => active(url(), 'tab', tabs());
  const expanded = () => url().searchParams.get('evidence') === 'expanded';
  const task = () => {
    const link = work();
    if (!link) return 'No linked work';
    if (link.status === 'visible') return <span data-system-key="card-task" data-book-focus="card-task"><EntityCode {...link.ref} /></span>;
    return link.status === 'restricted' ? 'Linked work is outside this synthetic reader’s scope.'
      : 'Linked work could not be read in this fixture.';
  };
  const conversation = () => {
    const ref = discussion();
    return ref ? <span data-system-key="card-conversation" data-book-focus="card-conversation"><EntityCode {...ref} /></span> : 'No problem conversation';
  };
  return <Pane title={record().title} crumb={record().path === problem ? 'Problems · P-9001' : 'Problems'} fallback={problemRoot}
    opener={record().path === problem ? 'open-problem' : 'open-' + record().path.split('/').at(-1)!}>
    <Show when={tabs().length > 1}><Tabs label="Problem evidence" items={tabs()} /></Show>
    <Panel items={tabs()}><Switch>
      <Match when={tab() === 'summary'}>
        <Rows title="Problem record" rows={[
          ['Phase', record().phase],
          ['Duty bot', 'Sample duty bot'],
          ['Originating record', record().originatingRecord
            ? <Open path={record().originatingRecord!.path} id="problem-origin" label={record().originatingRecord!.label} />
            : 'None recorded in this fixture'],
        ]} />
        <Show when={record().path === problem}>
          <DetailSection title="Runner evidence">
            <p>A sample environment check reached its deadline before the runner reported a result. The originating finding records the timeout.</p>
            <p>The linked task finished its inspection. Runner recovery is still unconfirmed, so the problem remains open.</p>
            <Link to={withQuery(current(), { evidence: expanded() ? undefined : 'expanded' })} focusKey="runner-evidence">
              {expanded() ? 'Hide observation details' : 'Show observation details'}
            </Link>
          </DetailSection>
          <Show when={expanded()}>
            <Rows title="Sample observation details" rows={[
              ['Source', 'Sample environment probe'],
              ['Observed failure', 'Probe reached its deadline before the runner reported'],
              ['Affected scope', 'One sample runner'],
              ['Inspection outcome', 'Linked task finished checking the timeout'],
              ['Recovery reading', 'Unknown · no follow-up result'],
              ['Repeat count', 'Unknown · observation window incomplete'],
              ['Latest contact', 'Unknown · separate host read required'],
              ['Next evidence', 'Fresh runner result from the same environment'],
            ]} />
          </Show>
        </Show>
        <Rows title="Related records" rows={[
          ['Linked work', task()],
          ['Problem conversation', conversation()],
        ]} />
      </Match>
      <Match when={tab() === 'task'}>
        <Rows title="Linked work" rows={[
          ['Work item', task()],
          ['Problem phase', record().phase],
        ]} />
        <Show when={work()?.status === 'visible'}><DetailSection title="Task evidence">
          <p>The task completed its inspection. The runner outcome remains unconfirmed.</p>
        </DetailSection></Show>
      </Match>
      <Match when={tab() === 'conversation'}>
        <Rows title="Problem conversation" rows={[['Discussion', conversation()]]} />
        <Show when={discussion()}><DetailSection title="Discussion evidence">
          <p>This discussion and its note are synthetic, with read-only access in the preview.</p>
        </DetailSection></Show>
      </Match>
    </Switch></Panel>
  </Pane>;
}

function Connections() {
  const url = useURL();
  const filters = [['all', 'All connections'], ['needs-review', 'Needs review'], ['retired', 'Retired']];
  const filter = () => active(url(), 'filter', filters);
  return <Pane title="Connections" fallback={systemCatalogue} opener="tree:connections">
    <Filter label="Connection state" items={filters} />
    <Show when={filter() !== 'retired'} fallback={<Empty text="No retired connections in this fixture." />}>
      <Rows title="Services" rows={[
        ['Sample document service', <Open path={connection} id="connection" label="sample service" />],
        ['Last check', 'Failed · sample response timeout'],
      ]} />
    </Show>
  </Pane>;
}
function Connection() {
  const url = useURL();
  const unknown = () => mode(url()) === 'unknown';
  return <Pane title="Sample document service" crumb="Connections" fallback={root('connections')} opener="open-connection">
    <Rows title="Service check" rows={[
      ['Health', <span class="system-options">
        <StateBadge family="access" state={unknown() ? 'unknown' : 'failing'} />
        {unknown() ? 'Check evidence unavailable' : 'Synthetic response timeout'}
      </span>],
      ['Checked at', unknown() ? 'Unavailable' : '6 December 2026, 18:46 · synthetic'],
      ['Effective access', 'Unknown · a saved connection does not establish access'],
      ['Related access', <Open path={root('access') + '?tab=services'} id="access-services" label="Services access" />],
    ]} />
    <Rows title="Evidence alternatives" rows={[
      ['Change sample', <span class="system-options"><Case value="">Failed check</Case><Case value="unknown">Unknown check</Case></span>],
    ]} />
  </Pane>;
}
function People() {
  const url = useURL();
  const view = () => {
    const fixture = mode(url());
    return fixture === 'denied' ? 'denied' : fixture === 'empty' ? 'empty' : fixture === 'unknown' ? 'unknown' : 'roster';
  };
  return <Pane title={view() === 'denied' ? 'People access denied' : 'People'} fallback={systemCatalogue} opener="tree:people">
    <Switch fallback={<Empty text="Reading synthetic roster…" />}>
      <Match when={view() === 'denied'}><ErrorBanner text="This fixture actor is denied access to the roster. Roster contents are hidden." /></Match>
      <Match when={view() === 'empty'}><Empty text="No people or machine identities are visible in this fixture roster." /></Match>
      <Match when={view() === 'unknown'}><ErrorBanner text="Roster evidence unavailable in this fixture." /></Match>
      <Match when={view() === 'roster'}>
        <Rows title="People" rows={[[ 'Sample operator', <Open path={person} id="person" label="sample operator" /> ]]} />
        <Rows title="Machine identities" rows={[[ 'Sample automation', <Open path={machine} id="machine" label="sample automation" /> ]]} />
      </Match>
    </Switch>
    <Rows title="Roster alternatives" rows={[
      ['Fixture view', <span class="system-options"><Case value="">Roster</Case><Case value="denied">Denied roster</Case><Case value="empty">Empty roster</Case></span>],
    ]} />
  </Pane>;
}
function Person(p: { machine?: boolean }) {
  const url = useURL();
  return <Pane title={mode(url()) === 'denied' ? 'Person access denied' : p.machine ? 'Sample automation' : 'Sample operator'} crumb="People" fallback={root('people')} opener={p.machine ? 'open-machine' : 'open-person'}>
    <Show when={mode(url()) !== 'denied'} fallback={<ErrorBanner text="This fixture actor cannot read the selected identity." />}>
      <Tabs label="Identity access" items={personTabs} />
      <Panel items={personTabs}><Show when={active(url(), 'tab', personTabs) === 'authority'} fallback={<Rows title="Result shares" rows={[
        ['Sample report', mode(url()) === 'revoked' ? 'Revoked · sample event at 18:45' : 'Active in fixture · expires at 20:00'],
        ['Other shares', 'Unknown · no audit source'],
        ['Share alternatives', <span class="system-options"><Case value="">Active share</Case><Case value="revoked">Revoked share</Case></span>],
      ]} />}>
        <Rows title="Effective authority" rows={[
          ['Identity type', p.machine ? 'Machine identity' : 'Person'],
          ['Configured role', p.machine ? 'Automation' : 'Project reader'],
          ['Runtime authority', 'Unknown · external policy readback unavailable'],
          ['Project scope', 'Sample project'],
          ['Sync evidence', 'Unknown · sync check unavailable'],
        ]} />
      </Show></Panel>
    </Show>
  </Pane>;
}
function Access() {
  const url = useURL();
  const tab = () => active(url(), 'tab', accessTabs);
  return <Pane title="Access" fallback={systemCatalogue} opener="tree:access">
    <Tabs label="Access groups" items={accessTabs} />
    <Panel items={accessTabs}><Switch>
      <Match when={tab() === 'subscriptions'}><Rows title="Subscriptions" rows={[
        ['Sample subscription', <Open path={account} id="account" label="sample subscription" />],
        ['Personal entitlement', 'Unknown · login and use unobserved'],
      ]} /></Match>
      <Match when={tab() === 'services'}><Rows title="Services" rows={[
        ['Sample document service', <Open path={connection} id="connection" label="sample service" />],
        ['Effective access', 'Unknown · observation unavailable'],
      ]} /></Match>
      <Match when={tab() === 'servers'}>
        <Rows title="Servers" rows={[
          ['Sample Linux host', <HostCode />],
          ['Current access', 'Unknown · no runtime probe'],
        ]} />
        <DetailSection title="Project-server grants">
          <ProjectAccess path={url().pathname + url().search} surface="system" />
        </DetailSection>
      </Match>
      <Match when={tab() === 'local-agents'}><Rows title="Local agents" rows={[
        ['Sample automation', <Open path={machine} id="machine" label="sample automation" />],
        ['Effective local grant', 'Unknown · grant readback unavailable'],
      ]} /></Match>
    </Switch></Panel>
  </Pane>;
}
function Spend() {
  const url = useURL();
  const hours = [['today', 'Today'], ['month', 'This month']];
  const month = () => active(url(), 'filter', hours) === 'month';
  const unknown = () => mode(url()) === 'unknown';
  return <Pane title="Spend" fallback={systemCatalogue} opener="tree:spend">
    <Filter label="Spend period" items={hours} />
    <Rows title="Known and estimated charges" rows={[
      ['Billed', unknown() ? 'Unknown · billed data unavailable' : month() ? '$18.30 · synthetic invoice entries' : '$2.40 · synthetic invoice entries'],
      ['Estimated', unknown() ? 'Unknown · estimate unavailable' : month() ? '$5.10 · rate-card estimate' : '$0.62 · rate-card estimate'],
      ['Subscription', 'Separate · represented as time pool'],
    ]} />
    <Rows title="Coverage" rows={[
      ['Unpriced', unknown() ? 'Unknown · usage feed unavailable' : month() ? '14 sample runs without prices' : '3 sample runs without prices'],
      ['Complete total', 'Unknown · coverage incomplete'],
      ['Spend alternatives', <span class="system-options"><Case value="">Partial costs</Case><Case value="unknown">Missing cost source</Case></span>],
    ]} />
  </Pane>;
}
function Runners() {
  return <Pane title="Runners" fallback={systemCatalogue} opener="tree:runners">
    <Rows title="Runtime capability" rows={[['Sample Linux host', <HostCode />], ['Runner status', 'Unknown · runner observation unavailable']]} />
    <DetailSection title="Recorded placement">
      <div class="bal-resource-view bal-body">
        <div class="bal-run"><RunReference anchor="runners-run" /></div>
        <div class="bal-project-controls"><span class="muted">Project</span><ProjectReference code="FLT" anchor="runners-project" /></div>
        <DecisionFacts />
      </div>
    </DetailSection>
  </Pane>;
}

const onboardingOwners = {
  host: hostIndex, connection: root('connections'), person: root('people'),
};
const onboardingLabels = { host: 'Add host', connection: 'Add connection', person: 'Invite person' };
const onboardingKey = (kind: OnboardingKind) => 'onboarding-' + kind;

function fixtureMode(url: URL): OnboardingMode {
  const value = mode(url);
  if (value === 'reader' || value === 'denied' || value === 'unavailable') return value;
  return !value || value === 'simulate' ? 'simulate' : 'unavailable';
}

function OnboardingLauncher(p: { kind: OnboardingKind }) {
  const url = useURL();
  return <ShellActions>
    <span class="onboarding-launcher" data-system-key={onboardingKey(p.kind)}>
      <Button label={onboardingLabels[p.kind]} icon="plus" iconOnly onClick={() => {
        const target = themedPath(onboardingRoutes[p.kind].path, url());
        advance(target, onboardingKey(p.kind), 'heading');
      }} />
    </span>
  </ShellActions>;
}

export function SystemPreview(p: { path: string }) {
  const route = () => p.path;
  return <Route value={route}><SystemOutlet /></Route>;
}

function SystemOutlet() {
  const route = useContext(Route)!;
  const url = useURL();
  const path = () => url().pathname;
  const nodes = createMemo<CatalogueTreeNode[]>(() => catalogue.map(group => ({
    id: group.id, label: group.label, icon: group.icon, href: themedPath(root(group.id), url()),
  })));
  const selected = () => url().searchParams.get('view') === 'hosts' ? 'hosts' : path().split('/')[2];
  const form = () => onboardingKind(path());
  const owner = (): OnboardingKind | undefined =>
    path() === base + '/hosts' || path() === base && url().searchParams.get('view') === 'hosts' ? 'host'
      : path() === onboardingOwners.connection ? 'connection' : path() === onboardingOwners.person ? 'person' : undefined;
  const formEntry = createMemo(() => {
    const kind = form();
    return kind ? { kind, mode: fixtureMode(url()) } : undefined;
  });
  createEffect(route, value => {
    restoreEntry(value);
    if (form()) focusPane(value, 'heading');
  });
  return <Show when={path() === base || path().startsWith(base + '/')} fallback={<Empty text="Open System from the app navigation." />}>
    <Show when={owner()} keyed>{kind => <OnboardingLauncher kind={kind} />}</Show>
    <ListDetail list={<div class="system-list">
      <header class="system-list-head"><Link to={themedPath(base + '?view=overview', url())} focusKey="overview"><Icon name="settings" /> System overview</Link><BalancingShortcut /></header>
      <CatalogueTree fill label="System catalogue" rowHeight={45} nodes={nodes()} selectedId={selected()}
        onSelect={node => { if (node.href) advance(node.href, 'tree:' + node.id, 'heading'); }} />
    </div>}
    idle={<Overview />}
    detail={path() === base && !['overview', 'hosts'].includes(url().searchParams.get('view') ?? '') ? undefined : <Switch>
      <Match when={formEntry()} keyed>{entry =>
        <OnboardingBody kind={entry.kind} mode={entry.mode} onReturn={() =>
          closeTo(onboardingOwners[entry.kind], onboardingKey(entry.kind))} />
      }</Match>
      <Match when={path() === base && url().searchParams.get('view') === 'overview'}><Overview close /></Match>
      <Match when={path() === base + '/hosts' || path() === base && url().searchParams.get('view') === 'hosts'}>
        <Pane title="Hosts" fallback={systemCatalogue} opener="tree:hosts">
          <DetailSection title="Fleet hosts">
            <div class="bal-resource-view">
              <ul class="bal-list" aria-label="Hosts and active slots">
                <For each={hosts}>{host => <HostRow host={host} readonly stale={mode(url()) === 'stale'} />}</For>
              </ul>
            </div>
          </DetailSection>
          <Rows title="Host inventory" rows={[
            ['Sample Linux host', <Open path={host} id="host" label="sample host" />],
            ['Known reachability', 'Last sample contact at 18:59'],
            ['Runner status', 'Unknown'],
          ]} />
        </Pane>
      </Match>
      <Match when={path() === host}><HostPane /></Match>
      <Match when={path() === root('accounts')}><Accounts /></Match>
      <Match when={path() === account}><Account /></Match>
      <Match when={path() === root('agents')}><Environments /></Match>
      <Match when={path() === finding}><Finding /></Match>
      <Match when={path() === root('problems')}><Problems /></Match>
      <Match when={problemFixtures.some(row => row.path === path())}><Problem /></Match>
      <Match when={path() === root('connections')}><Connections /></Match>
      <Match when={path() === connection}><Connection /></Match>
      <Match when={path() === root('access')}><Access /></Match>
      <Match when={path() === root('people')}><People /></Match>
      <Match when={path() === person}><Person /></Match>
      <Match when={path() === machine}><Person machine /></Match>
      <Match when={path() === root('spend')}><Spend /></Match>
      <Match when={path() === root('runners')}><Runners /></Match>
      <Match when={true}><Pane title="System item unavailable" fallback={systemCatalogue}><Empty text="This route has no record in the System fixture." /></Pane></Match>
    </Switch>} />
  </Show>;
}
