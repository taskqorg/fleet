import { createEffect, For, Match, onSettled, Show, Switch } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  Button, Choice, DetailSection, Disclosure, Empty, EntityCode, EntityPicker, FillBar, HarnessMark, HostBand, HostBandWithGraphs, Icon, Num, percent, StateBadge, TextField,
  type EntityCardData, type EntityCardSource, type HostBandProps, type HostGraphOptions, type WorkerSlotProps,
} from '../../../../../../src/index.ts';
import { Panel, useHashLocation } from '../../../../../scene-parts.tsx';
import type { SceneProps } from '../../../../../scene-shell.tsx';
import { accountComparison, accounts, baseline, evidenceTime, fleetOrigin, hostComparison, hostHref, hosts, live, liveDecision, liveEvidence, ownerSamples, pausedHost, placementReadback, projectHref, rehearsalPath, resourceComparison, reuseReview, runAt, runId, runPath, snapshotAt, states, taskHref, waitingTaskHref, waitingTaskTitle } from './fixture.ts';
import type { Account, Host, OwnerSample } from './fixture.ts';
import { accountId, accountSummary, findAccount, findHost, hostSummary, quotaMode, quotaPath, quotaViews, slotBasis, windowQuota, type QuotaMode } from './representation.ts';

import {
  activeDraft, beforeOwnerLink, closeChild, draftPath, getDraft, livePreview, openChild, originPath, page,
  parent, putDraft, replaceSystemScenario, restore, selection, setActiveDraft, setSelection, system, type Draft,
} from './navigation.ts';

const projectNodes = [
  { id: 'FLT', label: 'FLT · Fleet', icon: 'folder-open' },
  { id: 'DZN', label: 'DZN · Design', icon: 'folder-open' },
] as const;

const ownerHash = (href: string) => '#' + rehearsalPath(new URL(href).pathname);
const fact = (label: string, value: string) => ({ label, value, type: 'text' as const });
const routedPath = () => location.hash.slice(1);
const objectPath = () => ownerSamples[routedPath()] ? originPath() : routedPath();
const isStale = (path: string) => path.split('?')[0] === page + '-stale' || new URLSearchParams(path.split('?')[1]).get('fixture') === 'stale';
const packetTime = evidenceTime(snapshotAt, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
const isPaused = (path: string) => path.split('?')[0] === page + '-paused';

export const cardSource: EntityCardSource = {
  useCard(ref) {
    let data: EntityCardData | null = null;
    if (ref.kind === 'host') {
      const host = findHost(ref.id ?? ref.code ?? '', isPaused(objectPath()));
      if (host) {
        const href = hostHref(host.name);
        const stale = isStale(objectPath());
        const summary = hostSummary(host, stale);
        data = {
          kind: 'host', id: host.name, code: host.name, title: host.name, state: stale || host.contactFresh === false ? undefined : host.runtime,
          path: href ? ownerHash(href) : null,
          facts: [
            fact('Platform', host.platform),
            fact('Last contact', host.lastContact + (host.fixture ? ' · fixture' : ' · hosts_list')),
            fact('Contact', summary.contact),
            fact('Readiness', summary.readiness),
            fact('New-work intake', summary.admission),
            fact(slotBasis(host, stale), (host.used ?? 'Unknown') + ' / ' + (host.cap ?? 'unknown')),
            ...(!href ? [fact('Owner link', 'Unavailable for this synthetic host')] : []),
          ],
        };
      }
    } else if (ref.kind === 'account') {
      const account = findAccount(ref.id, ref.code);
      if (account) {
        const withheld = objectPath().split('?')[0] === page + '-readonly' && account.name === 'sample-antigravity';
        const summary = accountSummary(account, isStale(objectPath()), quotaMode(objectPath()));
        data = {
          kind: 'account', id: accountId(account), code: account.name, title: account.name,
          harness: account.harness,
          factStates: { 'Placement eligibility': { family: 'placementEligibility', state: summary.eligibilityState } },
          path: withheld ? null : ownerHash(account.ownerHref),
          facts: [
            fact('Provider / harness', account.provider + ' · ' + account.harness),
            fact('Intake policy', summary.policy),
            fact('Placement eligibility', summary.eligibility),
            fact('Quota coverage', summary.coverage),
            ...summary.windows.flatMap(window => [
              fact(window.label + ' quota', windowQuota(window)),
              fact(window.label + ' reading', window.observed + ' · ' + window.source + ' · ' + window.freshness),
              fact(window.label + ' reset', window.reset),
            ]),
            fact('Account visibility', 'Record present in scoped account_list; project take unobserved'),
            fact('Host bindings', account.bindingCount + ' reported · login readiness unobserved'),
            ...(withheld ? [fact('Owner link', 'Unavailable in this read-only rehearsal')] : []),
          ],
        };
      }
    } else if (ref.kind === 'execution' && ref.id === runId) {
      data = {
        kind: 'execution', id: runId, title: 'Sample document check', state: 'running', harness: 'codex', path: '#' + rehearsalPath(runPath),
        facts: [fact('Started', '06 Dec · 19:44:00'), fact('Task', 'T-FLT-8142'), fact('Host', 'sample-linux'), fact('Account', 'sample-secondary')],
      };
    } else if (ref.kind === 'task' && ref.code === 'T-FLT-8141') {
      data = { kind: 'task', id: 'T-FLT-8141', code: ref.code, title: waitingTaskTitle, state: 'waiting',
        facts: [fact('Sample task state', 'Waiting for a question · sample')],
        path: waitingTaskHref };
    } else if (ref.kind === 'task' && ref.code === 'T-FLT-8142') {
      data = { kind: 'task', id: 'T-FLT-8142', code: ref.code, title: 'Connected design book', facts: [], path: '#/projects/FLT/tasks/T-FLT-8142?pilot=balancing-reuse' };
    } else if (ref.kind === 'project' && (ref.code === 'FLT' || ref.code === 'DZN')) {
      const fleet = ref.code === 'FLT';
      data = {
        kind: 'project', id: ref.code, code: ref.code, title: fleet ? 'Fleet' : 'Design',
        facts: fleet ? [] : [fact('Scope', 'Fixture project'), fact('Owner link', 'Unavailable in this rehearsal')],
        path: fleet ? '#/projects/FLT?pilot=balancing-reuse' : null,
      };
    }
    return { data, error: data ? null : 'Canonical detail is unavailable in this preview' };
  },
  open(path) {
    const trigger = document.activeElement;
    if (!(trigger instanceof HTMLElement)) return;
    if (path === waitingTaskHref) {
      beforeOwnerLink(trigger);
      location.assign(path);
      return;
    }
    if (!path.startsWith('#/') || !(path.slice(1) in ownerSamples)) return;
    openChild(path.slice(1), 'owner-title', to => { location.hash = to; }, trigger);
  },
};

function plainClick(e: MouseEvent) {
  return !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && e.button === 0;
}

function EvidenceLink(p: { href: string; anchor: string; children: JSX.Element; externalMark?: boolean }) {
  return <a class="bal-link" data-bal-anchor={p.anchor} href={p.href}
    onClick={e => { if (plainClick(e)) beforeOwnerLink(e.currentTarget); }}>
    {p.children}<Show when={p.externalMark !== false}><Icon name="external-link" /></Show>
  </a>;
}

function HostReference(p: { name: string; anchor: string; stale?: boolean }) {
  return <span data-bal-anchor={p.anchor} class="bal-reference">
    <EntityCode kind="host" id={p.name} code={p.name} state={p.stale || hosts.find(host => host.name === p.name)?.contactFresh === false ? undefined : hosts.find(host => host.name === p.name)?.runtime} />
  </span>;
}

function AccountReference(p: { account: Account; anchor: string }) {
  return <span data-bal-anchor={p.anchor} class="bal-reference">
    <EntityCode kind="account" id={accountId(p.account)} code={p.account.name} />
  </span>;
}

export function ProjectReference(p: { code: string; anchor: string }) {
  return <span data-bal-anchor={p.anchor} class="bal-reference">
    <EntityCode kind="project" code={p.code} form="full" title={p.code === 'FLT' ? 'Fleet' : 'Design'} />
  </span>;
}

export function RunReference(p: { anchor: string }) {
  return <span data-bal-anchor={p.anchor} class="bal-reference">
    <EntityCode kind="execution" id={runId} form="full" title="Sample document check" state="running" />
  </span>;
}

function LocalLink(p: { to: string; anchor: string; children: JSX.Element }) {
  const [, go] = useHashLocation();
  return <a data-bal-anchor={p.anchor} class="bal-link" href={'#' + p.to} onClick={e => {
    if (!plainClick(e)) return;
    e.preventDefault();
    const heading = p.to === '/live' ? 'origin-title'
      : p.to === page || p.to === page + '-readonly' ? 'balancing-title' : 'comparison-title';
    openChild(p.to, heading, go, e.currentTarget);
  }}>{p.children}</a>;
}

function ScenarioLink(p: { path: string; current?: boolean; children: JSX.Element }) {
  return <a class="bal-link" href={'#' + p.path} aria-current={p.current ? 'page' : undefined}
    onClick={e => { if (plainClick(e) && replaceSystemScenario(p.path)) e.preventDefault(); }}>{p.children}</a>;
}

function Tag(p: { children: JSX.Element }) {
  return <span class="chip">{p.children}</span>;
}

function Slots(p: { host: Host; stale?: boolean }) {
  const basis = () => slotBasis(p.host, p.stale);
  return <div class="bal-slots" aria-label={basis() + ' · ' + (p.host.used ?? 'unknown') + ' of ' + (p.host.cap ?? 'unknown')}>
    <div><Num m={{ value: p.host.used, basis: p.host.used === null ? 'unavailable' : 'measured' }} kind="count" />
      <span class="muted"> / <Num m={{ value: p.host.cap, basis: p.host.cap === null ? 'unavailable' : 'measured' }} kind="count" /> slots</span></div>
    <span class="muted">{basis()}{p.host.cap === null ? ' · capacity unknown' : ''}</span>
    <Show when={p.host.used !== null && p.host.cap !== null && p.host.contactFresh !== false && !p.stale}>
      <div aria-hidden="true"><FillBar total={p.host.cap!} segments={[{ label: 'Reported slots', bytes: p.host.used! }]} unit="percent" /></div>
    </Show>
  </div>;
}

function HostFacts(p: { host: Host; stale?: boolean }) {
  const summary = () => hostSummary(p.host, p.stale);
  return <dl class="bal-host-facts">
    <div><dt>Contact</dt><dd><Show when={!p.stale && p.host.contactFresh !== false} fallback={<span>{summary().contact}</span>}>
      <StateBadge family="host" state={p.host.runtime} />{p.host.fixture && ' · fixture'}
    </Show></dd></div>
    <div><dt>Readiness</dt><dd>{summary().readiness}</dd></div>
    <div><dt>Intake</dt><dd>
      <Show when={summary().paused} fallback={<span>{summary().admission}</span>}>
        <span class="bal-inline-state"><span aria-hidden="true"><StateBadge family="intake" state="paused" compact /></span>{summary().admission}</span>
      </Show>
    </dd></div>
  </dl>;
}

export function HostRow(p: { host: Host; selected?: boolean; readonly?: boolean; choose?: () => void; stale?: boolean }) {
  return <li class="bal-host" data-selected={p.selected ? '' : undefined} data-host-record={p.host.name} data-paused={p.host.intake === 'New work paused' ? '' : undefined}>
    <div class="bal-resource-title">
      <HostReference name={p.host.name} anchor={'host-ref-' + p.host.name} stale={p.stale} />
      <span class="muted">{p.host.platform}</span>
    </div>
    <HostFacts host={p.host} stale={p.stale} />
    <Slots host={p.host} stale={p.stale} />
    <div class="bal-host-action">
      <span class="bal-contact muted">Last contact <time datetime={p.host.contactAt}>{p.host.lastContact}</time></span>
      <Show when={p.choose && !p.readonly}><span data-bal-anchor={'select-host-' + p.host.name}>
        <Button label={p.selected ? 'In draft context' : 'Use in draft'} name={`Use ${p.host.name} in draft`}
          kind="quiet" pressed={p.selected} onClick={p.choose} />
      </span></Show>
    </div>
  </li>;
}

export function QuotaView(p: { path: string }) {
  return <Choice label="Quota view" options={quotaMode(p.path) === 'confirmed-fixture' ? [...quotaViews] : quotaViews.slice(0, 2)} value={quotaMode(p.path)}
    onChange={mode => {
      const next = quotaPath(p.path, mode as QuotaMode);
      if (p.path.split('?')[0] === resourceComparison && history.state?.fleetBalancing?.from) {
        const oldURL = location.href;
        history.replaceState(history.state, '', '#' + next);
        window.dispatchEvent(new HashChangeEvent('hashchange', { oldURL, newURL: location.href }));
      } else {
        location.hash = next;
      }
    }} />;
}

export function AccountRow(p: { account: Account; selected?: boolean; readonly?: boolean; choose?: () => void; details?: boolean; stale?: boolean; quota?: QuotaMode }) {
  const summary = () => accountSummary(p.account, p.stale, p.quota);
  return <li class="bal-account" data-account-record={p.account.name} data-selected={p.selected ? '' : undefined}>
    <div class="bal-resource-title">
      <HarnessMark h={p.account.harness} />
      <AccountReference account={p.account} anchor={'account-ref-' + p.account.name} />
    </div>
    <div class="bal-account-title">
      <div class="bal-account-intake"><span class="muted">{p.account.provider} · Intake policy</span>
        <span>{summary().policy}</span>
      </div>
      <div class="bal-account-intake" data-account-eligibility>
        <span class="muted">Placement eligibility</span>
        <StateBadge family="placementEligibility" state={summary().eligibilityState} />
      </div>
      <span class="muted">{p.account.work}</span>
      <Show when={p.choose && !p.readonly}><span data-bal-anchor={'select-account-' + p.account.name}>
        <Button label={p.selected ? 'In draft context' : 'Use in draft'} name={`Use ${p.account.name} in draft`}
          kind="quiet" pressed={p.selected} onClick={p.choose} />
      </span></Show>
    </div>
    <div class="bal-quota" data-account-quota>
      <span>{summary().coverage}</span>
      <Show when={p.quota !== 'last-recorded' && summary().outsideSelection}>
        <span class="muted">Last recorded</span>
      </Show>
      <For each={summary().windows}>{reading => <div class="bal-quota-window">
        <div><b>{windowQuota(reading)}</b><span class="muted"> · {reading.label} · {reading.used}% used</span></div>
        <FillBar total={100} segments={[{ label: 'Used', bytes: reading.used }]} unit="percent" />
      </div>}</For>
      <Show when={summary().windows.length}>
        <Disclosure summary="Reading details" summaryClass="bal-quota-summary">
          <dl class="bal-quota-provenance">
            <For each={summary().windows}>{reading => <div>
              <dt>{reading.label}</dt>
              <dd><time datetime={reading.readAt}>{reading.observed}</time> · {reading.freshness}</dd>
              <dd>{reading.source}</dd>
              <dd>Reset <time datetime={reading.resetAt}>{reading.reset}</time></dd>
            </div>}</For>
          </dl>
        </Disclosure>
      </Show>
    </div>
    <Show when={p.details || p.account === accounts[0]}>
      <div class="bal-account-detail">
        <div><b>Visibility</b><span>Observed catalogue record. Project take and person scope unobserved.</span></div>
        <div><b>Host bindings</b><span><Num m={{ value: p.account.bindingCount, basis: 'measured' }} kind="count" /> reported. Login readiness unobserved.</span></div>
      </div>
    </Show>
  </li>;
}

export function BalancingShortcut() {
  const [, go] = useHashLocation();
  const start = (e: MouseEvent) => {
    if (!plainClick(e)) return;
    e.preventDefault();
    openChild(page, 'balancing-title', go, e.currentTarget as HTMLElement);
  };
  return <a id="balancing-shortcut" data-bal-anchor="balancing-shortcut" class="bal-link" href={'#' + page} onClick={start}><Icon name="sliders-horizontal" /> Balancing <Icon name="chevron-right" /></a>;
}

function Origin(p: { fromLive: boolean }) {
  return <div class="bal-page" data-balancing>
    <header class="bal-head">
      <div>
        <Tag>Navigation rehearsal</Tag>
        <h1 tabindex={-1} data-bal-anchor="origin-title">{p.fromLive ? 'Live' : 'System'}</h1>
        <p>{p.fromLive ? 'Operating overview · host activity and work in flight' : 'System resources and operating settings'}</p>
      </div>
    </header>
    <Panel title={p.fromLive ? 'Hosts in view' : 'System resources'}>
      <Show when={p.fromLive} fallback={<div class="bal-origin-content bal-origin-links">
        <LocalLink to={hostComparison} anchor="system-hosts">Hosts</LocalLink>
        <LocalLink to={accountComparison} anchor="system-accounts">Accounts &amp; Limits</LocalLink>
      </div>}>
        <div class="bal-origin-content"><ExpandedHost /></div>
      </Show>
      <div class="bal-origin-content bal-origin-links">
        <BalancingShortcut />
        <EvidenceLink anchor="origin-deployed" href={p.fromLive ? live : 'https://fleet.example.invalid/system'}>{p.fromLive ? 'Open Sample Live' : 'Open Sample System'}</EvidenceLink>
      </div>
    </Panel>
  </div>;
}

function Balancing(p: SceneProps) {
  const [, go] = useHashLocation();
  const scenario = () => p.path === draftPath ? parent(p.path) : p.path;
  const inState = (key: string) => scenario().split('?')[0] === page + '-' + key;
  const paused = () => inState('paused');
  const stale = () => inState('stale');
  const scoped = () => inState('scoped');
  const readonly = () => inState('readonly');
  const empty = () => inState('empty');
  const currentProject = () => scoped() ? 'FLT' : selection().project;
  const shownHosts = () => scoped() ? [hosts[0]] : paused() ? [pausedHost, hosts[0], hosts[1], hosts[3]] : hosts;
  const shownAccounts = () => scoped() ? [accounts[1]] : accounts;
  const selectedHost = () => shownHosts().find(h => h.name === selection().host) ?? shownHosts()[0];
  const selectedAccount = () => shownAccounts().find(a => a.name === selection().account) ?? shownAccounts()[0];
  const draftVisible = () => p.path === draftPath;
  const context = () => ({ host: selectedHost(), account: selectedAccount(), project: currentProject() });
  const contextKey = () => [selectedHost().name, selectedHost().intake, selectedAccount().name, currentProject()].join('|');
  const draftKey = () => activeDraft() ?? contextKey();
  const draft = () => getDraft(draftKey()) ?? makeDraft();
  const draftSelection = () => ({
    host: shownHosts().find(h => h.name === draft().context.host) ?? selectedHost(),
    account: accounts.find(a => a.name === draft().context.account) ?? selectedAccount(),
    project: draft().context.project,
  });
  const proposedIntake = (host: Host) => host.intake === 'New work paused' ? 'Eligible' : 'New work paused';
  const defaultNote = ({ host, account, project }: ReturnType<typeof context>) => [
    `Please review ${proposedIntake(host) === 'Eligible' ? 'resuming new work' : 'pausing new work'} on ${host.name} for ${project}.`,
    `Host intake: ${host.intake}; slots: ${host.used === null || host.contactFresh === false ? 'current occupancy unknown' : host.used + '/' + (host.cap ?? 'unknown') + ' reported'}. Account: ${account.name} (${account.harness}); take: ${account.projects}.`,
    `Project preference: unobserved in this packet; project-only pins are a target. The sample shows one placement on sample-linux with sample-secondary.`,
    'Keep running work in place. Can you verify which queued jobs would move or wait, and whether a resume time and undo record are available?',
    `Evidence: ${liveEvidence}`,
  ].join('\n\n');
  const makeDraft = (): Draft => ({
    context: { host: selectedHost().name, account: selectedAccount().name, project: currentProject() },
    text: defaultNote(context()), recipient: 'hal0',
  });
  const openDraft = (e: MouseEvent) => {
    if (!plainClick(e)) return;
    e.preventDefault();
    if (draftVisible()) {
      document.querySelector<HTMLElement>('[data-bal-anchor="draft-title"]')?.focus();
      return;
    }
    const key = contextKey();
    if (!getDraft(key)) putDraft(key, makeDraft());
    setActiveDraft(key);
    openChild(draftPath, 'draft-title', go, e.currentTarget as HTMLElement);
  };
  const close = () => closeChild(p.path);
  const origin = () => parent(p.path);
  const backLabel = () => {
    const pathname = new URL(origin(), fleetOrigin).pathname;
    return pathname === system ? 'System' : (pathname === livePreview || pathname === '/live') ? 'Live'
      : pathname === '/tasks/connected' ? 'Design book' : 'Balancing';
  };
  const intakeFact = () => draftSelection().host.intake === 'Unknown' ? 'Unknown in live host read' : draftSelection().host.intake;

  return <div class="bal-page" data-balancing>
    <div class="bal-top">
      <Button label={'Close and return to ' + backLabel()} icon="x" iconOnly kind="quiet" onClick={close} />
      <span class="bal-top-right"><Tag>Proposed revision</Tag><Tag>{paused() ? 'Paused host simulation' : 'Simulated controls'}</Tag></span>
    </div>
    <header class="bal-head">
      <div>
        <h1 id="balancing-title" data-bal-anchor="balancing-title" data-book-arrival tabindex={-1}>Balancing</h1>
        <p>Where new work can run, and why Fleet placed it there.</p>
        <EvidenceLink href={baseline} anchor="exact-baseline">Before · R-FLT-8143</EvidenceLink>
      </div>
      <Show when={!empty() && !readonly()}>
        <div id="bal-discuss" data-bal-anchor="discuss">
          <Button label="Discuss with HAL0 / PM" icon="messages-square" kind="primary" onClick={openDraft} />
        </div>
      </Show>
    </header>

    <Show when={stale()}>
      <div class="bal-notice"><Icon name="triangle-alert" /><span><b>Stale preview data.</b> Packet at {packetTime}. Contact, readiness, quota and occupancy may have changed.</span></div>
    </Show>
    <Show when={readonly()}>
      <div class="bal-notice"><Icon name="shield" /><span><b>Read-only view.</b> Placement and evidence are visible. Draft and settings controls require the appropriate project or resource role.</span></div>
    </Show>

    <Show when={draftVisible() && !readonly() && !empty()}>
      <Panel title="Unsent draft" class="bal-draft" actions={<Button label="Close draft" icon="x" kind="quiet" onClick={close} />}>
        <div data-draft class="bal-body">
          <h3 class="sr-only" id="bal-draft-title" data-bal-anchor="draft-title" tabindex={-1}>Context and proposed effects</h3>
          <div class="bal-recipient"><b>To</b>
            <Choice label="Draft recipient" options={[{ id: 'hal0', label: 'HAL0' }, { id: 'pm', label: 'Fleet PM' }]}
              value={draft().recipient} onChange={id => putDraft(draftKey(), { ...draft(), recipient: id === 'pm' ? 'pm' : 'hal0' })} />
          </div>
          <div class="bal-draft-context">
            <span><b>Host</b> <HostReference name={draftSelection().host.name} anchor="draft-host" /></span>
            <span><b>Project</b> <ProjectReference code={draftSelection().project} anchor="draft-project" /></span>
            <span><b>Account</b> <AccountReference account={draftSelection().account} anchor="draft-account" /></span><span><b>Harness</b> {draftSelection().account.harness}</span>
          </div>
          <div class="bal-compare">
            <div><span class="muted">Current intake</span><b>{intakeFact()}</b></div>
            <div><span class="muted">Proposed intake · simulation</span><b>{proposedIntake(draftSelection().host)}</b></div>
          </div>
          <dl class="bal-facts">
            <dt>Queued work</dt><dd>Eligible jobs could move to another ready host. Host-restricted jobs could wait. Counts and affected run IDs are unobserved.</dd>
            <dt>Active work</dt><dd>Existing processes would stay where they run in this simulation. Current occupancy is unknown when the host’s contact is stale.</dd>
            <dt>Dry run</dt><dd>{draftSelection().host.name} · intake → {proposedIntake(draftSelection().host).toLowerCase()} · reason: maintenance rehearsal. Coordinator dry-run output is unavailable.</dd>
            <dt>Expiry / undo</dt><dd>{paused() ? '21:00 simulated resume.' : 'No expiry recorded.'} Undo needs a change ID. No change record or undo readback exists.</dd>
          </dl>
          <div class="bal-notice-inline"><EvidenceLink href={liveEvidence} anchor="draft-evidence">Live evidence</EvidenceLink> <span class="muted">Draft fixture · local only</span></div>
          <TextField label="Draft message" value={draft().text}
            onChange={text => putDraft(draftKey(), { ...draft(), text })} multiline
            help="Close preserves this draft in the preview. It stays unsent." />
        </div>
      </Panel>
    </Show>

    <Show when={!empty()} fallback={<div data-empty><Panel title="No placement evidence in this scope">
      <Empty text="No visible hosts, accounts or recent routing decisions. Open the full overview or return to Live."
        action={<ScenarioLink path={page}>Open all resources <Icon name="chevron-right" /></ScenarioLink>} />
    </Panel></div>}>
      <div class="bal-scope">
        <span><Icon name="sliders-horizontal" /> <Show when={scoped()} fallback={<b>All projects</b>}><ProjectReference code="FLT" anchor="viewing-scope" /></Show>
          <span class="muted">{scoped() ? ' · Visible Fleet resources only' : ' · Resource and placement evidence'}</span></span>
        <ScenarioLink path={scoped() ? page : page + '-scoped'}>{scoped() ? 'Clear scope' : 'Scope to Fleet'}</ScenarioLink>
      </div>

      <div class="bal-layout">
        <div class="bal-resources">
          <Panel title="Hosts" actions={<span class="muted bal-head-note">Runtime and new work</span>}>
            <ul class="bal-list bal-hosts" aria-label="Hosts and active slots">
              <For each={shownHosts()}>{host => <HostRow host={host} selected={selectedHost().name === host.name} readonly={readonly()} stale={stale()} choose={() => setSelection(old => ({ ...old, host: host.name }))} />}</For>
            </ul>
            <div class="bal-foot">
              <span><b>{selectedHost().name}</b> · {selectedHost().why}</span>
              <span class="muted">Read-only packet · <time datetime={snapshotAt}>{packetTime}</time>. Host intake was absent. Studio Linux and the paused example are fixtures.</span>
            </div>
          </Panel>

          <Panel title="Accounts &amp; logins" actions={<QuotaView path={scenario()} />}>
            <ul class="bal-list" aria-label="Account records">
              <For each={shownAccounts()}>{account => <AccountRow account={account} selected={selectedAccount().name === account.name} readonly={readonly()} stale={stale()} quota={quotaMode(scenario())} choose={() => setSelection(old => ({ ...old, account: account.name }))} />}</For>
            </ul>
            <div class="bal-foot muted">
              Provider identity matches are unverified. Readings stay with their individual records. Expected unused quota is a target.
            </div>
          </Panel>
        </div>

        <aside class="bal-inspector" aria-label="Placement and project context">
          <Panel title="Placement evidence" actions={<Tag>Recorded decision</Tag>}>
            <div class="bal-body">
              <h3 class="bal-run">Sample placement</h3>
              <dl class="bal-facts" data-recorded-placement>
                <dt>Decision time</dt><dd><time datetime={placementReadback.atUtc}>{evidenceTime(placementReadback.atUtc)}</time></dd>
                <dt>Chosen account</dt><dd><AccountReference account={accounts[0]} anchor="run-account" /></dd>
                <dt>Chosen host</dt><dd><HostReference name="sample-linux" anchor="run-host" /></dd>
                <dt>Same-host alternative</dt><dd><AccountReference account={accounts[1]} anchor="run-alternative" /></dd>
                <dt>Basis</dt><dd>One synthetic placement record. Sample warning counts per pair: {placementReadback.candidates.map(candidate => candidate.warningCount).join(", ")}. Details, selection rationale and model are unknown.</dd>
                <dt>Aggregate order</dt><dd>Unknown. Any pooled ordering is conceptual.</dd>
              </dl>
              <div class="bal-run-meta"><span class="muted">Earlier retained execution</span><RunReference anchor="run-ref" /></div>
            </div>
            <div class="bal-foot bal-wait">
              <div class="bal-run-meta"><StateBadge family="execution" state="waiting" /><span class="muted">Simulation</span></div>
              <p>{paused() ? 'A host-restricted queued job waits for admission to resume.' : 'A Codex job scoped to one host waits when no ready login on that host can take it.'}</p>
              <Show when={paused()}><div class="bal-run-meta"><span class="muted">Restricted host</span><HostReference name="sample-mac" anchor="wait-host" /></div></Show>
              <div class="bal-run-meta"><span class="muted">Observed separately</span>
                <span data-bal-anchor="wait-task"><EntityCode kind="task" code="T-FLT-8141" state="waiting" /></span>
                <span class="muted">Waiting for a question. Placement wait details are unobserved.</span>
              </div>
            </div>
          </Panel>

          <Panel title="Project routing">
            <div class="bal-body">
              <div class="bal-project-controls">
                <ProjectReference code={currentProject()} anchor="project-ref" />
                <Show when={!scoped() && !readonly()}>
                  <EntityPicker label="Draft project" nodes={[...projectNodes]} value={selection().project}
                    onChange={id => { if (id === 'FLT' || id === 'DZN') setSelection(old => ({ ...old, project: id })); }} />
                </Show>
              </div>
              <dl class="bal-facts bal-project-facts">
                <dt>Preferences</dt><dd>{currentProject() === 'FLT' ? 'Current Fleet subscription order is unobserved in this packet. ' : 'DZN order is unobserved in this preview. '}Generic prefer and avoid are targets.</dd>
                <dt>Hard constraints</dt><dd>Explicit run requirements, access and ready bindings filter candidates. Project-only pins are a target.</dd>
                <dt>Actual pick</dt><dd>See the individual audited run above.</dd>
              </dl>
              <p class="muted">Model classes and full continuation rules are documented targets. Last host and account ranking exists in code.</p>
              <Show when={currentProject() === 'FLT'}><EvidenceLink href="https://fleet.example.invalid/projects/FLT/setup" anchor="project-setup">Fleet project setup</EvidenceLink></Show>
            </div>
          </Panel>

          <Panel title="Controls and authority">
            <div class="bal-body">
              <p><b>Existing</b> · System shows host and account evidence. Existing intake and cap operations are restricted to the resource holder or owner.</p>
              <div class="bal-notice-inline">
                <LocalLink to={resourceComparison} anchor="host-list">Compare resources</LocalLink>
              </div>
              <p><b>Target</b> · Dry run, expiry, project-only placement, preferences, model classes and undo. Project, director and architect scopes apply.</p>
              <Show when={!readonly() && !empty()}>
                <span data-bal-anchor="authority-discuss" hidden={draftVisible()}><Button label="Open unsent draft" icon="messages-square" kind="quiet" onClick={openDraft} /></span>
              </Show>
            </div>
          </Panel>
        </aside>
      </div>
    </Show>

    <footer class="bal-footer">
      <Disclosure summary="Preview states"><nav class="bal-scenarios" aria-label="Preview states">
        <For each={states}>{state => state.path === draftPath
          ? <Show when={!readonly() && !empty()}>
            <a class="bal-link" data-bal-anchor="draft-scenario" href={'#' + draftPath} onClick={openDraft}>{state.label}</a>
          </Show>
          : <ScenarioLink path={state.path} current={p.path === state.path}>{state.label}</ScenarioLink>}</For>
        <ScenarioLink path="/live">Live shortcut</ScenarioLink>
        <ScenarioLink path={system}>System entry</ScenarioLink>
      </nav></Disclosure>
      <div class="bal-notice-inline"><EvidenceLink href={liveEvidence} anchor="live-snapshot">Sample snapshot</EvidenceLink><EvidenceLink href={reuseReview} anchor="reuse-review">Reuse review</EvidenceLink><EvidenceLink href={live} anchor="deployed-live">Sample Live</EvidenceLink></div>
    </footer>
  </div>;
}

const liveSlots: WorkerSlotProps[] = [
  { slot: 1, state: 'busy', title: 'Sample document check', code: 'T-FLT-8142', harness: 'codex' },
  { slot: 2, state: 'busy', title: 'Work identity unobserved' },
  { slot: 3, state: 'busy', title: 'Work identity unobserved' },
  { slot: 4, state: 'busy', title: 'Sample queue check' },
  { slot: 5, state: 'idle', free: 22 },
];

export function ExpandedHost(p: { graphs?: HostGraphOptions; plainIdentity?: boolean }) {
  const band: HostBandProps = {
    name: 'sample-linux',
    get identity() { return p.plainIdentity ? undefined : <HostReference name="sample-linux" anchor="live-host-ref" />; },
    state: 'normal', facts: 'Linux · 4 / 26 active', slots: liveSlots,
    strip: { now: Date.parse(snapshotAt), runs: [{ start: Date.parse(runAt), end: null }] },
  };
  return <div class="bal-expanded-host">
    <Show when={p.graphs} keyed fallback={<HostBand {...band} />}>
      {graphs => <HostBandWithGraphs {...graphs} band={band} />}
    </Show>
    <HostFacts host={hosts[0]} />
    <Show when={!p.graphs}>
      <p class="muted">Last contact <time datetime={hosts[0].contactAt}>{hosts[0].lastContact}</time>. The strip shows the earlier retained execution sample. Other run details are unobserved.</p>
    </Show>
  </div>;
}

export function DecisionFacts() {
  return <>
    <div class="bal-run-meta"><span class="muted">Related task</span><span data-bal-anchor="related-task"><EntityCode code="T-FLT-8142" kind="task" /></span></div>
    <dl class="bal-facts">
      <dt>Started</dt><dd><time datetime={runAt}>06 Dec · 19:44:00</time></dd>
      <dt>Chosen account</dt><dd><AccountReference account={accounts[0]} anchor="run-account" /></dd>
      <dt>Chosen host</dt><dd><HostReference name="sample-linux" anchor="run-host" /></dd>
      <dt>Harness / model</dt><dd>Codex · gpt-6.2-sol</dd>
      <dt>Alternative</dt><dd><AccountReference account={accounts[1]} anchor="run-alternative" /> on the same host</dd>
      <dt>Reason</dt><dd>First eligible pair in the recorded order. An owner preference is unobserved.</dd>
    </dl>
  </>;
}

function RouteBack(p: { path: string; fallback: string }) {
  const label = () => {
    const [path, query] = parent(p.path, p.fallback).split('?');
    const params = new URLSearchParams(query);
    const comparison = params.get('pilot') === 'balancing-reuse';
    if (path === '/system/hosts') return comparison ? 'Host comparison' : 'Hosts';
    if (path === '/system/accounts') return comparison ? 'Account comparison' : 'Accounts & Limits';
    if (path === system) return params.get('view') === 'hosts' ? 'Hosts' : 'System';
    if (path === resourceComparison) return 'resource comparison';
    if (path === page || states.some(state => state.path === path)) return 'Balancing';
    if (path === '/tasks/connected') return 'Design book';
    if (path === '/live' || path === livePreview) return 'Live';
  };
  return <Button label={label() ? 'Close and return to ' + label() : 'Close'} icon="x" iconOnly kind="quiet"
    onClick={() => closeChild(p.path, p.fallback)} />;
}

function Comparison(p: { path: string }) {
  const combined = () => p.path.split('?')[0] === resourceComparison;
  const host = () => p.path === hostComparison;
  return <div class="bal-page" data-balancing data-reuse-comparison>
    <div class="bal-top"><RouteBack path={p.path} fallback={page} /><span class="muted">Same-shell read-only rehearsal</span></div>
    <header class="bal-head"><h1 data-bal-anchor="comparison-title" tabindex={-1}>{combined() ? 'Compare resources' : host() ? 'Hosts' : 'Accounts & Limits'}</h1></header>
    <Show when={combined() || host()}>
      <Panel title={combined() ? 'Hosts' : 'Compact host row'}>
        <ul class="bal-list" aria-label="Hosts and active slots"><For each={combined() ? hosts : hosts.slice(0, 1)}>{record =>
          <HostRow host={record} selected={false} readonly />
        }</For></ul>
      </Panel>
    </Show>
    <Show when={!host()}>
      <Panel title={combined() ? 'Accounts & Limits' : 'Account records'} actions={<QuotaView path={p.path} />}>
        <ul class="bal-list" aria-label="Fleet account records"><For each={accounts}>{account =>
          <AccountRow account={account} readonly details quota={quotaMode(p.path)} />
        }</For></ul>
      </Panel>
    </Show>
    <Show when={!combined()}>
      <div class="bal-origin-links">
        <LocalLink to={page} anchor="comparison-balancing">System › Balancing</LocalLink>
        <Show when={host()} fallback={<LocalLink to={page + '-readonly'} anchor="comparison-placement">Balancing · read-only</LocalLink>}>
          <LocalLink to="/live" anchor="comparison-live">Live · expanded host</LocalLink>
        </Show>
        <EvidenceLink href={fleetOrigin + p.path.split('?')[0]} anchor="comparison-production">Open sample page</EvidenceLink>
      </div>
    </Show>
  </div>;
}

function Owner(p: { path: string; sample: OwnerSample }) {
  const sample = p.sample;
  const title = sample.kind === 'host' ? sample.host.name : sample.kind === 'account' ? sample.account.name
    : sample.kind === 'execution' ? 'Sample document check' : sample.kind === 'task' ? 'T-FLT-8142 · Connected design book' : 'FLT · Fleet';
  const fallback = sample.kind === 'host' ? hostComparison : sample.kind === 'account' ? accountComparison : page;
  const href = sample.kind === 'host' ? hostHref(sample.host.name)! : sample.kind === 'account' ? sample.account.ownerHref : sample.href;
  return <article class="bal-page detail" data-balancing data-owner-rehearsal>
    <div class="bal-top"><RouteBack path={p.path} fallback={fallback} /><span class="muted">Owner detail rehearsal</span></div>
    <header class="bal-head"><h1 data-bal-anchor="owner-title" tabindex={-1}>{title}</h1>
      <EvidenceLink href={href} anchor="canonical-owner">Open in Fleet</EvidenceLink></header>
    <Switch>
      <Match when={sample.kind === 'host' && sample.host}>
        {host => <DetailSection title="Host state"><ul class="bal-list"><HostRow host={findHost(host().name, isPaused(originPath())) ?? host()} readonly stale={isStale(originPath())} /></ul></DetailSection>}
      </Match>
      <Match when={sample.kind === 'account' && sample.account}>
        {account => <DetailSection title="Quota and host logins"><ul class="bal-list"><AccountRow account={account()} readonly details stale={isStale(originPath())} quota={quotaMode(originPath())} /></ul></DetailSection>}
      </Match>
      <Match when={sample.kind === 'execution'}><DetailSection title="Earlier retained placement"><div class="bal-body"><DecisionFacts /></div></DetailSection></Match>
      <Match when={sample.kind === 'task' || sample.kind === 'project'}><p class="muted">Read-only reference from the placement rehearsal.</p></Match>
    </Switch>
  </article>;
}

export default function Scene(p: SceneProps) {
  const fromLive = () => p.path === '/live' || p.path === livePreview;
  const origin = () => fromLive() || p.path === system;
  createEffect(() => p.path, path => restore(path));
  onSettled(() => {
    const resume = () => restore(p.path);
    resume();
    addEventListener('pageshow', resume);
    return () => removeEventListener('pageshow', resume);
  });
  return <Switch fallback={<Balancing path={p.path} />}>
    <Match when={origin()}><Origin fromLive={fromLive()} /></Match>
    <Match when={p.path === hostComparison || p.path.split('&quota=')[0] === accountComparison || p.path.split('?')[0] === resourceComparison}><Comparison path={p.path} /></Match>
    <Match when={ownerSamples[p.path]} keyed>{sample => <Owner path={p.path} sample={sample} />}</Match>
  </Switch>;
}
