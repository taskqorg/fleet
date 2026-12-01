import { answerCases, answerRoute, fixtureAnswers } from './answer-fixture.ts';
import { steeringEntries } from './steering/paths.ts';
import SharedButtonScene, { ButtonSceneLink } from './shared-button/scene.tsx';
import { buttonBookFocus } from './shared-button/paths.ts';
import { BotEntry } from './bot-entry/scene.tsx';
import { botEntryCases } from './bot-entry/paths.ts';
import { BotRuns, botRunsCards } from './bot-runs/scene.tsx';
import { botRunsEntries } from './bot-runs/paths.ts';
import { labEvidenceCards } from './lab/recorded-evidence.ts';
import { ExecutionOwner, labRunCards } from './execution/scene.tsx';
import { ShellStates } from './shell-states/scene.tsx';
import { parent as shellStateParent, unknownRoute as shellUnknown } from './shell-states/fixture.ts';
import { ProjectFacetsModule, projectCards } from './project/module.tsx';
import { projectEntries } from './project/paths.ts';
import { SystemPreview, systemCards } from './system/scene.tsx';
import { systemCatalogue, systemEntries } from './system/fixture.ts';
import { problemDiscussion } from './system/problem-fixture.ts';
import { LabPreview } from './lab/scene.tsx';
import { labEntries } from './lab/paths.ts';
import { LibraryChanges, ChangesLink } from './library-changes/scene.tsx';
import { changesEntries } from './library-changes/paths.ts';
import { LibraryPreview } from './library/scene.tsx';
import { libraryEntries } from './library/paths.ts';
import { coverage, coverageKinds } from './library/coverage.tsx';
import { createEffect, createMemo, createSignal, For, Match, onSettled, Show, Switch, useContext } from 'solid-js';
import { AppShell, Button, DetailHead, DetailSection, Empty, EntityCards, ShellActions, workspaces, type EntityCardSource, type EntityRef, type NavItem } from '../../../../../src/index.ts';
import Contextual from './context.tsx';
import { BookToolsTarget } from './book-tools.tsx';
import { linkedEntityCard, openLinkedEntityCard } from './linked-entity-cards.ts';
import { result as contextualImage } from './context-fixture.ts';
import ConversationPreview, { ConversationAccess, conversationCards, conversationEntries } from './conversation/scene.tsx';
import Quick, { openGlobalTalk } from './quick.tsx';
import Questions, { QuestionLink } from './questions/scene.tsx';
import { questionReview } from './questions/paths.ts';
import TaskLists from './task-list.tsx';
import ResultFormats from './result-formats/scene.tsx';
import ResultsMount, { openResultsCard } from './results-catalogue/mount.tsx';
import { resultCards } from './results-catalogue/body.tsx';
import { canonicalResultsPath } from './results-catalogue/fixture.ts';
import Balancing, { cardSource as balancingCards } from './balancing/scene.tsx';
import Configure, { configureCards } from './configure/scene.tsx';
import { configureEntries } from './configure/paths.ts';
import OperatorJourney, { operatorCards } from './operator/scene.tsx';
import { hostGraphEntries, operatorEntries, operatorWall, operatorRouteIsLive } from './operator/paths.ts';
import { BookLink } from './book-link.tsx';
import { shellSearchProviders } from './shell-search.ts';
import { accountComparison, hostComparison } from './balancing/fixture.ts';
import { checkpoint, contextualEntries, entries, gallery, ledger, resultFormatsTask } from './fixture.ts';
import { balancing, bookClose, bookGo, bookPath, bookView, catalogue, readBookPath, restoreBookReturn, isLiveEntry, historyChange } from './routes.ts';

const balancingDraft = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-000000000219/preview#/system/balancing';

const nav = workspaces.filter(item => item.nav).flatMap<NavItem>(item => item.id === 'conversations'
  ? [item, { id: 'questions', label: 'Questions', icon: 'message-circle-question' }] : [item]);
const viewerEntry = '/live?fixture=viewer-grant';
const viewerFocus = 'live-viewer-preview';

const sectionPaths: Record<string, string> = {
  projects: '/projects', system: systemCatalogue,
};

function Entry(p: { openTools: () => void }) {
  return <article class="detail connected-book" tabindex={-1} data-book-arrival aria-label="Fleet design book" data-connected-entry>
    <DetailHead title="Fleet design book" />
    <p class="muted">Public design reference · synthetic data</p>
    <Button label="Open book tools" icon="settings" kind="quiet" onClick={p.openTools} />
    <BookLink to={answerRoute('compact', answerCases[0]!)} label="Question answer policy" icon="message-circle-question" />
    <DetailSection title="Start and find work">
      <p>Choose Fleet in Quick Start, open Project Tasks, then open the prototype task and its retained image.</p>
      <div class="connected-links"><For each={entries}>{item => <BookLink {...item} />}</For></div>
    </DetailSection>
    <DetailSection title="Questions and New conversation">
      <div class="connected-links"><For each={questionReview}>{entry =>
        <QuestionLink {...entry} focus={'questions-entry-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Task rows and result formats">
      <div class="connected-links">
        <BookLink to={shellStateParent} label="Shell state samples" icon="list" focus="shell-state-samples" />
        <BookLink to="/task-row-comparison" label="Compare Task Rows" icon="list" focus="row-comparison" />
        <BookLink to="/projects/results" label="Results catalogue" icon="file-text" focus="results-catalogue" />
        <BookLink to="/projects/FLT/results" label="Fleet project results" icon="file-text" focus="results-fleet" />
        <BookLink to="/results/formats" label="Result formats and states" icon="file-text" focus="result-formats" />
      </div>
    </DetailSection>
    <DetailSection title="Contextual entry points">
      <div class="connected-links"><For each={contextualEntries}>{item => <BookLink {...item} />}</For></div>
    </DetailSection>
    <DetailSection title="Bot entry and configuration">
      <div class="connected-links"><For each={botEntryCases}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'book-bot-entry-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Bot Runs">
      <div class="connected-links"><For each={botRunsEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'book-bot-runs-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Conversations">
      <div class="connected-links"><For each={conversationEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'conversation-entry-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Operator journey">
      <div class="connected-links"><For each={operatorEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'operator-entry-' + entry.path} />}
      </For>
        <BookLink to={viewerEntry} label="Live · synthetic viewer" icon="activity" focus={viewerFocus} />
      </div>
    </DetailSection>
    <DetailSection title="Live host charts">
      <div class="connected-links"><For each={hostGraphEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'book-host-graph-' + entry.path} contextual />}
      </For></div>
    </DetailSection>
    <DetailSection title="Projects">
      <div class="connected-links"><For each={projectEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'project-entry-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Library">
      <div class="connected-links"><For each={libraryEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'library-entry-' + entry.path} />}
      </For><For each={coverageKinds}>{kind =>
        <BookLink to={coverage[kind].route} label={kind === 'model-class' ? 'Model class · planned' : coverage[kind].title} focus={'library-entry-' + coverage[kind].route} />}
      </For></div>
      <div class="connected-links"><For each={changesEntries}>{entry =>
        <ChangesLink path={entry.path} label={entry.label} focus={'library-changes-case-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Lab">
      <div class="connected-links"><For each={labEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'lab-entry-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Configure, Delivery and Task Swarm">
      <For each={configureEntries}>{entry => <div class="connected-links">
        <BookLink to={entry.path} label={entry.label} focus={'configure-' + entry.path} />
        <For each={entry.states}>{item =>
          <BookLink to={item.path} label={entry.label + ' · ' + item.label} focus={'configure-' + item.path} />}
        </For>
      </div>}</For>
    </DetailSection>
    <DetailSection title="System">
      <div class="connected-links"><For each={systemEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'system-entry-' + entry.path} />}
      </For></div>
    </DetailSection>
    <DetailSection title="Goal and Steering">
      <div class="connected-links"><For each={steeringEntries}>{entry =>
        <BookLink to={entry.path} label={entry.label} focus={'steering-book-' + entry.path} contextual />}
      </For></div>
    </DetailSection>
    <DetailSection title="Shared Button">
      <div class="connected-links">
        <ButtonSceneLink state="states" label="Button state gallery" focus={buttonBookFocus} />
        <ButtonSceneLink state="question" label="Question button example" focus="book-shared-button-question" />
        <ButtonSceneLink state="composer" label="Composer button example" focus="book-shared-button-composer" />
      </div>
    </DetailSection>
    <DetailSection title="Drafts and coverage">
      <div class="connected-links">
        <BookLink to={gallery} label="Button gallery · separate unsigned prototype" icon="external-link" external />
        <BookLink to={ledger} label="Live coverage ledger" icon="external-link" external />
        <BookLink to={checkpoint} label="Coverage checkpoint" icon="external-link" external />
        <BookLink to={balancingDraft} label="Earlier Balancing draft" icon="external-link" external />
        <BookLink to="https://fleet.example.invalid/results/00000000-0000-4000-8000-00000000021a" label="Balancing source evidence" icon="external-link" external />
        <BookLink to={balancing} label="System Balancing" icon="settings" focus="book-balancing" />
        <BookLink to={hostComparison} label="Host comparison" focus="book-balancing-hosts" />
        <BookLink to={accountComparison} label="Account comparison" focus="book-balancing-accounts" />
        <BookLink to={resultFormatsTask} label="Result formats evidence · T-FLT-8179" icon="external-link" external />
      </div>
    </DetailSection>
  </article>;
}

export default function ConnectedBook() {
  // The preview actor outlives every workspace route and same-document history entry.
  let activeViewer = readBookPath() === viewerEntry;
  const [viewer, setViewer] = createSignal(activeViewer);
  const [privateGeneration, setPrivateGeneration] = createSignal(0);
  const guardedPath = (route: string) => activeViewer && (route === viewerEntry || !operatorRouteIsLive(route)) ? '/live' : route;
  const leaveViewer = () => {
    activeViewer = false;
    setViewer(false);
    setPrivateGeneration(value => value + 1);
    history.replaceState({
      bookInstance: performance.timeOrigin, bookReturn: { focus: viewerFocus, top: 0 },
    }, '', '#' + bookPath);
    historyChange();
  };
  const [path, setPath] = createSignal(canonicalResultsPath(guardedPath(readBookPath())));
  const answerModel = fixtureAnswers();
  const [showTools, setShowTools] = createSignal(false);
  const [toolsTarget, setToolsTarget] = createSignal<HTMLElement>();
  let retainOfferReturn: (() => void) | undefined;
  let imageCards: EntityCardSource | undefined;
  const view = createMemo(() => bookView(path()));
  const bookCards = useContext(EntityCards);
  const catalogueCards = resultCards(openResultsCard, bookCards ?? undefined);
  const labCards = labRunCards(labEvidenceCards(bookCards ?? undefined));
  const activeCards = () => view() === 'bot-runs' ? botRunsCards : view() === 'results' ? catalogueCards : view() === 'balancing' ? balancingCards : view() === 'system' ? systemCards : view() === 'project' ? projectCards : view() === 'lab' ? labCards : view() === 'configure' ? configureCards : view() === 'operator' ? operatorCards : view() === 'conversation' ? conversationCards : bookCards;
  // The shared entity-card layer lives in the shell, outside the contextual scene's provider.
  const imageSource = (ref: EntityRef) => view() === 'context' && ref.kind === 'result'
    && (ref.id === contextualImage.id || ref.code === contextualImage.code) ? imageCards : undefined;
  const cards: EntityCardSource = {
    useCard: ref => linkedEntityCard(ref, path()) ?? imageSource(ref)?.useCard(ref) ?? activeCards()?.useCard(ref) ?? { data: null, error: 'Details are not available here' },
    open: (to, launch) => {
      if (openLinkedEntityCard(to, launch, path(), retainOfferReturn)) return;
      const source = (launch && imageSource(launch.ref)) ?? activeCards();
      source?.open?.(to, launch);
    },
    live: ref => activeCards()?.live?.(ref) ?? { read: () => undefined, release: () => {} },
    src: id => imageSource({ kind: 'result', id })?.src?.(id) ?? activeCards()?.src?.(id) ?? '',
  };
  const section = () => (['book', 'shared-button'].includes(view()) || path() === shellUnknown) ? '' : view() === 'execution' ? 'lab' : view() === 'bot-runs' ? 'library' : path() === '/system/balancing-live' ? 'live' : /^\/(conversations|questions|library|projects|home|live|history|lab|system)(?:[/?]|$)/.exec(path())?.[1] ?? 'projects';
  onSettled(() => {
    history.scrollRestoration = 'manual';
    const sync = () => {
      const current = readBookPath();
      if (current === viewerEntry && !activeViewer) {
        activeViewer = true;
        setViewer(true);
        setPrivateGeneration(value => value + 1);
      }
      const allowed = guardedPath(current);
      const next = canonicalResultsPath(allowed);
      if (current !== next) history.replaceState(current === allowed ? history.state : null, '', '#' + next);
      setPath(next);
    };
    sync();
    window.addEventListener('popstate', sync);
    window.addEventListener('hashchange', sync);
    return () => {
      window.removeEventListener('popstate', sync);
      window.removeEventListener('hashchange', sync);
    };
  });
  createEffect(path, restoreBookReturn);

  return <BookToolsTarget value={() => showTools() ? toolsTarget() : undefined}>
    <EntityCards value={cards}><AppShell nav={viewer() ? nav.filter(item => item.id === 'live') : nav}
    privateReady={!viewer()} privateGeneration={privateGeneration()} current={section()} wall={view() === 'operator' && operatorWall(path())} title={view() === 'book' ? 'Design book' : view() === 'results' ? 'Results' : view() === 'questions' && path().startsWith('/questions') ? 'Questions' : undefined} waiting={0}
    search={viewer() ? [] : shellSearchProviders} onGo={id => bookGo(sectionPaths[id] ?? '/' + id)}
    user={viewer() ? undefined : { name: 'Fleet operator', onLogout: () => bookGo(bookPath) }}>
    <ShellActions>
      <Show when={!viewer() && view() !== 'quick'}>
        <span data-book-focus="global-new-conversation">
          <Button label="Talk to / New" icon="messages-square" iconOnly kind="primary"
            onClick={() => openGlobalTalk(path())} />
        </span>
      </Show>
      <Show when={view() === 'context' && path() && isLiveEntry() && history.state?.operatorLaunch}>
        <Button label="Close and return to launcher" icon="x" onClick={() => bookClose(bookPath)} />
      </Show>
    </ShellActions>
    <Switch>
      <Match when={view() === 'book'}><Entry openTools={() => setShowTools(true)} /></Match>
      <Match when={view() === 'shell-state'}><ShellStates path={path()} go={bookGo} /></Match>
      <Match when={view() === 'shared-button'}><SharedButtonScene path={path()} /></Match>
      <Match when={view() === 'quick'}><Show when={path()} keyed>{value => <Quick path={value} />}</Show></Match>
      <Match when={view() === 'questions'}><Questions path={path()} /></Match>
      <Match when={view() === 'bot-entry'}><Show when={path()} keyed>{value => <BotEntry path={value} />}</Show></Match>
      <Match when={view() === 'bot-runs'}><Show when={path()} keyed>{value => <BotRuns path={value} />}</Show></Match>
      <Match when={view() === 'tasks'}><TaskLists path={path()} /></Match>
      <Match when={view() === 'results'}><ResultsMount path={path()} /></Match>
      <Match when={view() === 'formats'}><ResultFormats path={path()} /></Match>
      <Match when={view() === 'conversation'}><ConversationPreview path={path()} /></Match>
      <Match when={view() === 'context'}><Contextual answerModel={answerModel} bindOfferReturn={capture => { retainOfferReturn = capture; }}
        bindImageCards={source => { imageCards = source; }} /></Match>
      <Match when={view() === 'system'}><SystemPreview path={path()} /></Match>
      <Match when={view() === 'balancing'}><Balancing path={path()} /></Match>
      <Match when={view() === 'operator'}><Show when={path()} keyed>{value => <OperatorJourney path={value} viewer={viewer()} onLeaveViewer={leaveViewer} />}</Show></Match>
      <Match when={view() === 'lab'}><LabPreview path={path()} /></Match>
      <Match when={view() === 'execution'}><ExecutionOwner path={path()} /></Match>
      <Match when={view() === 'project'}><ProjectFacetsModule path={path()} /></Match>
      <Match when={view() === 'library-changes'}><Show when={path()} keyed>{value => <LibraryChanges path={value} />}</Show></Match>
      <Match when={view() === 'library'}><LibraryPreview path={path()} /></Match>
      <Match when={view() === 'configure'}><Show when={path()} keyed>{value => <Configure path={value} />}</Show></Match>
      <Match when={view() === 'unavailable'}>
        <Empty text="This route has no state in the connected preview." action={<BookLink to={bookPath} label="Design book" icon="panels-top-left" />} />
        <Show when={section() === 'home'}>
          <BookLink to="https://fleet.example.invalid/home" label="Open Home in Fleet" external />
        </Show>
      </Match>
    </Switch>
  </AppShell>
    <Show when={showTools() && !viewer()}>
      <aside class="connected-book-tools" aria-label="Design book tools" data-book-tools>
        <DetailSection title="Design book tools">
          <div class="connected-links">
            <BookLink to={bookPath} label="Design book" icon="panels-top-left" />
            <Button label="Close book tools" icon="x" iconOnly kind="quiet" onClick={() => {
              setShowTools(false);
              setToolsTarget(undefined);
            }} />
          </div>
          <div ref={el => setToolsTarget(el)} />
          <Show when={view() === 'conversation' && path().split('?')[0] !== '/conversations/' + problemDiscussion.code}>
            <ConversationAccess />
          </Show>
        </DetailSection>
      </aside>
    </Show>
  </EntityCards></BookToolsTarget>;
}
