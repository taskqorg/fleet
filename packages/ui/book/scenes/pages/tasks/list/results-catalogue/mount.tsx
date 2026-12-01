import { Show } from 'solid-js';
import type { EntityCardSource } from '../../../../../../src/index.ts';
import { bookClose, bookCloseSearch, bookGo, bookOpenContext, historyChange, isLiveEntry, readBookPath } from '../routes.ts';
import { ResultsCatalogueBody, resultsProjectFocus, resultsProjectTarget, resultsRoute, type ResultsBodyProps, type RouteSnapshot } from './body.tsx';

function resultsLauncher(): RouteSnapshot | undefined {
  return isLiveEntry() ? history.state?.resultsLaunch : undefined;
}

const restoration = (): RouteSnapshot | undefined =>
  isLiveEntry() ? history.state?.resultsRestore : undefined;

const historyEntry = () => isLiveEntry() ? history.state : { bookInstance: performance.timeOrigin };

export const resultsGo: ResultsBodyProps['go'] = (path, options) => {
  if (options?.replace) {
    if (path === readBookPath()) return;
    history.replaceState({ ...historyEntry(), resultsRestore: undefined }, '', '#' + path);
    historyChange();
    return;
  }
  if (options?.snapshot) history.replaceState({ ...historyEntry(), resultsRestore: options.snapshot }, '');
  bookGo(path, undefined, { resultsLaunch: options?.snapshot });
};

export const openResultsCard: NonNullable<EntityCardSource['open']> = (href, launch) => {
  if (!href.startsWith('#/')) return;
  const route = readBookPath();
  const source = resultsRoute(route);
  const target = href.slice(1);
  const destination = resultsRoute(target);
  if (target === source.path || destination.code && source.owns && (source.availability === 'denied' || source.mismatched ||
    source.scope && destination.row?.project !== source.scope)) return;
  if (launch && resultsProjectTarget(launch.ref, source) === target) {
    const focus = launch.anchor.closest<HTMLElement>('[data-book-focus]')?.dataset.bookFocus;
    if (focus?.startsWith(resultsProjectFocus))
      bookOpenContext(target, focus, ['[data-232-route] .vl']);
    return;
  }
  const row = !source.code ? resultsRoute(target).row?.id : undefined;
  const body = document.querySelector<HTMLElement>('[data-232-route]');
  resultsGo(target + (row ? source.search : ''), {
    snapshot: {
      route, row,
      control: row ? undefined : 'owner-link',
      scroll: row ? body?.querySelector<HTMLElement>('.vl')?.scrollTop : body?.querySelector<HTMLElement>('[data-232-detail]')?.scrollTop,
    },
  });
};

function closeResult(path: string, fallback: string) {
  if (bookCloseSearch()) return;
  if (resultsLauncher()) return bookClose(fallback);
  const row = resultsRoute(path).row;
  history.replaceState({
    bookInstance: performance.timeOrigin,
    resultsRestore: { route: fallback, row: row?.id ?? '' },
  }, '', '#' + fallback);
  historyChange();
}

export default function ResultsMount(p: { path: string }) {
  return <Show when={p.path.split('?')[0]} keyed>{_key =>
    <ResultsCatalogueBody route={p.path} launcher={readBookPath() === p.path ? resultsLauncher() : undefined}
      restoration={readBookPath() === p.path ? restoration() : undefined} go={resultsGo} back={fallback => closeResult(p.path, fallback)} />
  }</Show>;
}
