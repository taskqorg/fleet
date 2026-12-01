import { Match, Show, Switch, createEffect, createMemo, createSignal, onCleanup } from 'solid-js';
import {
  Button, DetailHead, DetailSection, Disclosure, Empty, ErrorBanner, ListDetail, Skeleton, Stale,
} from '../../../../../../src/index.ts';
import { NOW } from '../../../../../clock.ts';
import { Panel, useHashLocation } from '../../../../../scene-parts.tsx';
import type { SceneProps } from '../../../../../scene-shell.tsx';
import { confirmed, fixturePaths, fixtureRead, parent, unknownRoute } from './fixture.ts';

// One synthetic scope per document. Returning to its old URL cannot reopen it.
const [scopeLost, setScopeLost] = createSignal(false);

export function ShellStates(p: { path: string; go: (path: string) => void }) {
  const state = createMemo(() => fixtureRead(p.path));
  const lost = () => scopeLost() || state() === 'revoked';
  const [retry, setRetry] = createSignal<'loading' | 'ready'>();
  const [showOutcome, setShowOutcome] = createSignal(false);
  let retryTimer: ReturnType<typeof setTimeout> | undefined;
  let parentLink: HTMLAnchorElement | undefined;
  let parentHeading: HTMLHeadingElement | undefined;
  let taskDetail: HTMLElement | undefined;
  let homeButtonBox: HTMLDivElement | undefined;

  const reading = () => retry() ?? state();
  const mayPaint = () => !lost() && (reading() === 'ready' || reading() === 'stale');
  const taskOpen = () => p.path.startsWith('/projects/FLT/tasks/T-FLT-8227?');
  const clearRead = () => {
    clearTimeout(retryTimer);
    setRetry(undefined);
    setShowOutcome(false);
  };
  createEffect(() => p.path, path => {
    clearRead();
    if (fixtureRead(path) === 'revoked') setScopeLost(true);
  });
  createEffect(() => lost(), revoked => {
    if (revoked && taskOpen()) queueMicrotask(() => taskDetail?.focus({ preventScroll: true }));
  });
  createEffect(() => p.path, (path, previous) => {
    if (path === parent && previous) queueMicrotask(() => (lost() ? parentHeading : parentLink)?.focus());
    if (path === unknownRoute) queueMicrotask(() => homeButtonBox?.querySelector('button')?.focus());
  });
  onCleanup(() => clearTimeout(retryTimer));

  function retryLocally() {
    if (lost()) return;
    setRetry('loading');
    queueMicrotask(() => taskDetail?.focus({ preventScroll: true }));
    retryTimer = setTimeout(() => { if (!lost()) setRetry('ready'); }, 600);
  }
  function revokeLocally() {
    clearRead();
    setScopeLost(true);
    p.go(fixturePaths.revoked);
  }
  function close() {
    p.go(parent);
  }

  return (
    <Switch>
      <Match when={p.path === unknownRoute}>
        <div ref={el => { homeButtonBox = el; }}>
          <Empty text="This page does not exist." action={<Button label="Home" icon="house" onClick={() => p.go('/home')} />} />
        </div>
      </Match>
      <Match when={p.path === '/home'}>
        <Empty text="Shell state preview. Project Tasks is available in this preview."
          action={<Button label="Project Tasks" onClick={close} />} />
      </Match>
      <Match when={p.path === parent || taskOpen()}>
        <ListDetail
          list={<Panel>
            <h2 tabindex={-1} ref={el => { parentHeading = el; }}>Project Tasks</h2>
            <Show when={!lost()} fallback={<p class="muted">No other tasks in this fixture.</p>}>
              <a ref={el => { parentLink = el; }} class="row-link" href={'#' + fixturePaths.ready}
                onClick={e => { e.preventDefault(); p.go(fixturePaths.ready); }}>Open sample task</a>
            </Show>
            <Disclosure summary="Preview states">
              <div class="stack">
                <a href={'#' + unknownRoute} onClick={e => { e.preventDefault(); p.go(unknownRoute); }}>Unknown route</a>
                <Show when={!lost()}>
                  <a href={'#' + fixturePaths.loading} onClick={e => { e.preventDefault(); p.go(fixturePaths.loading); }}>Initial loading</a>
                  <a href={'#' + fixturePaths.unavailable} onClick={e => { e.preventDefault(); p.go(fixturePaths.unavailable); }}>Read unavailable</a>
                  <a href={'#' + fixturePaths.stale} onClick={e => { e.preventDefault(); p.go(fixturePaths.stale); }}>Stale read</a>
                  <a href={'#' + fixturePaths.revoked} onClick={e => { e.preventDefault(); p.go(fixturePaths.revoked); }}>Access revoked</a>
                </Show>
              </div>
            </Disclosure>
          </Panel>}
          idle={<Empty text="Open the sample task to review its last confirmed read." />}
          detailKey={taskOpen() ? p.path : undefined}
          detail={taskOpen() ? <article class="detail" data-ui="detail" tabindex={-1} aria-label={lost() ? 'Access revoked' : 'Task detail'}
            ref={el => { taskDetail = el; }}>
            <DetailHead crumb="Project Tasks" title={lost() ? 'Access revoked' : mayPaint() ? confirmed.title : 'Task detail'}
              onClose={close}
              actions={mayPaint() ? <Button label="View outcome" onClick={() => setShowOutcome(true)} /> : undefined} />
            <Switch>
              <Match when={lost()}>
                <Empty text="You no longer have access to this task."
                  action={<Button label="Project Tasks" onClick={close} />} />
              </Match>
              <Match when={reading() === 'loading'}>
                <p role="status" class="muted">Reading task…</p>
                <Skeleton rows={3} />
              </Match>
              <Match when={reading() === 'unavailable'}>
                <ErrorBanner text="Task details are unavailable. Try again." onRetry={retryLocally} />
              </Match>
              <Match when={mayPaint()}>
                <Show when={reading() === 'stale'}>
                  <p role="status" class="muted">Showing last confirmed details. Current details are unavailable.</p>
                  <Stale at={NOW - confirmed.ageMs} now={NOW} onRefresh={retryLocally} />
                </Show>
                <DetailSection title="Last confirmed outcome"><p>{confirmed.outcome}</p></DetailSection>
                <Show when={showOutcome()}><DetailSection title="Outcome"><p>Sample result retained.</p></DetailSection></Show>
                <DetailSection title="Preview controls"><Button label="Simulate access loss" kind="quiet" onClick={revokeLocally} /></DetailSection>
              </Match>
            </Switch>
          </article> : undefined}
        />
      </Match>
    </Switch>
  );
}

export default function Scene(props: SceneProps) {
  const [, go] = useHashLocation();
  return <ShellStates path={props.path === "/projects/FLT/tasks" ? parent : props.path} go={go} />;
}
