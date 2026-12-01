import { ProjectFrame as SharedProjectFrame } from '../project-frame.tsx';
import { harborColor } from '../project/model.ts';
import { createMemo, For, Match, Show, Switch } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  ArtifactView, Avatar, DetailHead, DetailSection, Empty, EntityCode, KvRow, ResultViewer,
  ProjectTile, StateBadge, TabBar, type EntityCardData, type EntityCardSource,
} from '../../../../../../src/index.ts';
import { bookClose, bookCloseContext, bookGo, bookPath, taskReadContext } from '../routes.ts';
import { BotConfigurationScene } from './bot.tsx';
import { deliveryItems, swarmArtifacts, taskBoard } from './data.ts';
import { DeliveryScene } from './delivery.tsx';
import { ConfigureLink } from './links.tsx';
import { prTitle, taskCode, taskId } from './model.ts';
import { closeProjectGrant, ProjectGrantDetail } from '../project-access.tsx';
import { closeSetupJourney, setupJourney } from './setup-journeys.tsx';
import { ProjectSetupScene } from './setup.tsx';
import type { SetupScope } from './project-evidence.ts';
import { TaskSwarmScene } from './swarm.tsx';
import { openSwarmResult, swarmResultSource } from './swarm-navigation.ts';
import {
  allDelivery, botAutomations, botSections, configureRoute, fleetSetupPath, harborDelivery, quayDelivery,
  projectFacets, releaseQuery, resultPath, swarmPath, swarmTimeline, taskPath,
} from './paths.ts';

const details: EntityCardData[] = [
  { id: taskId, kind: 'task', code: taskCode, title: prTitle, path: taskPath, facts: [] },
  ...swarmArtifacts.map(({ id, code, name, path }) => ({ id, code, kind: 'result' as const, title: name, path, facts: [] })),
];
export const configureCards: EntityCardSource = {
  useCard(ref) {
    const data = details.find(item => item.kind === ref.kind && (item.id === ref.id || item.code === ref.code));
    return { data: data ? { ...data, path: '#' + data.path } : null, error: data ? null : 'This reference is outside the Configure fixture.' };
  },
  open: to => {
    const path = to.slice(1);
    // The shared card refocuses its trigger before following Open.
    const focus = document.activeElement?.closest<HTMLElement>('[data-configure-swarm-result]')?.dataset.bookFocus;
    if (focus && swarmArtifacts.some(item => item.path === path)) openSwarmResult(path, focus);
    else bookGo(path);
  },
};

function DeliveryList(p: { base: string; project?: string; empty: boolean }) {
  const items = () => p.empty ? [] : deliveryItems.filter(item => !p.project || item.project === p.project);
  return <>
    <Show when={p.project !== 'TST'}><DetailHead title={p.project === 'QAY' ? 'Quay Delivery' : 'All Delivery'}
      onClose={() => bookClose(bookPath)} /></Show>
    <nav class="row fixture-actions" aria-label="Delivery views">
      <ConfigureLink to={harborDelivery} label="Harbor Delivery" />
      <ConfigureLink to={allDelivery} label="All Delivery" />
      <ConfigureLink to={quayDelivery} label="Quay Delivery" />
      <Show when={p.project !== 'QAY' && !p.empty}><ConfigureLink to={p.base + releaseQuery} label="Release 0.0.7" /></Show>
    </nav>
    <DetailSection title="Pull requests and merge requests">
      <Show when={p.empty}>
        <Empty text="No pull requests or merge requests in this project." />
        <KvRow label="Connector" value={p.project === 'QAY' ? 'GitLab configured in fixture' : 'GitHub configured in fixture'} />
      </Show>
      <For each={items()}>{item =>
        <KvRow icon="git-pull-request" label={(item.project === 'TST' ? 'GitHub' : 'GitLab') + ' #' + item.number}
          value={<ConfigureLink to={p.base + '/' + item.id} label={item.title} />}
          meta={<StateBadge family="delivery" state={item.stage} />} />}
      </For>
    </DetailSection>
  </>;
}

type ProjectFacet = typeof projectFacets[number]['id'];
type BotSection = typeof botSections[number]['id'];

const withCase = (path: string, mode: string) => mode === 'edit' ? path : path + (path.includes('?') ? '&' : '?') + 'case=' + mode;

function ProjectFrame(p: { facet: ProjectFacet; mode: string; scope?: SetupScope; onClose?: () => void; children: JSX.Element }) {
  const archive = () => p.scope === 'ARC';
  const fleet = () => p.scope === 'FLT';
  return <SharedProjectFrame name={fleet() ? 'Fleet' : archive() ? 'ARC' : 'Harbor'} code={p.scope ?? 'TST'}
    color={fleet() || archive() ? undefined : harborColor}
    aside={fleet() ? undefined : archive() ? 'Digital Assets Management' : 'Delivery receipts'} facet={p.facet}
    onClose={p.onClose ?? (() => bookClose(bookPath))} focus="configure-project-tabs"
    path={id => {
      const facet = projectFacets.find(item => item.id === id)!;
      if (fleet()) {
        if (id === 'setup') return fleetSetupPath;
        if (id === 'overview') return '/projects/FLT';
        if (id === 'tasks') return '/projects/FLT/tasks';
        return '/projects/FLT/tasks?facet=' + facet.label;
      }
      return archive() ? facet.path.replace('/TST', '/ARC') : withCase(facet.path, p.mode);
    }}>{p.children}</SharedProjectFrame>;
}

function BotFrame(p: { tab: BotSection; mode: string; children: JSX.Element }) {
  const current = () => botSections.find(item => item.id === p.tab)!;
  return <section aria-label="Harbor coordinator">
    <div data-book-focus="configure-bot-tabs">
      <TabBar cls="detail-tabs" label="Bot sections" tabs={botSections} value={p.tab}
        onChange={id => {
          if (id !== p.tab) bookGo(withCase(botSections.find(item => item.id === id)!.path, p.mode), 'configure-bot-tabs');
        }} />
    </div>
    <DetailHead title="Harbor coordinator" crumb="Harbor"
      closeLabel={p.tab === 'runs' ? 'Close run history and return to Automations' : undefined}
      onClose={() => p.tab === 'runs' ? bookCloseContext(withCase(botAutomations, p.mode), 'configure-run-history') : bookClose(bookPath)}
      lead={<Avatar letter="Harbor coordinator" tone="success" size="lg" />} />
    <div role="tabpanel" aria-label={current().label}>{p.children}</div>
  </section>;
}

export default function Configure(p: { path: string }) {
  const route = createMemo(() => configureRoute(p.path)!);
  const search = () => new URLSearchParams(p.path.split('?')[1]);
  const taskRoute = () => route().body === 'task' || route().body === 'swarm';
  const mode = () => taskRoute() && route().mode === 'edit' && search().get('role') === 'reader' ? 'readonly' : route().mode;
  const taskScope = (target: string) => {
    const grant = taskReadContext(search());
    return grant && target.includes('?') ? target + '&' + grant.slice(1) : target + grant;
  };
  return <div class="detail fixture-scene" data-configure data-fixture-mode={mode()} data-book-arrival tabindex={-1}
    aria-label="Configure fixture">
    <p class="muted">Unsigned fixture · simulated access and operations</p>
    <Switch>
      <Match when={route().body === 'setup' && route()}>{current => {
        const setup = () => current() as Extract<ReturnType<typeof configureRoute>, { body: 'setup' }>;
        const grant = () => setup().scope === 'ARC' && !setup().resources && search().has('grant');
        const close = () => {
          const journey = setup().scope === 'FLT' ? setupJourney(p.path) : undefined;
          if (journey && mode() !== 'denied' && mode() !== 'unavailable') closeSetupJourney(p.path, journey);
          else if (grant()) closeProjectGrant(p.path);
          else if (setup().scope === 'FLT') bookCloseContext('/projects', 'project-catalogue-FLT');
          else bookClose(bookPath);
        };
        return <ProjectFrame facet="setup" mode={mode()} scope={setup().scope} onClose={close}>
          <Show when={grant()} fallback={
            <Show when={p.path} keyed>{path => <ProjectSetupScene path={path} {...setup()} />}</Show>
          }><ProjectGrantDetail path={p.path} /></Show>
        </ProjectFrame>;
      }}</Match>
      <Match when={route().body === 'project-gap' && route()}>{current => {
        const facet = () => (current() as { facet: ProjectFacet }).facet;
        const name = () => projectFacets.find(item => item.id === facet())!.label;
        return <ProjectFrame facet={facet()} mode={mode()}>
          <DetailSection title={name()}>
            <Empty text={name() + ' has no Harbor fixture screen in this book.'} />
            <Show when={facet() === 'tasks'}><ConfigureLink to={taskPath} label="Open the retained Harbor task" /></Show>
            <Show when={facet() === 'results'}><ConfigureLink to={resultPath} label="Open the retained delivery receipt" /></Show>
          </DetailSection>
        </ProjectFrame>;
      }}</Match>
      <Match when={['activity', 'tasks', 'settings', 'automations', 'runs'].includes(route().body)}>
        <BotFrame tab={route().body as BotSection} mode={mode()}>
          <Switch>
            <Match when={route().body === 'settings' || route().body === 'automations'}>
              <BotConfigurationScene mode={mode()} tab={route().body as 'settings' | 'automations'} />
            </Match>
            <Match when={route().body === 'runs'}><DetailSection title="Automation Run History">
              <Empty text="No runs observed for Daily readiness check." />
            </DetailSection></Match>
            <Match when={route().body === 'activity'}><Empty text="Bot Overview has no Harbor fixture screen in this book." /></Match>
            <Match when={route().body === 'tasks'}><Empty text="Bot Tasks has no Harbor fixture screen in this book." /></Match>
          </Switch>
        </BotFrame>
      </Match>
      <Match when={route().body === 'delivery' && route()}>{current => {
        const r = () => current() as Extract<ReturnType<typeof configureRoute>, { base: string }>;
        const list = () => <DeliveryList base={r().base} project={r().project} empty={!!r().project && mode() === 'empty'} />;
        return <Show when={r().project === 'TST'} fallback={list()}>
          <ProjectFrame facet="delivery" mode={mode()}>{list()}</ProjectFrame>
        </Show>;
      }}</Match>
      <Match when={(route().body === 'pr' || route().body === 'release') && route()}>{current => {
        const r = () => current() as Extract<ReturnType<typeof configureRoute>, { base: string }>;
        const id = () => 'id' in r() ? r().id as string : undefined;
        const item = () => deliveryItems.find(item => item.id === id());
        const fallback = () => r().body === 'release' ? r().base : r().base.split('/').slice(0, -1).join('/');
        return <DeliveryScene mode={mode()} project={r().project} id={id()} item={item()}
          publicationSupported={item()?.project === 'TST'} release={r().body === 'release' ? 'v0.0.7' : undefined}
          onClose={() => bookClose(fallback())} />;
      }}</Match>
      <Match when={route().body === 'task' || route().body === 'swarm'}>
        <DetailHead title={prTitle} crumb={<EntityCode kind="task" code={taskCode} id={taskId} />}
          onClose={() => bookClose(taskScope(route().body === 'swarm' ? taskPath : '/projects/TST/tasks'))} />
        <nav class="row fixture-actions" aria-label="Task views">
          <ConfigureLink to={taskScope(taskPath)} label="Details" /><ConfigureLink to={taskScope(swarmPath)} label="Swarm" />
        </nav>
        <Show when={route().body === 'swarm'} fallback={<DetailSection title="Expected outcome">
          <p>Confirm each simulated delivery observation.</p>
          <ConfigureLink to={resultPath} label="Delivery receipt result" />
        </DetailSection>}>
          <Show when={p.path} keyed>{path => <TaskSwarmScene path={path} mode={mode()} board={taskBoard(mode())} />}</Show>
        </Show>
      </Match>
      <Match when={route().body === 'result' && swarmArtifacts.find(item => item.path === p.path.split('?')[0])} keyed>{item => {
        const source = swarmResultSource();
        return <>
          <DetailHead title={item.name} onClose={() => bookClose(swarmTimeline)} />
          <ResultViewer name={item.name} type={item.label} size={item.size}
            source={<ConfigureLink to={source ?? swarmTimeline} label={taskCode}
              onFollow={source ? () => bookClose(swarmTimeline) : undefined} />}
            code={item.code} id={item.id} copies={[]} tabs={['Preview']} tab="Preview" onTab={() => {}}>
            <ArtifactView a={item} src={item.src} read={async () => new Response(new Uint8Array(item.bytes))} />
          </ResultViewer>
        </>;
      }}</Match>
    </Switch>
  </div>;
}
