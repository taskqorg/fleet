import { linkedEntityCard } from './linked-entity-cards.ts';
import { createMemo, createSignal, For, onCleanup, onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  AnswerNote, Avatar, Button, Composer, CopyButton, DecisionBlock, DetailSection, Disclosure,
  Empty, EntityCards, EntityCode, Icon, KvRow, ListDetail, Markdown, PanelSheet, ProjectTile, ResultViewer,
  StateBadge, TabBar, TaskListRow, TextField, TextRow, LinkedImagePreview, QuestionImageViewer, type ComposerPersistence, type EntityCardData, type EntityCardSource, type IconName,
} from '../../../../../src/index.ts';
import {
  fleet, grants, now, openedAt, priorMessages, question, reportedAnswerTime, result, routes as r, task, type Grant,
} from './context-fixture.ts';
import { linkedReview, linkedReviewBody, linkedReviewEvidence, longAttachment, longQuestion } from './long-question.ts';
import image from './viewer-fixture.png';
import thumbnail from './thumbnail.png';

import { AnswerPanel, AnswerRuntime, bindFixtureAnswer } from './answer-panel.tsx';
import { answerCaseFor, answerCases, type AnswerCase, type AnswerSurface, type FixtureAnswers } from './answer-fixture.ts';
import { BookLink } from './book-link.tsx';
import { offeredQuestionResult, offeredQuestionTaskFocus } from './results-catalogue/fixture.ts';
import { ImageComparison } from './result-formats/comparison.tsx';
import { comparisonModes, type ComparisonMode } from './result-formats/compare-fixtures.ts';
import { BookOnly } from './book-tools.tsx';
import { Hal0Overview } from './conversation/hal0-overview.tsx';
import { bookClose, bookOpenContext, bookGo, closeBookOuter, continueBookOuterReturn, contextAddress, contextLocalPath, contextPath, historyChange, isLiveEntry, projectTasks, botTasks, taskReadContext } from './routes.ts';

type Path = string;
type Origin = { source: Path; label: string; instance: string };
type ScrollPosition = { scroll: number; shellScroll: number };
type Snapshot = ScrollPosition & { focus: string | null; tab: string; draft: string; grant: Grant; scenariosOpen: boolean };
type Visit = { path: Path; origin?: Origin; snapshot?: Snapshot };
type StackStep = 'child' | 'conversation-location';
type RouteLink = { path: Path; label: string; icon?: IconName; meta?: string; returnKey?: string; stack?: StackStep };

const address = contextAddress;
const currentFragment = () => contextLocalPath(location.hash.slice(1)) || r.start;
const canonical = (path: Path) => path === r.resultAlias ? r.result : path;
const resultURL = fleet + r.resultAlias;
const questionLocator = (path: Path) => {
  const [owner, search] = path.split('?');
  const code = new URLSearchParams(search).get('question');
  return owner === r.questionTask && (code === question.code || code === linkedReview.code) ? code : undefined;
};
const isConversationCatalogue = (path: Path) => {
  const [base, search] = path.split('?');
  return base === r.conversations && new URLSearchParams(search).get('pilot') !== 'context';
};
const artifact = { id: result.id, name: result.title, mediaType: 'image/png', size: 64200 };
const taskHistory = [
  ['19:16', 'Image result stored', 'R-FLT-8160'],
  ['19:10', 'Quick Start and question layouts reviewed', ''],
  ['19:05', 'Phone layout captured in dark mode', ''],
  ['18:54', 'Compact queue prototype retained', ''],
  ['18:39', 'Conversation draft scenarios added', ''],
  ['18:27', 'Task queued', ''],
];
const projectTabSet = [
  { id: r.project, label: 'Overview' }, { id: r.tasks, label: 'Tasks' },
  { id: r.results, label: 'Results' }, { id: r.setup, label: 'Setup' },
];
const taskTabSet = [
  { id: 'History', label: 'History' }, { id: 'Details', label: 'Details' }, { id: 'Results', label: 'Results' },
];
const botTabSet = [{ id: r.bot, label: 'Activity' }, { id: r.botSettings, label: 'Settings' }];

function ImageReference(p: { name: string; onOpen: (key: string) => void; onPreview: (event: MouseEvent) => void }) {
  return <div class="pilot-result-ref">
    <LinkedImagePreview name={p.name} code={result.code!} title={result.title} src={thumbnail} onOpen={p.onPreview} />
    <div class="pilot-ref-info">
      <span data-return={'result-code-' + p.name}><EntityCode kind="result" code={result.code} id={result.id} state="stored" /></span>
      <span class="pilot-ref-title">{result.title}</span>
      <span data-return={'result-' + p.name}>
        <Button label="Open result" icon="external-link" kind="quiet" onClick={() => p.onOpen('result-' + p.name)} />
      </span>
    </div>
  </div>;
}

export default function Scene(p: {
  answerModel: FixtureAnswers;
  bindOfferReturn: (capture: (() => void) | undefined) => void;
  bindImageCards: (cards: EntityCardSource | undefined) => void;
}) {
  const instance = String(performance.timeOrigin);
  const first = canonical(currentFragment());
  const previous = history.state?.pilot as Visit | undefined;
  const [visit, setVisit] = createSignal<Visit>(previous?.path === first && isLiveEntry() ? previous : { path: first });
  const path = () => visit().path;
  const query = () => new URLSearchParams(path().split('?')[1]);
  const page = () => path().split('?')[0];
  const answerSurface = (): AnswerSurface | undefined => page() === '/home' ? 'compact'
    : page() === r.questionTask ? 'task' : page() === r.thread ? 'transcript' : undefined;
  const answerCase = () => {
    const surface = answerSurface();
    return surface ? answerCaseFor(path(), surface) : undefined;
  };
  const origin = () => visit().origin?.instance === instance ? visit().origin : undefined;
  const returningFromOffer = () => isLiveEntry() && history.state?.bookReturn?.focus === offeredQuestionTaskFocus;
  const offerSnapshot = returningFromOffer() ? visit().snapshot : undefined;
  const [tab, setTab] = createSignal(offerSnapshot?.tab ?? (query().has('question') ? 'Details' : 'History'));
  const [grant, setGrant] = createSignal<Grant>(offerSnapshot?.grant ?? 'eligible');
  const [actualRecipient, setActualRecipient] = createSignal<Path>(r.recipient);
  const [recipientNeedsReview, setRecipientNeedsReview] = createSignal(false);
  const [viewer, setViewer] = createSignal(false);
  const drafts = new Map<string, string>();
  if (offerSnapshot) drafts.set(first, offerSnapshot.draft);
  let scroll: HTMLElement | undefined;
  let opener: HTMLElement | null = null;
  let viewerScroll: ScrollPosition = { scroll: 0, shellScroll: 0 };
  let imageNative = false;
  let imageDialogClosed = false;
  let questionImageReturn: ReturnType<typeof captureQuestionImageReturn> | undefined;
  let imageTransition = false;
  let early: number | undefined;
  const motion = (callback: () => void) => {
    if (early !== undefined) cancelAnimationFrame(early);
    early = requestAnimationFrame(() => { early = requestAnimationFrame(callback); });
  };
  const section = () => path().startsWith('/library') ? 'library' : path().startsWith('/conversations') ? 'conversations'
    : path().startsWith('/projects') || path().startsWith('/results') ? 'projects' : page().split('/')[1];
  const projectTask = () => page() === r.task || page() === r.questionTask;
  const isQuestion = () => page() === r.questionTask && query().has('question');
  const isThread = () => page() === r.thread || page() === r.botConversation || page() === r.recipient || page() === r.earlierRecipient;
  const directMessage = () => page() === r.thread && query().has('message');
  const selectedMessage = () => query().get('message') === '901230001:0';
  const resultPage = () => page() === r.result;
  const visibleConversation = () => page().split('/').at(-1) ?? '';
  const recipient = () => page() === r.thread ? actualRecipient() : page();
  const launchSource = (key: string): Origin => {
    key = key.replace(/^result-code-/, 'result-');
    if (answerCase()?.q.code === question.code && key === 'result-answer-' + answerSurface()) {
      return { source: path(), label: 'Question ' + question.code, instance };
    }
    if (questionLocator(path()) && (key === 'result-question' ||
      key === 'result-long-attachment' && (questionLocator(path()) === linkedReview.code || query().get('fixture') === 'long-attachment'))) {
      return { source: path(), label: 'Question ' + questionLocator(path()), instance };
    }
    if (key === 'result-message') return { source: r.message, label: 'Message in C-FLT-8161', instance };
    if (projectTask()) return { source: r.task, label: 'Task T-FLT-8159', instance };
    if (resultPage()) return { source: r.result, label: 'Result ' + result.code, instance };
    return { source: path(), label: path() === r.botSettings ? 'HAL0 settings' : 'HAL0 in Library', instance };
  };
  const title = () => resultPage() ? result.title
    : answerSurface() === 'compact' ? 'Questions'
    : page() === r.task ? task.title
    : page() === r.questionTask ? 'Review sample navigation between related records'
    : page() === r.botConversation || page() === r.bot ? 'HAL0'
    : page() === r.thread ? 'Research conversation entry points and session state'
    : isThread() ? 'Task reply conversation'
    : page() === r.conversations ? 'Conversations'
    : page() === r.library ? 'Library'
    : page() === r.setup ? 'Setup'
    : page() === r.tasks ? 'Tasks'
    : page() === r.results ? 'Results'
    : 'Fleet';

  const currentDraft = () => drafts.get(path()) ?? '';
  const saveDraft = (text: string) => drafts.set(path(), text);
  const persistence = (): ComposerPersistence => {
    const key = path();
    return {
      key, read: () => drafts.get(key) ?? '',
      write: text => { drafts.set(key, text); },
      clearIfUnchanged: text => { if (drafts.get(key) === text) drafts.delete(key); },
    };
  };
  const focusTarget = (key: string) => {
    const target = document.querySelector<HTMLElement>(`[data-return="${CSS.escape(key)}"]`);
    return target?.matches('a,button,input,textarea,[tabindex]') ? target
      : target?.querySelector<HTMLElement>('button,a,input,textarea,[tabindex]') ?? null;
  };
  const shell = () => scroll?.closest<HTMLElement>('.shell-main');
  const scrollPosition = (): ScrollPosition => ({ scroll: scroll?.scrollTop ?? 0, shellScroll: shell()?.scrollTop ?? 0 });
  const restoreScroll = (position: ScrollPosition) => {
    if (scroll) scroll.scrollTop = position.scroll;
    const outer = shell();
    if (outer) outer.scrollTop = position.shellScroll;
  };
  const settle = (point?: Snapshot) => motion(() => {
    if (!scroll) return;
    if (point) {
      const scenarios = scroll.querySelector<HTMLDetailsElement>('.pilot-scenario details');
      if (scenarios) scenarios.open = point.scenariosOpen;
      restoreScroll(point);
      ((point.focus ? focusTarget(point.focus) : null) ?? focusTarget('heading'))?.focus({ preventScroll: true });
      return;
    }
    const target = focusTarget(answerCase() ? 'answer-question' : isQuestion() && questionLocator(path()) ? 'question-item'
      : directMessage() && selectedMessage() ? 'message-item' : 'heading');
    if (target && answerCase() && answerSurface() === 'transcript') {
      const entryOffset = target.getBoundingClientRect().top - scroll.getBoundingClientRect().top;
      scroll.scrollTop += entryOffset - 16;
    } else if (target && target !== focusTarget('heading')) {
      target.scrollIntoView({ block: 'nearest' });
    } else {
      scroll.scrollTop = 0;
    }
    target?.focus({ preventScroll: true });
  });
  const restore = (visit: Visit) => {
    setVisit(visit);
    setTab(visit.snapshot?.tab ?? (new URLSearchParams(visit.path.split('?')[1]).has('question') ? 'Details' : 'History'));
    setGrant(visit.snapshot?.grant ?? 'eligible');
    if (visit.snapshot) drafts.set(visit.path, visit.snapshot.draft);
    settle(visit.snapshot);
  };
  const snapshot = (key?: string) => ({
    ...scrollPosition(),
    focus: key ?? document.activeElement?.closest<HTMLElement>('[data-return]')?.dataset.return ?? null,
    tab: tab(), draft: currentDraft(), grant: grant(),
    scenariosOpen: scroll?.querySelector<HTMLDetailsElement>('.pilot-scenario details')?.open ?? false,
  });
  const retainVisit = (key?: string, url = '') => {
    history.replaceState({ ...history.state, pilot: { ...visit(), snapshot: snapshot(key) }, bookInstance: performance.timeOrigin }, '', url);
  };
  const go = (to: Path, options?: { key?: string; launch?: boolean; draft?: string; replace?: boolean; stack?: StackStep }) => {
    const next = canonical(contextLocalPath(to));
    if (next === path() && !options?.draft) return;
    const nextVisit: Visit = {
      path: next,
      ...(options?.launch && options.key ? { origin: launchSource(options.key) } : {}),
    };
    if (options?.draft !== undefined) drafts.set(next, options.draft);
    if (options?.replace) {
      history.replaceState({ pilot: nextVisit, bookInstance: performance.timeOrigin }, '', address(next));
    } else {
      retainVisit(options?.key, address(path()));
      if (options?.stack) {
        const inherited = options.stack === 'conversation-location' ? continueBookOuterReturn(isConversationCatalogue) : {};
        bookGo(contextPath(next), undefined, { pilot: nextVisit, ...inherited });
        restore(nextVisit);
        return;
      }
      history.pushState({ pilot: nextVisit, bookInstance: performance.timeOrigin }, '', address(next));
    }
    restore(nextVisit);
    historyChange();
  };
  const leaveForTasks = (key?: string) => {
    retainVisit(key);
    history.pushState({ bookInstance: performance.timeOrigin }, '', '#' + projectTasks);
    historyChange();
  };

  const follow = (to: Path, event: MouseEvent, key?: string, stack?: StackStep) => {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
    event.preventDefault();
    if (to === r.tasks) leaveForTasks(key);
    else go(to, { key, stack });
  };
  const takeReturn = (event: MouseEvent, close: () => void) => {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
    event.preventDefault();
    close();
  };
  const closeResult = () => origin() ? history.back() : go(r.results, { replace: true });
  const closeConversation = () => {
    if (origin()) history.back();
    else if (!closeBookOuter(isConversationCatalogue)) go(r.conversations, { replace: true });
  };
  function captureQuestionImageReturn(target: HTMLElement, pane: HTMLElement, outer: HTMLElement) {
    const size = (node: HTMLElement) => [node.clientWidth, node.clientHeight, node.scrollWidth, node.scrollHeight].join();
    const regions = [outer, pane].map(node => ({ node, top: node.scrollTop, left: node.scrollLeft, size: size(node) }));
    const input = new AbortController();
    let frame = 0;
    let layout: ResizeObserver | undefined;
    const stop = () => {
      cancelAnimationFrame(frame);
      layout?.disconnect();
      input.abort();
    };
    const apply = () => {
      if (!target.isConnected || !pane.contains(target)) { stop(); return; }
      for (const { node, top, left } of regions) node.scrollTo({ top, left, behavior: 'instant' });
      if (document.activeElement !== target) target.focus({ preventScroll: true });
      if (regions.every(entry => entry.size === size(entry.node))) {
        stop();
      } else if (!layout) {
        // Exiting fullscreen can restore the viewport and the pane sizes in different frames.
        // Keep the return point until the owning layout is back or the reader takes over.
        layout = new ResizeObserver(schedule);
        for (const { node } of regions) layout.observe(node);
        for (const event of ['keydown', 'pointerdown', 'wheel']) {
          window.addEventListener(event, stop, { capture: true, passive: true, signal: input.signal });
        }
        document.addEventListener('focusin', e => { if (e.target !== target) stop(); }, { signal: input.signal });
      }
    };
    function schedule() {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(() => { frame = requestAnimationFrame(apply); });
    }
    return { schedule, stop };
  }

  const finishQuestionImageReturn = () => {
    imageNative = false;
    imageTransition = false;
    questionImageReturn?.schedule();
  };
  const dismissImage = () => {
    if (!viewer()) return;
    setViewer(false);
    if (questionImageReturn) return;
    imageNative = false;
    if (document.fullscreenElement) void document.exitFullscreen().catch(() => {});
    motion(() => {
      restoreScroll(viewerScroll);
      opener?.focus({ preventScroll: true });
    });
  };
  const afterImageClose = () => {
    dismissImage();
    if (!questionImageReturn) return;
    imageDialogClosed = true;
    if (imageNative && document.fullscreenElement === document.documentElement) {
      imageTransition = true;
      void document.exitFullscreen().catch(finishQuestionImageReturn);
    } else finishQuestionImageReturn();
  };
  const fullscreen = (event: MouseEvent) => {
    if (imageTransition || viewer()) return;
    opener = event.currentTarget as HTMLElement;
    questionImageReturn?.stop();
    questionImageReturn = undefined;
    imageDialogClosed = false;
    const questionOpener = (opener.dataset.return === 'image-answer-transcript' && page() === r.thread && answerCase()?.q.code === question.code)
      || (opener.dataset.return === 'image-long-attachment' && questionLocator(path()) === linkedReview.code);
    const outer = shell();
    if (questionOpener && scroll && outer) questionImageReturn = captureQuestionImageReturn(opener, scroll, outer);
    else viewerScroll = scrollPosition();
    const show = () => {
      setViewer(true);
      motion(() => document.querySelector<HTMLElement>('.qiv-stage')?.focus({ preventScroll: true }));
      imageTransition = false;
    };
    if (!document.fullscreenEnabled || window.top !== window.self || !document.documentElement.requestFullscreen) {
      show();
      return;
    }
    imageTransition = true;
    void document.documentElement.requestFullscreen().then(() => { imageNative = true; show(); }, show);
  };

  onSettled(() => {
    history.scrollRestoration = 'manual';
    history.replaceState({ ...(isLiveEntry() ? history.state : {}), pilot: visit(), bookInstance: performance.timeOrigin }, '', address(first));
    // The book restores the offer's actual opener and both scroll regions on return.
    if (!returningFromOffer()) restore(visit());
    p.bindOfferReturn(retainVisit);
    p.bindImageCards(cards);
    const pop = () => {
      if (viewer()) dismissImage();
      const next = canonical(currentFragment());
      const prior = history.state?.pilot as Visit | undefined;
      if (next === path() && (prior === visit() || returningFromOffer())) return;
      restore(prior?.path === next ? prior : { path: next });
    };
    const onFullscreen = () => {
      if (!imageNative || document.fullscreenElement) return;
      if (viewer()) dismissImage();
      else if (questionImageReturn && imageDialogClosed) finishQuestionImageReturn();
    };
    window.addEventListener('popstate', pop);
    window.addEventListener('hashchange', pop);
    document.addEventListener('fullscreenchange', onFullscreen);
    return () => {
      p.bindOfferReturn(undefined);
      p.bindImageCards(undefined);
      window.removeEventListener('popstate', pop);
      window.removeEventListener('hashchange', pop);
      document.removeEventListener('fullscreenchange', onFullscreen);
    };
  });
  onCleanup(() => {
    if (early !== undefined) cancelAnimationFrame(early);
    questionImageReturn?.stop();
  });

  const Link = (p: RouteLink & { returnKey?: string; selected?: boolean; row?: boolean }) => (
    <a class={['pilot-link', { 'pilot-row': !!p.row, 'is-selected': !!p.selected }]} href={p.path === r.tasks ? '#' + projectTasks : address(p.path)}
      data-return={p.returnKey} aria-current={p.selected ? 'page' : undefined}
      onClick={e => follow(p.path, e, p.returnKey, p.stack)}>
      <Show when={p.icon} keyed>{icon => <Icon name={icon} />}</Show>
      <span>{p.label}<Show when={p.meta}><small>{p.meta}</small></Show></span>
    </a>
  );
  const Context = (p: { links: RouteLink[] }) => (
    <nav class="pilot-context" aria-label="Owner path">
      <For each={p.links}>{(item, at) => <>{at() > 0 && <Icon name="chevron-right" />}<Link {...item} /></>}</For>
    </nav>
  );
  const Header = (p: { context?: JSX.Element; eyebrow?: JSX.Element; badge?: JSX.Element; mark?: JSX.Element; actions?: JSX.Element }) => (
    <header class="pilot-heading">
      {p.context}
      <div class="pilot-heading-row">
        {p.mark}
        <div class="pilot-title">
          <h2 tabindex="-1" data-return="heading">{title()}</h2>
          <Show when={p.eyebrow}><div class="pilot-heading-facts">{p.eyebrow}</div></Show>
        </div>
        <Show when={p.badge}><div class="pilot-heading-badge">{p.badge}</div></Show>
        <Show when={p.actions}><div class="pilot-heading-actions">{p.actions}</div></Show>
      </div>
    </header>
  );
  const openResult = (key: string) => go(r.result, { key, launch: true });
  const ProjectTabs = () => <TabBar label="Project view" tabs={projectTabSet}
    value={projectTask() ? r.tasks : resultPage() ? r.results : page() === r.start ? r.project : page()}
    onChange={to => to === r.tasks ? leaveForTasks() : go(to)} />;
  const BotTabs = () => <TabBar label="HAL0 views" tabs={botTabSet} value={path()} onChange={to => go(to)} />;
  const ShareResult = () => <span data-return="share-to-bot"><Button label="Draft to HAL0" icon="messages-square"
    onClick={() => go(r.botConversation, { key: 'share-to-bot', launch: true, draft: 'Please review this result.\n' + resultURL })} /></span>;

  const Landing = () => <>
    <Header mark={<ProjectTile code="FLT" size="lg" />} eyebrow={<span class="muted">Contextual navigation pilot · Simulated actions and pixels</span>}
      actions={<Button label="Project setup" icon="settings" kind="quiet" onClick={() => go(r.setup)} />} />
    <ProjectTabs />
    <div class="pilot-body">
      <section class="pilot-overview">
        <DetailSection title="Fleet work">
          <Link path={r.task} label={task.title} meta={task.code + ' · Result owner'} icon="list" row returnKey="overview-task" />
          <Link path={r.question} label="Research acceptance question" meta="Q-FLT-8135 · T-FLT-8137" icon="message-circle-question" row returnKey="overview-question" />
        </DetailSection>
        <DetailSection title="Shared result">
          <Link path={r.message} label="Message in the navigation research conversation" meta="C-FLT-8161 · Simulated image reference" icon="messages-square" row returnKey="overview-message" />
          <Link path={r.resultAlias} label={result.title} meta={result.code + ' · Direct result URL'} icon="file-text" row returnKey="overview-result" />
        </DetailSection>
        <DetailSection title="Settings">
          <Link path={r.setup} label="Fleet setup" icon="settings" row returnKey="overview-setup" />
          <Link path={r.botSettings} label="HAL0 settings" meta="Library" icon="bot" row returnKey="overview-bot" />
        </DetailSection>
      </section>
    </div>
  </>;

  const ProjectList = () => <>
    <Header context={<Context links={[{ path: r.project, label: 'Fleet' }]} />} />
    <ProjectTabs />
    <div class="pilot-body">
      <Show when={page() === r.tasks} fallback={
        <DetailSection title="Latest result">
          <Link path={r.result} label={result.title} meta={result.code + ' · T-FLT-8159'} icon="file-text" row returnKey="result-list" />
        </DetailSection>
      }>
        <DetailSection title="Fleet tasks">
          <ul class="task-row-list">
            <li data-return="task-list"><TaskListRow code={task.code} title={task.title} state="held"
              href={address(r.task)} onOpen={() => go(r.task, { key: 'task-list' })} /></li>
            <li data-return="research-task-list"><TaskListRow code="T-FLT-8137"
              title="Review sample navigation between related records" state="waiting"
              href={address(r.questionTask)} onOpen={() => go(r.questionTask, { key: 'research-task-list' })} /></li>
          </ul>
        </DetailSection>
      </Show>
    </div>
  </>;

  const ProjectSetup = () => <>
    <Header context={<Context links={[{ path: r.project, label: 'Fleet', icon: 'folder-open' }]} />}
      actions={<CopyButton label="Copy setup link" value={fleet + r.setup} iconOnly />} />
    <ProjectTabs />
    <div class="pilot-body">
      <DetailSection title="Project">
        <KvRow icon="folder-open" label="Name" value={<span>Fleet</span>} />
        <KvRow icon="git-merge" label="Repository" value={<span class="mono">taskqorg/fleet</span>} />
      </DetailSection>
      <DetailSection title="Access"><p class="muted">Settings are read only in this preview.</p></DetailSection>
    </div>
  </>;

  const AnswerCasePanel = () => <Show when={answerCase()} keyed>{item =>
    <AnswerPanel item={item} surface={answerSurface()!} model={p.answerModel} now={now} askedAt={openedAt}
      go={(to, key) => go(to, { key })}
      attachment={item.q.code === question.code ? <>
        <p class="pilot-caption">Illustrative image · Simulation</p>
        <ImageReference name={'answer-' + answerSurface()} onOpen={openResult} onPreview={fullscreen} />
      </> : undefined} />
  }</Show>;

  const QuestionPane = () => {
    const [note, setNote] = createSignal(currentDraft());
    const readContext = () => new URLSearchParams(path().split('?')[1]);
    const review = () => questionLocator(path()) === linkedReview.code;
    const code = () => review() ? linkedReview.code : question.code;
    const long = () => review() || questionLocator(path()) && readContext().get('fixture') === 'long-attachment';
    const reader = () => readContext().get('role') === 'reader' || readContext().get('case') === 'readonly';
    const longAcceptance = () => !review() && long();
    const effectiveGrant = () => reader() ? 'noGrant' : grant();
    const chosen = createMemo(() => grants.find(item => item.id === effectiveGrant())!);
    const acceptance = answerCases.find(item => item.id === 'acceptance')!;
    const reference = () => review() ? {
      ...acceptance, id: 'linked-content-review', label: linkedReview.title, recipient: linkedReview.recipient,
      q: { id: linkedReview.code, code: linkedReview.code, kind: 'operator_decision', text: linkedReview.prompt, options: linkedReview.choices },
      facts: { lifecycle: 'open', access: 'recipient', optionOnly: true },
    } satisfies AnswerCase : acceptance;
    const answerItem = (): AnswerCase => {
      const role = effectiveGrant();
      if (role === 'eligible') return reference();
      const lifecycle = role === 'withdrawn' || role === 'answered' ? role : 'open';
      return { ...reference(), facts: { ...reference().facts, lifecycle, access: role === 'agent' ? 'nonrecipient' : 'denied' } };
    };
    const focusQuestion = () => focusTarget('question-item')?.focus({ preventScroll: true });
    const binding = bindFixtureAnswer({ item: answerItem, surface: 'task', model: p.answerModel, focus: focusQuestion });
    const settledEvidence = () => longAcceptance() && binding.receipt();
    let questionPane!: HTMLElement;
    const recordAt = (record: () => void, trigger: HTMLElement) => {
      const doc = trigger.ownerDocument;
      const ownsFocus = doc.activeElement === trigger;
      const readingTop = trigger.getBoundingClientRect().top;
      const position = scrollPosition();
      record();
      if (!ownsFocus) return;

      motion(() => {
        const receipt = questionPane.querySelector<HTMLElement>('[data-ui="decision-block"].answered');
        if (!receipt?.isConnected || !scroll || !scroll.contains(receipt)
          || (doc.activeElement !== doc.body && doc.activeElement !== trigger)) return;
        // Preserve the viewport position of the action that the receipt replaces.
        restoreScroll(position);
        const pane = scroll.getBoundingClientRect();
        const frame = shell()?.getBoundingClientRect() ?? pane;
        const target = receipt.getBoundingClientRect();
        const top = Math.max(0, pane.top, frame.top);
        const bottom = Math.min(window.innerHeight, pane.bottom, frame.bottom);
        const desired = Math.max(top, Math.min(readingTop, bottom - target.height));
        scroll.scrollTop += target.top - desired;
        receipt.focus({ preventScroll: true });
      });
    };
    const answerProps = () => {
      const bound = binding.decisions();
      if (review()) return bound;
      const onAnswer = (label: string) => {
        if (label === 'Accept result') binding.submit('accepted');
        if (label === 'Request rework') binding.submit('rejected');
      };
      const decisionLabel = (value: string) => value === 'accepted' ? 'Accept result' : 'Request rework';
      return {
        ...bound, onAnswer, answering: bound.answering ? decisionLabel(bound.answering) : undefined,
        options: bound.options.map(choice => ({ ...choice, label: decisionLabel(choice.label) })),
      };
    };
    const LongEvidence = () => <>
      <section data-fixture="long-question" aria-label="Question text"><Markdown text={review() ? linkedReviewBody : longQuestion} /></section>
      <DetailSection title="Evidence attachment">
        <div data-fixture="long-attachment"><Markdown text={review() ? linkedReviewEvidence : longAttachment} /></div>
        <ImageReference name="long-attachment" onOpen={openResult} onPreview={fullscreen} />
      </DetailSection>
    </>;
    return <section ref={questionPane} class="pilot-question" aria-label={code()}>
      <div class="pilot-item-head" tabindex="-1" data-return="question-item" aria-label={code()}>
        <EntityCode code={code()} state={review() && reader() ? undefined
          : grant() === 'withdrawn' ? 'withdrawn' : grant() === 'answered' || binding.receipt() ? 'answered' : 'open'} />
        <span class="muted">{review() ? (reader() ? 'Read only · Simulation' : 'Review decision') : 'Result acceptance · Fleet'}</span>
        <CopyButton label={review() ? 'Copy question link' : 'Copy proposed question permalink'}
          value={review() ? location.origin + location.pathname + address(path()) : fleet + r.question} iconOnly />
      </div>
      <Show when={!review()}><p class="pilot-caption" data-acceptance-offer>
        <strong>Offered result · Markdown</strong>{' '}
        <span data-book-focus={offeredQuestionTaskFocus}><EntityCode code={offeredQuestionResult.code} kind="result" /></span>
      </p></Show>
      <Show when={settledEvidence()}><LongEvidence /></Show>
      <DecisionBlock question={review() ? linkedReview.prompt : long() ? 'Review the long acceptance question · Simulation' : question.title} askedBy="Fleet" addressedTo={review() ? linkedReview.recipient : 'a person with the task action grant'}
        context={long() && !settledEvidence() ? <LongEvidence /> : undefined} since={openedAt} now={now} {...answerProps()} />
      <Show when={long() && !longAcceptance() && binding.receipt()}><LongEvidence /></Show>
      <AnswerNote answers={p.answerModel.answers} id={binding.id()} />
      <AnswerRuntime binding={binding} model={p.answerModel} recipient={reference().recipient} focus={focusQuestion}
        recordAt={longAcceptance() ? recordAt : undefined} />
      <div class="pilot-question-facts">
        <KvRow label="Who can answer" icon="shield" value={<span data-eligibility={effectiveGrant()}>{review() && effectiveGrant() === 'eligible' ? 'A Fleet task reviewer can record this decision.' : chosen().reason}</span>} />
        <KvRow label="Decision goes to" icon="inbox" value={<span>{review() ? 'Fleet records this review on T-FLT-8137.' : 'Fleet records the decision on the offered T-FLT-8137 execution.'}</span>} />
        <Show when={grant() === 'answered'}>
          <KvRow label="Recorded answer" icon="check" value={<span>Accepted · Example project operator · {reportedAnswerTime} · Simulation</span>} />
        </Show>
      </div>
      <Show when={!long()}>
        <p class="pilot-caption">Linked image · Simulation</p>
        <ImageReference name="question" onOpen={openResult} onPreview={fullscreen} />
      </Show>
      <Show when={!binding.receipt() && grant() !== 'answered' && grant() !== 'withdrawn'}>
        <div class="pilot-note" data-return="question-draft">
          <TextField label="Draft note" value={note()} onChange={value => { setNote(value); saveDraft(value); }} multiline />
        </div>
      </Show>
      <BookOnly><div class="pilot-scenario"><Disclosure summary="Simulate answer access">
        <div class="pilot-scenario-options"><For each={grants}>{item =>
          <span data-return={'grant-' + item.id}><Button label={item.label} kind="quiet" pressed={grant() === item.id}
            onClick={() => setGrant(item.id)} /></span>
        }</For></div>
        <p class="muted">Agent replies follow the asking session and its grants. Task decisions follow the action grant and named addressee. A recorded answer preserves its author and time.</p>
      </Disclosure></div></BookOnly>
    </section>;
  };

  const LinkedReviewLink = () => <Link path={linkedReview.path + taskReadContext(query()).replace(/^\?/, '&')}
    label={linkedReview.title} meta={linkedReview.code + ' · Review decision'}
    icon="message-circle-question" row returnKey="linked-review" stack="child" />;

  const TaskView = () => {
    const research = page() === r.questionTask;
    return <>
      <Header context={<Context links={[{ path: r.project, label: 'Fleet', icon: 'folder-open' }, { path: r.tasks, label: 'Tasks' }]} />}
        eyebrow={<EntityCode code={research ? 'T-FLT-8137' : task.code} form="code" />}
        badge={<StateBadge family="task" state={research ? 'waiting' : 'held'} />}
        actions={<Button label={isLiveEntry() && history.state?.bookFrom ? 'Close task' : 'Close task to Project Tasks'} icon="x" iconOnly onClick={() => {
          if (isLiveEntry() && history.state?.bookFrom) bookClose(projectTasks);
          else {
            history.replaceState(null, '', '#' + projectTasks + taskReadContext(new URLSearchParams(path().split('?')[1])));
            historyChange();
            requestAnimationFrame(() => document.querySelector<HTMLElement>('.draft-list [aria-label="Search tasks"]')?.focus());
          }
        }} />}
      />
      <div class="pilot-tab-wrap"><TabBar label="Task detail tabs" tabs={taskTabSet} value={tab()} onChange={setTab} /></div>
      <div class="pilot-body">
        <Show when={research} fallback={
          <>
            <Show when={tab() !== 'Details'}>
              <DetailSection title="Retained image" >
                <ImageReference name="task" onOpen={openResult} onPreview={fullscreen} />
              </DetailSection>
            </Show>
            <Show when={tab() !== 'Results'}>
              <DetailSection title={tab() === 'Details' ? 'Task brief' : 'Activity'}>
                <Show when={tab() === 'Details'} fallback={
                  <ol class="pilot-history"><For each={taskHistory}>{([time, label, code]) =>
                    <li><span><strong>{label}</strong><Show when={code}><EntityCode code={code} form="code" /></Show></span><time>{time}</time></li>
                  }</For></ol>
                }>
                  <p>Review the compact question queue and its phone layout. The quick conversation entry stays in this task.</p>
                  <ImageReference name="task-details" onOpen={openResult} onPreview={fullscreen} />
                </Show>
              </DetailSection>
            </Show>
            <div class="pilot-note" data-return="task-draft">
              <TextField label="Draft note" value={currentDraft()} onChange={saveDraft} multiline />
            </div>
          </>
        }>
          <Show when={tab() === 'Details'} fallback={
            <DetailSection title="Waiting for you">
              <Link path={r.question} label="Open the exact acceptance question" meta={question.code} icon="message-circle-question" row returnKey="question-launch" />
              <LinkedReviewLink />
              <Link path={r.thread} label="Open research conversation" meta="C-FLT-8161" icon="messages-square" row returnKey="research-session" />
            </DetailSection>
          }>
            <Show when={!answerCase()} fallback={<AnswerCasePanel />}>
              <Show when={query().has('question') && !questionLocator(path())} fallback={<>
                <Show when={!questionLocator(path())}>
                  <LinkedReviewLink />
                </Show>
                <QuestionPane />
              </>}>
                <Empty text="Question unavailable. It may have moved or be outside your access." />
              </Show>
            </Show>
          </Show>
        </Show>
      </div>
    </>;
  };

  const ThreadView = () => {
    const bot = page() === r.botConversation;
    const research = page() === r.thread;
    const [draftStatus, setDraftStatus] = createSignal('');
    let compose: HTMLDivElement | undefined;
    const targetCode = () => recipient().split('/').at(-1)!;
    const simulatedTargetChange = () => {
      setActualRecipient(actualRecipient() === r.recipient ? r.earlierRecipient : r.recipient);
      setRecipientNeedsReview(true);
      setDraftStatus('');
      motion(() => compose?.querySelector<HTMLButtonElement>('[data-return="confirm-recipient"] button')?.focus({ preventScroll: true }));
    };
    const confirmRecipient = () => {
      setRecipientNeedsReview(false);
      motion(() => compose?.querySelector<HTMLTextAreaElement>('[data-ui="composer"] textarea')?.focus({ preventScroll: true }));
    };
    return <>
      <Header mark={<Avatar letter={bot ? 'HAL0' : 'Fleet'} tone="success" size="lg" />}
        eyebrow={<><EntityCode kind="conversation" code={visibleConversation()} form="code" />
          <Link path={r.project} label="Fleet" icon="folder-open" /></>}
        actions={<>
          <CopyButton label="Copy conversation link" value={fleet + page()} iconOnly />
          <Button label={origin() ? 'Return to ' + origin()!.label : 'Close conversation'} icon={origin() ? 'arrow-left' : 'x'} iconOnly onClick={closeConversation} />
        </>} />
      <div class="pilot-body pilot-thread" data-hal0-body={bot || undefined}>
        <Show when={origin()}>
          <p class="pilot-source"><span>Opened from</span><a class="pilot-link" href={address(origin()!.source)}
            onClick={e => takeReturn(e, closeConversation)}>{origin()!.label}</a></p>
        </Show>
        <Show when={bot} fallback={
          <>
            <Show when={research} fallback={
              <TextRow quiet who="agent" markdown="This conversation is the resolved task recipient in the walkthrough." />
            }>
              <div class="pilot-transcript">
                <For each={priorMessages}>{item => <TextRow quiet who={item.who} markdown={item.text} />}</For>
                <Show when={!directMessage() || selectedMessage()} fallback={<Empty text="Message unavailable in this conversation." />}>
                  <article class={['pilot-message', { 'is-selected': selectedMessage() }]} tabindex="-1"
                    data-return="message-item" aria-label={selectedMessage() ? 'Selected message by Fleet' : 'Message by Fleet'}>
                    <div class="pilot-item-head">
                      <strong>Fleet</strong><time>19:02</time>
                      <span class="grow" />
                      <Show when={!selectedMessage()}>
                        <Link path={r.message} label="Go to message" icon="link" returnKey="exact-message" stack="conversation-location" />
                      </Show>
                      <CopyButton label="Copy proposed message permalink" value={fleet + r.message} iconOnly />
                    </div>
                    <TextRow quiet who="agent" markdown="The project return lost the original focus and pane position. This example attaches the same retained image seen in task details." />
                    <p class="pilot-caption">Image reference · Simulation</p>
                    <ImageReference name="message" onOpen={openResult} onPreview={fullscreen} />
                  </article>
                </Show>
                <TextRow quiet who="operator" markdown="Keep the result link available when I return to this message." />
                <AnswerCasePanel />
              </div>
            </Show>
          </>
        }>
          <Hal0Overview go={(to, key) => bookOpenContext(to, key ?? '')}
            result={{ code: result.code!, title: result.title, open: () => openResult('bot-result') }} />
        </Show>
      </div>
      <div class="pilot-compose" data-return="composer" ref={el => { compose = el; }}>
        <div class="pilot-compose-to">
          <span class="muted">Reply or ask</span>
          <strong>{bot ? 'HAL0' : 'Task session'}</strong>
          <EntityCode kind="conversation" code={targetCode()} />
          <Show when={recipient() !== page()}>
            <Link path={recipient()} label="Open recipient" icon="external-link" returnKey="recipient" />
          </Show>
          <Show when={research}><BookOnly>
            <Button label="Simulate recipient update" icon="repeat" kind="quiet" onClick={simulatedTargetChange} />
          </BookOnly></Show>
        </div>
        <Show when={recipientNeedsReview()}>
          <div class="pilot-inline-notice" role="status">
            <span>The task recipient changed. Your draft is still here.</span>
            <span data-return="confirm-recipient"><Button label="Use current recipient" kind="quiet" onClick={confirmRecipient} /></span>
          </div>
        </Show>
        <Composer draftPersistence={persistence()}
          placeholder={bot ? 'Draft a message to HAL0' : 'Draft a reply or question'}
          disabledReason={recipientNeedsReview() ? 'Confirm the current recipient before sending' : undefined}
          onSend={text => {
            saveDraft(text);
            setDraftStatus('Simulation only. Your draft stays in the composer.');
            return Promise.reject(new Error('No live message was sent.'));
          }}
        />
        <Show when={draftStatus()}><p class="pilot-compose-note" role="status">{draftStatus()}</p></Show>
      </div>
    </>;
  };

  const ResultView = () => {
    const requested = query().get('compare') as ComparisonMode;
    const direct = comparisonModes.includes(requested);
    const [comparison, setComparison] = createSignal<ComparisonMode | null>(direct ? requested : null);
    let compareOffset = 0;
    const openComparison = () => {
      compareOffset = scroll?.scrollTop ?? 0;
      setComparison('choose');
    };
    const closeComparison = () => {
      if (direct) {
        const params = query();
        params.delete('compare');
        go(r.result + (params.size ? '?' + params.toString() : ''), { replace: true });
      } else setComparison(null);
      motion(() => {
        if (scroll) scroll.scrollTop = compareOffset;
        document.querySelector<HTMLElement>('.pilot-result-body [aria-label="Compare"]')?.focus({ preventScroll: true });
      });
    };
    return <>
      <Header mark={<div class="pilot-entity-mark"><Icon name="file-text" /></div>}
        eyebrow={<><EntityCode code={result.code} form="code" state="stored" /><span class="muted">PNG · 66 KB</span></>}
        actions={<>
          <CopyButton label="Copy result URL" value={resultURL} iconOnly />
          <Button label={origin() ? 'Close and return to ' + origin()!.label : 'Close result to Results'} icon="x" iconOnly onClick={closeResult} />
        </>} />
      <div class="pilot-result-context">
        <div class="pilot-source">
          <span>Owner</span>
          <Context links={[{ path: r.project, label: 'Fleet', icon: 'folder-open' }, { path: r.task, label: task.code, returnKey: 'result-owner-task', stack: 'child' }]} />
        </div>
        <Show when={origin()}>
          <div class="pilot-source"><span>Opened from</span>
            <a class="pilot-link" href={address(origin()!.source)} onClick={e => takeReturn(e, closeResult)}>{origin()!.label}</a>
          </div>
        </Show>
      </div>
      <div class="pilot-body pilot-result-body">
        <div class="pilot-image-actions">
          <span class="pilot-caption">Synthetic image</span>
          <span class="grow" />
          <ShareResult />
        </div>
        <ResultViewer name={result.title} code={result.code} id={artifact.id}
          type="PNG" size={artifact.size} href={image} download={artifact.name} source={<EntityCode code={task.code} kind="task" />}
          copies={[{ where: 'Fixture store', state: 'stored' }]} tabs={[]} tab="" onTab={() => {}}
          onCompare={openComparison}>
          <Show when={comparison()} keyed fallback={<LinkedImagePreview name="result" large code={result.code!} title={result.title} src={image} onOpen={fullscreen} />}>
            {initial => <ImageComparison initial={initial} owner={task.code} launcher={origin()?.label} close={closeComparison} />}
          </Show>
        </ResultViewer>
      </div>
    </>;
  };

  const BotView = () => <>
    <Header context={<Context links={[{ path: r.library, label: 'Bots', icon: 'bot' }]} />}
      mark={<Avatar letter="HAL0" tone="success" size="lg" />}
      actions={<span data-return="library-talk">
        <Button label="Talk to HAL0" icon="messages-square" onClick={() => go(r.botConversation, { key: 'library-talk', launch: true })} />
      </span>} />
    <BotTabs />
    <div class="pilot-body">
      <BookLink to={botTasks} label="Open HAL0 Bot Tasks" icon="list" focus="context-to-bot-tasks" />
      <Show when={path() === r.botSettings} fallback={
        <DetailSection title="Activity">
          <p class="muted">HAL0 has a direct conversation in Fleet.</p>
          <Link path={r.botConversation} label="Open canonical conversation" meta="C-FLT-8145" icon="messages-square" row returnKey="canonical-bot" />
        </DetailSection>
      }>
        <DetailSection title="Bot settings">
          <KvRow icon="bot" label="Name" value={<span>HAL0</span>} />
          <KvRow icon="folder-open" label="Project" value={<Link path={r.project} label="Fleet" />} />
        </DetailSection>
        <DetailSection title="Conversation">
          <Link path={r.botConversation} label="Open canonical conversation" meta="C-FLT-8145" icon="messages-square" row returnKey="canonical-bot" />
        </DetailSection>
      </Show>
    </div>
  </>;

  const Catalogue = () => {
    const rows = (): RouteLink[] => section() === 'projects' ? [
      { path: r.project, label: 'Fleet', icon: 'folder-open', meta: 'Project' },
      { path: r.task, label: 'Questions queue prototype', icon: 'list', meta: task.code },
      { path: r.question, label: 'Research acceptance', icon: 'message-circle-question', meta: question.code },
      { path: r.results, label: 'Fleet results', icon: 'file-text' },
    ] : section() === 'conversations' ? [
      { path: r.thread, label: 'Navigation research', icon: 'messages-square', meta: 'C-FLT-8161' },
      { path: r.botConversation, label: 'HAL0', icon: 'bot', meta: 'C-FLT-8145' },
    ] : [
      { path: r.bot, label: 'HAL0', icon: 'bot', meta: 'B-FLT-8149' },
    ];
    return <div class="pilot-catalogue">
      <div class="pilot-catalogue-head">{section() === 'projects' ? 'Fleet' : section() === 'conversations' ? 'Conversations' : 'Bots'}</div>
      <For each={rows()}>{item => <Link {...item} row selected={
        page() === item.path || isQuestion() && item.path === r.question || resultPage() && item.path === r.results
      } returnKey={`row-${item.path}`} />}</For>
    </div>;
  };

  const Index = () => <>
    <Header />
    <div class="pilot-body">
      <Show when={page() === r.conversations || page() === r.library} fallback={
        <Empty text="This Fleet area is outside the pilot." action={
          <a class="btn" href={fleet + page()}>Open deployed {title()}</a>
        } />
      }>
        <Catalogue />
      </Show>
    </div>
  </>;

  const Body = (screen: { route: string }) => {
    if (!screen.route.startsWith('/')) return <Empty text="This preview address is unavailable." />;
    if (answerSurface() === 'compact' && answerCase()) return <><Header /><div class="pilot-body"><AnswerCasePanel /></div></>;
    if (resultPage()) return <ResultView />;
    if (projectTask()) return <TaskView />;
    if (isThread()) return <ThreadView />;
    if (page() === r.bot) return <BotView />;
    if (page() === r.setup) return <ProjectSetup />;
    if (page() === r.tasks || page() === r.results) return <ProjectList />;
    if ([r.start, r.project, r.projects].includes(page() as typeof r.start)) return <Landing />;
    return <Index />;
  };

  const known = new Map<string, EntityCardData>([
    [result.code!, { ...result, preview: { resultId: result.id, view: 'image' } }],
    [task.code, { id: 'pilot-task', kind: 'task', code: task.code, title: task.title, state: 'held', projectId: 'fleet', path: r.task, facts: [] } as EntityCardData],
    [linkedReview.code, { id: linkedReview.code, kind: 'question', code: linkedReview.code, title: linkedReview.title, state: 'open', projectId: 'fleet', path: linkedReview.path, facts: [{ label: 'Task', type: 'code', value: 'T-FLT-8137' }] } as EntityCardData],
    [question.code, { id: 'pilot-question', kind: 'question', code: question.code, title: question.title, state: 'open', projectId: 'fleet', path: r.question, facts: [] } as EntityCardData],
    ['R-FLT-8136', { id: 'R-FLT-8136', kind: 'result', code: 'R-FLT-8136', title: 'T-FLT-8137 Navigation Research', state: 'stored', projectId: 'fleet', facts: [] } as EntityCardData],
    ['T-FLT-8137', { id: 'pilot-research', kind: 'task', code: 'T-FLT-8137', title: 'Review sample navigation between related records', state: 'waiting', projectId: 'fleet', path: r.questionTask, facts: [] } as EntityCardData],
    ...[
      ['C-FLT-8161', 'Navigation research', r.thread], ['C-FLT-8162', 'Current task reply recipient', r.recipient],
      ['C-FLT-8163', 'Earlier task reply recipient', r.earlierRecipient], ['C-FLT-8145', 'HAL0', r.botConversation],
    ].map(([code, title, path]) => [code, { id: code, kind: 'conversation', code, title, path, projectId: 'fleet', facts: [] } as EntityCardData] as const),
  ]);

  const contextLinks = [
    { path: r.task, label: 'Task' }, { path: r.message, label: 'Message' }, { path: r.question, label: 'Question' },
    { path: r.resultAlias, label: 'Direct result' },
  ];

  const cards: EntityCardSource = {
    useCard: ref => {
      const linked = linkedEntityCard(ref, contextPath(path()));
      if (linked) return linked;
      const data = known.get(ref.code ?? ref.id ?? '');
      return { data: data ? { ...data, path: data.path ? address(data.path) : undefined } : null, error: data ? null : 'This reference is outside the preview.' };
    },
    src: () => thumbnail,
    open: (to, launch) => {
      const key = launch?.anchor.closest<HTMLElement>('[data-return^="result-code-"]')?.dataset.return;
      if (key && to === address(r.result)) openResult(key);
      else go(to.replace(/^#/, ''));
    },
  };

  return <EntityCards value={cards}>
    <div class="pilot-root" data-contextual-pilot>
        <div class="pilot-shell">
          <ListDetail list={answerSurface() === 'compact' ? undefined : <Catalogue />} detail={
            <article class="pilot-work" data-ui="detail" aria-label={title()}>
              <div class="pilot-scroll" ref={el => { scroll = el; }} data-pilot-scroll>
                <Show when={path()} keyed>{key => <Body route={key} />}</Show>
              </div>
              <BookOnly><nav class="pilot-shortcuts" aria-label="Pilot entry paths">
                <For each={contextLinks}>{item => <Link {...item} returnKey={'short-' + item.label} />}</For>
              </nav></BookOnly>
            </article>
          } />
        </div>
      <PanelSheet open={viewer()} label="Fullscreen result image" onClose={afterImageClose}>
        <Show when={viewer()}>
          <QuestionImageViewer src={image} title="Sample Fleet question and conversation artwork" showControlsOnOpen
            onClose={dismissImage} />
        </Show>
      </PanelSheet>
    </div>
  </EntityCards>;
}
