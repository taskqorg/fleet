import { bookOpenContext, isLiveEntry, readBookPath } from '../routes.ts';
import { taskPath } from './paths.ts';

export type SwarmTab = 'overview' | 'board' | 'roster' | 'timeline';
export type BoardKindFilter = 'all' | 'brief' | 'progress' | 'blocker' | 'done' | 'screenshot';
export type SwarmView = { tab: SwarmTab; thread: string | null; kind: BoardKindFilter; search: string };
const scrollRegions = ['[data-configure]', '[data-ui="swarm-panel"] [role="tabpanel"]'];

export function swarmView(path: string): SwarmView {
  const saved = history.state?.configureSwarm;
  if (isLiveEntry() && saved?.path === path) return saved.view;
  return {
    tab: new URLSearchParams(path.split('?')[1]).get('view') === 'timeline' ? 'timeline' : 'overview',
    thread: null, kind: 'all', search: '',
  };
}

export function saveSwarmView(path: string, view: SwarmView) {
  if (readBookPath() !== path) return;
  const state = isLiveEntry() ? history.state : {};
  history.replaceState({
    ...state,
    bookInstance: performance.timeOrigin,
    configureSwarm: { path, view },
  }, '');
}

export function openSwarmResult(path: string, focus: string) {
  bookOpenContext(path, focus, scrollRegions, { configureSwarmSource: readBookPath() });
}

export function swarmResultSource() {
  const source = history.state?.configureSwarmSource;
  if (!isLiveEntry() || typeof source !== 'string' || source !== history.state?.bookFrom) return null;
  const [path, query] = source.split('?');
  return path === taskPath && new URLSearchParams(query).get('tab') === 'swarm' ? source : null;
}
