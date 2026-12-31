// Fleet operator app entry (docs/designs/fleet-operator-app.md): shell, routes, identity check, feed start, service worker.
// errors.ts first: error tracking starts before the other modules run.
import { captureRender, configureErrors } from './errors.ts';
import { createEffect, createMemo, createSignal, Errored, For, lazy, Loading, Match, onSettled, Show, Switch } from 'solid-js';
import { render, type JSX } from '@solidjs/web';
import { createAgent, registerTools } from '@ui-sdk/core/agent';
import { AppShell, EntityCards, Empty, Button, ErrorBanner, ListDetail, WorkRoute, workspaces, matchSearch, FocusControl, FocusPresets, refreshDrafts, setProjectIdentities, factKinds, type FactKind, type SpotlightProvider, type SpotlightItem, type IconName, type Family, type Workspace, Icon, MenuEditor, ShellActions } from '../../packages/ui/src/index.ts';
import { useLocation, useSearch, syncLocation, routeFrames, RouteFrameContext, type RouteFrame } from './router.ts';
import { botConversationOrigin, botConversationRoute } from './bot-conversation-route.ts';
import { projectCodesPending, projectSegment, setProjectCodes, targetUrl, toInternal } from './routes.ts';
import type { InfraSection } from './views/hosts.tsx';
import { keepScroll, notifyServerUIHash, probeSiteRelease, setBeforeReload, startVersionChecks, versionInfo, tabVersion } from './version.ts';
import { access, accessGeneration, accessSignal, ensureAccessGeneration, invalidateAccess, registerAccessValidator, AccessChanged } from './access.ts';
import { op, accessControlOp, signedOut, OpError, type Ops } from './api.ts';
import { parseView, formatView, VIEWS, type ViewName } from '../../packages/view-url/view-url.ts';
import { prefs, prefsRead, loadPrefs, setWidth, setPanel, panelsOf, setFocus, setIgnored, saveFocusPreset, removeFocusPreset, noteView, sectionPath, saveOnLeave, scopeIds, primePrefs, orderVisibleMenu, resetMenu } from './prefs.ts';
import { useOp, touchedBy, setIdentity, startStore, QUESTIONS_COLD_DEADLINE_MS, initialQuestionsRemaining, enterQuestions, resetQuestionsReadDeadline } from './store.ts';
import { useNavCounts } from './nav-counts.ts';
import { catalogue, screenID, usePersonalMenu, workspaceAt } from './personal-menu.tsx';
import { restorePane } from './route-return.ts';
import { entityCards } from './entity-cards.ts';
import { startFeed, stopFeed, subscribe, setResyncHandler, setUIHashHandler, rebaseFeed, syncFeed, offerBootCursor } from './feed.ts';
import { adopt, flushPersist, forget, mirrored } from './persist.ts';
import { clearAll } from './offline.ts';
import type { LibrarySection } from './views/agents.tsx';

declare global {
  const __FLEET_SHELL_CACHE__: boolean;
  const __FLEET_UPDATE_QUERY__: string;
  interface Window {
    __fleetAgent?: ReturnType<typeof createAgent>;
  }
}

const ProducingRun = lazy(() => import('./views/results.tsx'), { export: 'ProducingRun' });
const Projects = lazy(() => import('./views/projects.tsx'), { export: 'Projects' });
const Conversations = lazy(() => import('./views/conversations.tsx'), { export: 'Conversations' });
const BotConversation = lazy(() => import('./views/session.tsx'), { export: 'BotConversation' });
const StandaloneConversation = lazy(() => import('./views/standalone-conversation.tsx'), { export: 'StandaloneConversation' });
const StartConversation = lazy(() => import('./views/standalone-conversation.tsx'), { export: 'StartConversation' });
const Questions = lazy(() => import('./views/questions.tsx'), { export: 'Questions' });
const Infrastructure = lazy(() => import('./views/hosts.tsx'), { export: 'Hosts' });
// Sign-in and Update each bypass the shell cache for one navigation.
if (typeof location !== 'undefined') {
  const url = new URL(location.href);
  if (url.searchParams.has('signin') || url.searchParams.has(__FLEET_UPDATE_QUERY__)) {
    const query = url.search.slice(1).split('&').filter(part => {
      // Give the parser its own delimiter so a literal leading '?' in the key survives.
      const key = new URLSearchParams('?' + part).keys().next().value;
      return key !== 'signin' && key !== __FLEET_UPDATE_QUERY__;
    }).join('&');
    url.search = query ? '?' + query : '';
    history.replaceState(history.state, '', url);
    syncLocation();
  }
}

const LabMethod = lazy(() => import('./views/lab-method.tsx'), { export: 'LabMethod' });
const Lab = lazy(() => import('./views/lab.tsx'), { export: 'Lab' });
const Library = lazy(() => import('./views/agents.tsx'), { export: 'Library' });
const Live = lazy(() => import('./views/live.tsx'), { export: 'Live' });
const Time = lazy(() => import('./views/time.tsx'), { export: 'Time' });
const Atlas = lazy(() => import('./views/atlas/atlas.tsx'), { export: 'Atlas' });
const History = lazy(() => import('./views/history.tsx'), { export: 'History' });
const Schedule = lazy(() => import('./views/schedule.tsx'), { export: 'Schedule' });

// Not reported: an operation's own failure (OpError) is in the coordinator's spans, and an access change aborts reads on
// purpose. The release is the version this tab runs.
// The route name of the address bar, never its ids or codes: a known screen, with "/:id" when an item of it is open.
const routeName = () => {
  const [, screen, item] = toInternal(location.pathname).split('/');
  const known = !screen ? 'live' : screen === 'access' || workspaces.some(w => w.id === screen) ? screen : 'other';
  return item && known !== 'other' ? known + '/:id' : known;
};
configureErrors({ ignore: e => e instanceof OpError || e instanceof AccessChanged, release: () => tabVersion.value, route: routeName });

const CHUNK_RELOAD_KEY = 'fleet-chunk-reload';
const isChunkLoadError = (err: unknown) => {
  const msg = err instanceof Error ? `${err.name}: ${err.message}` : String(err ?? '');
  return /Failed to fetch dynamically imported module|Importing a module script failed|error loading dynamically imported module|ChunkLoadError/i.test(msg);
};
function canAutoRecoverChunk(): boolean {
  try {
    const prev = Number(sessionStorage.getItem(CHUNK_RELOAD_KEY) ?? '0');
    return !Number.isFinite(prev) || Date.now() - prev > 60_000;
  } catch { return false; }
}

/** A render crash shows a recoverable error in the work area instead of a blank page; lazy chunk 404s auto-reload once. */
function RenderBoundary(props: { at: string; children: JSX.Element }) {
  let resetErr: (() => void) | undefined;
  createEffect(() => props.at, () => { resetErr?.(); resetErr = undefined; }, { defer: true });
  return (
    <Errored fallback={(err, reset) => {
      const e = err();
      resetErr = reset;
      if (isChunkLoadError(e) && canAutoRecoverChunk()) {
        void probeSiteRelease().then(async ok => {
          if (!ok) { captureRender(e); return; }
          try { sessionStorage.setItem(CHUNK_RELOAD_KEY, String(Date.now())); } catch { /* ignore */ }
          await flushPersist();
          keepScroll();
          location.reload();
        });
        return <Empty text="Loading updated app…" />;
      }
      captureRender(e);
      return <Empty text="This page failed to render." action={<Button label="Reload" icon="rotate-ccw" onClick={() => location.reload()} />} />;
    }}>
      {props.children}
    </Errored>
  );
}

// Lab is the architect's.
function LabWorkspace(props: { id?: string }) {
  const me = useOp('me', {});
  return <Switch fallback={<Empty text="Loading access…" />}>
    <Match when={canOpenWorkspace(ws('lab'), me.data)}><Lab id={props.id} /></Match>
    <Match when={me.data || me.error}><Empty text="Lab access is required." /></Match>
  </Switch>;
}

/** Wall mode (pages/live.md): `/live?wall` hides the navigation and the shell header for a TV, and nothing opens. */
const isWall = (q: string) => new URLSearchParams(q).has('wall');
/** A viewer (people access, Wall viewer) reads only: it sees Live and nothing else. */
const viewerOnly = (roles: readonly string[] | undefined) => !!roles && roles.length > 0 && roles.every(r => r === 'viewer');

// The screens rendered by their own view. Projects (with its facets Tasks, Results and Delivery), Library and System
// render every screen of their section in one view (PrivateRoutes), so moving inside a section keeps its tree (OR-47).
// A list screen takes an optional focus segment, so focusing a row never unmounts the list.
const SCREENS = [
  { id: 'live', focus: false, view: () => <Live wall={isWall(useSearch()())} /> },
  { id: 'history', focus: false, view: () => <History /> },
  { id: 'atlas', focus: false, view: () => <Atlas /> },
  { id: 'schedule', focus: false, view: () => <Schedule /> },
  { id: 'conversations', focus: false, view: () => <Conversations /> },
  { id: 'questions', focus: true, view: (p: { id?: string }) => <Questions id={p.id} /> },
  { id: 'lab', focus: true, view: (p: { id?: string }) => <LabWorkspace id={p.id} /> },
] as const satisfies readonly { id: string; focus: boolean; view: (p: { id?: string }) => JSX.Element }[];
// The rail's nine sections (OR-46); each screen highlights the section that owns it (OR-57).
const sectionOf = (screen: string): string => workspaces.find(w => w.id === screen)?.section ?? '';
// The counter each section shows (nav-rail.md, Counters): Projects its Tasks facet, System its Hosts.
const COUNTER: Record<string, string> = { conversations: 'conversations', questions: 'questions', projects: 'tasks', system: 'hosts', delivery: 'delivery', results: 'results', tasks: 'tasks', hosts: 'hosts' };
// The fact glyph of each counter on its default view (OR-73); a
// counter the person set to another view keeps its plain number (its glyph would say the wrong thing).
const COUNTER_GLYPH: Record<string, { label: string; kind: FactKind }> = {
  conversations: { label: 'Running', kind: 'working' },
  questions: { label: 'Open', kind: 'questions' },
  projects: { label: 'Running', kind: 'inFlight' },
  system: { label: 'Offline', kind: 'failed' },
  delivery: { label: 'In flight', kind: 'inFlight' },
};
const counterGlyph = (section: string, label: string) => { const g = COUNTER_GLYPH[section]; return g && g.label.toLowerCase() === label.toLowerCase() ? factKinds[g.kind].icon : undefined; };
// Each kind the server finds: its group label, icon, the registry state family of its hits, where a hit opens (a question
// opens its task) and the list section that takes the same query (the "All N" row).
type Hit = Ops['search']['reply']['hits'][number];
const ws = (id: string) => workspaces.find(x => x.id === id)!;
function canOpenWorkspace(w: Workspace, me: Ops['me']['reply'] | null | undefined) {
  if (w.id === 'live') return true;
  if (!me?.roles.length || viewerOnly(me.roles)) return false;
  if (w.audience === 'architect') return me.roles.includes('architect');
  if (w.audience === 'people') return !!(me.owner || me.managesPeople || me.readsGroups);
  return true;
}
const itemPath = (id: string, x: string) => `/${id}/` + encodeURIComponent(x);
const KINDS: Record<Hit['kind'], { label: string; icon: IconName; family?: Family; list?: ViewName; path: (h: Hit) => string }> = {
  task: { label: ws('tasks').label, icon: ws('tasks').icon, family: 'task', list: 'tasks', path: h => itemPath('tasks', h.id) },
  question: { label: 'Questions', icon: 'circle-question-mark', family: 'question', path: h => itemPath('questions', h.code ?? h.id) },
  conversation: { label: ws('conversations').label, icon: ws('conversations').icon, family: 'session', list: 'conversations', path: h => itemPath('conversations', h.id) },
  result: { label: ws('results').label, icon: ws('results').icon, family: 'artifact', list: 'results', path: h => itemPath('results', h.id) },
  project: { label: ws('projects').label, icon: ws('projects').icon, path: h => itemPath('projects', h.id) },
  host: { label: 'Hosts', icon: ws('hosts').icon, path: h => itemPath('hosts', h.id) },
  agent: { label: 'Agents', icon: 'bot', path: h => itemPath('agents', h.id) },
  pipeline: { label: ws('pipelines').label, icon: ws('pipelines').icon, path: h => itemPath('pipelines', h.id) },
};

// The project focus (OR-34): '-' is work outside projects; an empty focus holds everything. The server marks hits outside it.
const toggleFocus = (id: string) => { const f = prefs.peek().focus; setFocus(f.includes(id) ? f.filter(x => x !== id) : [...f, id]); };

// Spotlight (OR-32): one provider per kind the server's `search` operation finds (agents call the same tool). The kinds of
// one query and focus share one request, sent 150 ms after the last key and reused while pending (up to 10 s) and for 2 s
// after; a failed one is not reused. The server puts each kind's hits in the focus first and counts what its list shows.
type Reply = Ops['search']['reply'];
let last: { key: string; at: number; reply: Promise<Reply> } | null = null;
const found = (kind: Hit['kind'], go: ReturnType<typeof useLocation>[1]): SpotlightProvider => {
  const w = KINDS[kind];
  return { id: kind, label: w.label, find: async (query, signal) => {
    // The focus without ignored projects, as lists apply it; the server leaves ignored projects out itself.
    const { ignored } = prefs.peek(), focus = scopeIds().projectIds ?? [], key = JSON.stringify([query, focus, ignored]);
    const fresh = () => last?.key === key && Date.now() - last.at < 2000;
    if (!fresh()) {
      await new Promise(r => setTimeout(r, 150));
      if (signal.aborted) return [];
      if (!fresh()) { const reply = op('search', { query, ...(focus.length ? { projectIds: focus } : {}) }); const l = last = { key, at: Date.now() + 8000, reply }; reply.then(() => { l.at = Date.now(); }, () => { if (last === l) last = null; }); }
    }
    const r = await last!.reply, hits = r.hits.filter(h => h.kind === kind);
    const items: SpotlightItem[] = hits.map(h => {
      const pinned = kind === 'project' && focus.includes(h.id), outside = !!h.outside, at = h.at ? Date.parse(h.at) : NaN;
      // The project is not repeated on every row when a one-project focus already names it (OR-17).
      return { key: kind + ':' + h.id, icon: w.icon, label: h.title, code: h.code ?? undefined, sub: kind === 'project' || focus.length === 1 && focus[0] === (h.projectId ?? '-') ? undefined : h.projectId ?? undefined,
        state: w.family && h.state ? { family: w.family, state: h.state } : undefined, at: Number.isFinite(at) ? at : undefined, outside, snippet: h.snippet ?? undefined,
        // An ignored project (found by naming it) cannot join the focus until it is restored, so it offers no focus action.
        action: kind === 'project' && !ignored.includes(h.id) ? { label: pinned ? 'Remove from focus' : 'Add to focus', icon: 'focus' as const, pressed: pinned, run: () => toggleFocus(h.id) } : undefined,
        run: opener => go(w.path(h), { retainSource: kind === 'task' || kind === 'result', opener }) };
    });
    // "All N in <Section>": the list holds more than the focused rows shown; it opens with the same query (OR-36).
    const total = r.counts[kind] ?? 0, shown = items.filter(i => !i.outside).length;
    if (w.list && total > shown) items.push({ key: 'all:' + kind, icon: w.icon, label: `All ${total.toLocaleString('en')} in ${w.label}`, more: true, run: () => go(formatView({ view: w.list!, q: query })) });
    return items;
  } };
};

function App() {
  const [loc, go] = useLocation();
  const query = useSearch();
  const current = createMemo(() => workspaceAt(loc())?.id ?? (loc().split('/')[1] || 'live'));
  createEffect(() => current() === 'questions', enterQuestions);
  const shellTitle = createMemo(() => current() === catalogue.id ? catalogue.label : workspaces.find(w => w.id === sectionOf(current()))?.label ?? '');
  const [bootPerson, setBootPerson] = createSignal<{ generation: number; me: Ops['me']['reply'] }>();
  const currentPerson = () => {
    const boot = bootPerson();
    const gate = access.value;
    return gate.state === 'open' && boot?.generation === gate.generation ? boot.me : undefined;
  };
  const showPage = (w: Workspace) => canOpenWorkspace(w, currentPerson());
  const entitySearch = (Object.keys(KINDS) as Hit['kind'][]).map(k => found(k, go));
  const viewer = createMemo(() => viewerOnly(currentPerson()?.roles));
  const wall = createMemo(() => current() === 'live' && isWall(query()));
  // A viewer sees only Live: any other address opens it.
  createEffect(() => [viewer(), current()] as const, ([v, cur]) => { if (v && cur !== 'live') go('/live', { replace: true }); });
  // Pinned sections and the other preferences are person settings (prefs.ts), so they follow the person to every device.
  // Preferences load only after authorized baseline activation.
  // Focus and online check the person quietly (below); preferences changed elsewhere arrive as setting-change events.
  const [user, setUser] = createSignal<string | null>(null);
  // A person Access signed in whom Fleet does not know (boot): their email, for the notice.
  const [stranger, setStranger] = createSignal<string | null>(null);
  const [questionsAccessFailed, setQuestionsAccessFailed] = createSignal(false);
  let retryQuestionsAccess = () => {};
  // OR-23: the shell shows once the first settings read answers, or after 1.5 s at most; a later store clear does not hide it again.
  const [shown, setShown] = createSignal(false, { ownedWrite: true });
  createEffect(() => prefsRead.value, r => { if (r) setShown(true); });
  onSettled(() => {
    const t = setTimeout(() => setShown(true), 1500);
    return () => clearTimeout(t);
  });
  let lastGeometry = { widths: prefs.peek().widths, panels: panelsOf(prefs.peek()) };
  let lastActor: string | undefined;
  const geometry = createMemo(() => {
    const cur = access.value;
    if (cur.state === 'open') {
      const actor = cur.identity?.identityKey;
      if (actor && lastActor && actor !== lastActor && !prefsRead.value) {
        lastGeometry = { widths: {}, panels: {} };
      }
      if (actor) lastActor = actor;
      if (prefsRead.value) {
        lastGeometry = { widths: prefs.value.widths, panels: panelsOf(prefs.value) };
      }
    }
    return lastGeometry;
  });
  onSettled(() => {
    const unregister = registerAccessValidator(async ({ generation, signal }) => {
      last = null;
      const clear = clearAll();
      // One request answers who, the settings and the stream's cursor (boot); a person Access signed in but Fleet does not
      // know is told so, not shown an expired session.
      const bootSignal = current() === 'questions' ? AbortSignal.any([signal, AbortSignal.timeout(9000)]) : signal;
      const boot = await accessControlOp('boot', {}, { signal: bootSignal }), m = boot.me;
      await clear; if (signal.aborted || generation !== accessGeneration()) throw Error('Access changed');
      if (boot.person === 'unknown') { setStranger(m.email ?? ''); throw Error('Not in Fleet yet'); }
      setStranger(null);
      if (!m.email) throw Error('Sign in to continue');
      setUser(m.name || m.email);
      setBootPerson({ generation, me: m });
      const identity = { identityKey: m.email, grantsVersion: m.grantsVersion ?? '' };
      // The read mirror belongs to this person and these grants: another owner's copy is purged, and what this page showed
      // from it is cleared before the gate opens (persist.ts).
      if (adopt(identity)) await clearAll();
      if (signal.aborted || generation !== accessGeneration()) throw Error('Access changed');
      if (boot.settings) primePrefs(boot.settings);
      if (boot.cursor !== null) offerBootCursor(generation, boot.cursor);
      return identity;
    });
    startFeed(null); startStore();
    let validatedAt = 0;
    let questionsTimer: ReturnType<typeof setTimeout> | undefined;
    const validate = () => {
      const first = validatedAt === 0;
      validatedAt = Date.now();
      invalidateAccess('focus'); last = null;
      const generation = accessGeneration();
      clearTimeout(questionsTimer);
      setQuestionsAccessFailed(false);
      if (current() === 'questions') {
        const remaining = first ? QUESTIONS_COLD_DEADLINE_MS - performance.now() : QUESTIONS_COLD_DEADLINE_MS;
        questionsTimer = setTimeout(() => {
          if (accessGeneration() === generation && access.peek().state !== 'open') setQuestionsAccessFailed(true);
        }, Math.max(0, remaining));
      }
      void ensureAccessGeneration('focus').then(() => loadPrefs()).catch(() => {
        if (accessGeneration() === generation && current() === 'questions') setQuestionsAccessFailed(true);
      });
    };
    retryQuestionsAccess = () => { resetQuestionsReadDeadline(); validate(); };
    // Focus and online check the person quietly: the same identity and grants keep everything on screen (the change
    // stream brings what happened meanwhile); a different person, changed grants or a closed gate fence and validate as
    // at start (docs/designs/fleet-analytics.md, the access gate). Offline keeps what is shown; signed out has its own path.
    // A check that got no answer (a timeout, a 5xx: the coordinator restarts on every release) keeps the page and tries
    // again after 1 s, doubling up to 30 s, until the person is confirmed; it never clears what is shown.
    let checking = false, again = false, rebaseWanted = false, retryMs = 0, retryTimer: ReturnType<typeof setTimeout> | undefined;
    const retryLater = () => { clearTimeout(retryTimer); retryMs = Math.min(Math.max(retryMs * 2, 1000), 30_000); retryTimer = setTimeout(() => { void recheck(); }, retryMs); };
    const recheck = async (): Promise<void> => {
      const s = access.peek();
      // A validation running for less than 10 s will answer by itself (restarting it would throw away the page it shows
      // from the mirror); a closed gate, or one validating longer, validates anew.
      if (s.state === 'validating' && Date.now() - validatedAt < 10_000) return;
      // A person validated moments ago (the focus that comes with a load) needs no second check.
      if (s.state === 'open' && !rebaseWanted && Date.now() - validatedAt < 5_000) { void syncFeed(); return; }
      if (s.state !== 'open' || !s.identity) return validate();
      // A focus during a quiet check is checked right after it, so a change in between is never missed.
      if (checking) { again = true; return; }
      checking = true;
      try {
        const m = await accessControlOp('me', {}, { signal: AbortSignal.any([accessSignal(s.generation), AbortSignal.timeout(10000)]) });
        const cur = access.peek();
        if (cur.generation !== s.generation || cur.state !== 'open') return;
        clearTimeout(retryTimer); retryMs = 0;
        // Another person or changed grants: fence and validate as at start.
        if (m.email !== s.identity.identityKey || (m.grantsVersion ?? '') !== s.identity.grantsVersion) { rebaseWanted = false; validate(); return; }
        // The same person: preferences and data stay, and the change stream brings what changed (from a new cursor after a resync).
        if (rebaseWanted) { rebaseWanted = false; void rebaseFeed(); }
        else void syncFeed();
      } catch (e) {
        if (access.peek().generation !== s.generation || access.peek().state !== 'open') return;
        // Offline waits for online, and signed out has its own path; any other failure (a timeout, a 5xx, an incomplete
        // reply) keeps the page as it is and asks again later.
        if (!(e instanceof OpError && (e.status === 0 && e.message === 'offline' || e.status === 401 || e.status === 403))) retryLater();
      } finally { checking = false; if (again) { again = false; void recheck(); } }
    };
    // Preferences changed on another device or by an agent (person_settings_set writes a setting-change for this person).
    setIdentity(() => access.peek().identity?.identityKey);
    const offPrefs = subscribe({ resync: () => { void loadPrefs(); }, changes: cs => { if (cs.some(c => touchedBy(c, 'person_settings_get', {}))) void loadPrefs(); } });
    setResyncHandler(() => { rebaseWanted = true; void recheck(); });
    setUIHashHandler(notifyServerUIHash);
    validate(); addEventListener('focus', recheck); addEventListener('online', recheck);
    // With the kill switch, only existing registrations need to fetch the cleanup stub.
    if ('serviceWorker' in navigator) {
      const register = () => navigator.serviceWorker.register('/sw.js', { updateViaCache: 'none' });
      const worker = __FLEET_SHELL_CACHE__ ? register() : navigator.serviceWorker.getRegistration().then(r => r?.update());
      void worker.catch(() => {});
    }
    const stopChecks = startVersionChecks();
    return () => { unregister(); setResyncHandler(null); setUIHashHandler(null); clearTimeout(retryTimer); clearTimeout(questionsTimer); stopFeed(); offPrefs(); stopChecks(); removeEventListener('focus', recheck); removeEventListener('online', recheck); };
  });
  // Drafts of answers and form fields are kept per person: once the person is known they load from storage (drafts.ts).
  createEffect(() => access.value.identity?.identityKey, k => { if (k) refreshDrafts(); });
  createEffect(() => signedOut.value, out => { if (out) { invalidateAccess('signed out'); void forget(); void clearAll(true); } });
  // Each section's list view is noted as it changes and saved when the person leaves the section or the tab hides, so the
  // navigation returns to it (prefs.ts). The open item and checked rows are not part of it (view-url drops focus and sel).
  // Unsent list group toggles are sent on the same section leave.
  let left: string | null = null;
  // A rail section opens the screen of it last open in this tab (Projects returns to its Tasks facet), else its first
  // screen, each with its list as left (prefs.ts sectionPath).
  const lastScreen = new Map<string, string>();
  const menuEnabled = () => !!currentPerson()?.roles.length && !viewer() && !wall();
  const menu = usePersonalMenu({
    enabled: menuEnabled, show: showPage, go,
    sectionPath: w => {
      if (w.id === 'live') return '/live';
      if (!w.nav) return w.path ?? '/' + w.id;
      const last = lastScreen.get(w.id);
      const target: Workspace | undefined = workspaces.find(screen => screen.id === last && showPage(screen));
      return target?.path ?? w.path ?? sectionPath(target?.id ?? w.root ?? w.id);
    },
  });
  const openMenu = (id: string) => {
    if (id === 'live' || id === screenID('live')) {
      if (loc() !== '/live' || query() || location.hash) go('/live');
      return;
    }
    if (!menuEnabled()) return;
    const row = id === catalogue.id ? catalogue : menu.targets().get(id);
    if (row) go(row.href, { retainSource: loc() === catalogue.href || !!document.activeElement?.closest('.tab-menu') });
  };
  createEffect(() => [loc(), query(), access.value.state, prefsRead.value, current()] as const, ([l, q, st, pr, cur]) => {
    // A viewer may only read: its views are not kept (person_settings_set answers 403).
    if (st !== 'open' || !pr || !sectionOf(cur) || viewer() || wall()) return;
    const parsed = (VIEWS as string[]).includes(cur) ? parseView(l + (q ? '?' + q : '')) : null;
    if (!parsed?.bot && (cur !== 'questions' || new URLSearchParams(q).get('scope') !== 'outside')) noteView(cur, parsed ? formatView({ ...parsed, focus: undefined, sel: undefined }) : '/' + cur);
    lastScreen.set(sectionOf(cur), cur);
    if (left && left !== cur) saveOnLeave(left, false);
    left = cur;
  });
  onSettled(() => {
    // Unsent list group toggles go with them, in one keepalive request: a hidden tab may be closed without pagehide
    // (prefs.ts saveOnLeave; a section leave sends the same request without keepalive above).
    const flush = () => { if (document.visibilityState === 'hidden' && !viewer() && !wall()) saveOnLeave(left); };
    const leave = () => { if (!viewer() && !wall()) saveOnLeave(left); };
    setBeforeReload(leave);
    document.addEventListener('visibilitychange', flush); addEventListener('pagehide', leave);
    return () => { setBeforeReload(null); document.removeEventListener('visibilitychange', flush); removeEventListener('pagehide', leave); };
  });
  // Profile timezone is never auto-written on page load (neither for shared/agent identities nor for people without
  // explicit consent or an explicit setting; person_settings_set updates it explicitly).
  // Each section's counter (nav-rail.md, Counters); Needs you is the head chip, not a counter.
  const { sections: counts, outside } = useNavCounts(() => access.value.state === 'open' && !wall() && !viewer());
  const nav = createMemo(() => menu.items().map(row => {
    const id = row.id.startsWith('screen:') ? row.id.slice('screen:'.length) : '';
    const count = counts()[COUNTER[id]];
    return { ...row, label: row.menuLabel ?? row.label, ...(count && { count: { ...count, icon: counterGlyph(id, count.label) } }) };
  }));
  // Entity cards (EntityCode) read entity_card through the store; their Open goes to the in-app path.
  const cards = entityCards(path => go(path, { retainSource: /^\/(?:tasks|results)\/[^/?]+/.test(path) }));
  const isOpen = createMemo(() => access.value.state === 'open');
  // While the person is validated, a tab that kept a read mirror shows its pages from it at once (operator-app D3);
  // their reads wait for the gate, and another person's copy is cleared before it opens.
  const showPrivate = createMemo(() => (!viewer() || current() === 'live') && (isOpen() || (access.value.state === 'validating' && mirrored())));
  const talk = () => {
    if (loc() === '/conversations/new') {
      document.querySelector<HTMLElement>('.work-route:not([inert]) [data-ui=composer] textarea:not(:disabled)')?.focus();
      return;
    }
    const path = targetUrl(location.pathname + location.search).split('?')[0];
    const project = /^\/projects\/([^/]+)(?:\/(?:tasks|setup|results|delivery|history|pipelines)(?:\/|$)|$)/.exec(path)?.[1];
    const context = routeFrames().at(-1)?.talk;
    const sourceProject = project && !['tasks', 'results', 'delivery'].includes(project) ? decodeSegment(project) : undefined;
    const bot = /^\/library\/bots\/([^/]+)/.exec(path)?.[1] ?? botConversationRoute(loc())?.bot;
    const from = new URLSearchParams(query()), params = new URLSearchParams({ talk: '1' });
    for (const [key, value] of [
      ['in', from.get('in') ?? sourceProject ?? (context?.project ? projectSegment(context.project) : context?.project === null ? '-' : undefined)],
      ['bot', from.get('bot') ?? (bot ? decodeSegment(bot) : context?.bot)],
      ['preset', from.get('preset') ?? context?.preset], ['role', from.get('role')],
    ] as const) if (value) params.set(key, value);
    go('/conversations/new' + (params.size ? '?' + params : ''));
  };
  const menuURL = () => loc() + (query() ? '?' + query() : '');
  return <EntityCards value={cards}><AppShell privateReady={menuEnabled()} privateGeneration={access.value.generation} privateRoute={menuURL()}
    nav={menuEnabled() ? nav() : [{ id: 'live', label: 'Live', icon: 'activity', href: '/live' }]} current={menuEnabled() ? menu.current(menuURL()) : 'live'} title={shellTitle()} onGo={openMenu}
    personal={menuEnabled() ? {
      catalogue, toggle: menu.toggle,
      action: <a class="personal-shortcut" href={catalogue.href} aria-current={loc() === catalogue.href ? 'page' : undefined}
        onClick={event => {
          if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
          event.preventDefault(); openMenu(catalogue.id);
        }}><Icon name={catalogue.icon} /><span>{catalogue.label}</span></a>,
    } : undefined}
    search={menuEnabled() ? [...menu.providers, ...entitySearch] : []} ready={shown()} wall={wall()}
    onTalk={isOpen() && !viewer() && !wall() ? talk : undefined}
    searchIdle={menuEnabled() ? <FocusPresets icon value={prefs.value.focus.filter(p => !prefs.value.ignored.includes(p))} presets={prefs.value.focusPresets} ignored={prefs.value.ignored} onChange={setFocus} /> : undefined}
    focus={isOpen() && !viewer() && current() !== 'schedule' && !(current() === 'projects' && new URLSearchParams(query()).get('facet') === 'schedule')
      ? <Focus go={go} outside={outside()} /> : undefined}
    widths={geometry().widths} onWidth={setWidth} panels={geometry().panels} onPanel={setPanel}
    // Logout clears this person's stored data first (at most 2 s: a blocked IndexedDB delete must not keep the person signed in), then ends the Cloudflare Access session.
    user={isOpen() && user() ? { name: user()!, onLogout: () => { Promise.race([Promise.all([forget(), clearAll(true)]), new Promise(r => setTimeout(r, 2000))]).finally(() => location.assign('/cdn-cgi/access/logout')); }, version: versionInfo() } : undefined}>
    {stranger() !== null && <div class="problem attention" role="alert"><b>Not in Fleet yet</b><span class="facts">{stranger() ? `Signed in as ${stranger()}. ` : ''}Ask the owner to add you to Fleet's people; nothing is shown until then.</span></div>}
    {signedOut.value && <div class="problem failure" role="alert"><b>Session expired</b><span class="facts">Sign in again to continue; stored data was cleared.</span><span class="acts"><Button label="Sign in again" kind="primary" onClick={() => location.assign(location.pathname + '?signin=' + Date.now())} /></span></div>}
    {showPrivate() ? (
      <RenderBoundary at={access.value.generation + ':' + loc() + '?' + query()}>
        <Show when={access.value.generation} keyed>{_gen =>
          <div class="work-routes"><For each={routeFrames()}>{frame => <PrivateWorkRoute frame={frame} menu={menu} menuEnabled={menuEnabled()} />}</For></div>
        }</Show>
      </RenderBoundary>
    ) : current() === 'live' ? <Empty text="Validating access…" /> : <ListDetail list={<Empty text="Validating access…" />}
      detail={current() === 'questions' && questionsAccessFailed() && !signedOut.value && stranger() === null
        ? <ErrorBanner text="Questions unavailable." onRetry={() => retryQuestionsAccess()} />
        : <Empty text="Waiting for authorized data." />} detailKey="access" />}
  </AppShell></EntityCards>;
}

const decodeSegment = (s: string): string => { try { return decodeURIComponent(s); } catch { return s; } };

function PrivateWorkRoute(props: { frame: RouteFrame; menu: ReturnType<typeof usePersonalMenu>; menuEnabled: boolean }) {
  const active = () => routeFrames().at(-1) === props.frame;
  let pane: HTMLElement | undefined;
  createEffect(active, on => {
    if (!on) return;
    const opener = props.frame.opener;
    const label = props.frame.openerLabel;
    const url = props.frame.url.peek();
    const returning = props.frame.returning.peek();
    if (returning?.url === url) return;
    delete props.frame.opener;
    delete props.frame.openerLabel;
    const route = url.split('?')[0];
    if (!opener && !label && !/^\/(?:questions(?:\/|$)|conversations\/[^/]+)/.test(route)) return;
    const raf = requestAnimationFrame(() => {
      if (!active() || props.frame.url.peek() !== url) return;
      const fallback = label && [...document.querySelectorAll<HTMLElement>('.shell-h button[aria-label]')]
        .find(el => el.getAttribute('aria-label') === label);
      const focus = opener?.isConnected && opener !== document.body && opener.getClientRects().length ? opener : fallback || pane?.querySelector<HTMLElement>('[data-initial-focus] textarea') || pane;
      focus?.focus({ preventScroll: true });
    });
    return () => cancelAnimationFrame(raf);
  });
  createEffect(() => [active(), props.frame.url.value, props.frame.returning.value] as const, ([on, url, returning]) => {
    if (!on || returning?.url !== url) return;
    let stopRestore: (() => void) | undefined;
    const raf = requestAnimationFrame(() => {
      if (!pane || !active() || props.frame.url.peek() !== url || props.frame.returning.peek() !== returning) return;
      const opener = props.frame.opener;
      delete props.frame.opener;
      delete props.frame.openerLabel;
      if (document.activeElement === document.body) pane.focus({ preventScroll: true });
      stopRestore = restorePane(pane, returning.snapshot, opener);
    });
    return () => { cancelAnimationFrame(raf); stopRestore?.(); };
  });
  return <RouteFrameContext value={{ frame: props.frame, active }}>
    <WorkRoute active={active()} ref={el => { pane = el; }}><PrivateRoutes menu={props.menu} menuEnabled={props.menuEnabled} /></WorkRoute>
  </RouteFrameContext>;
}

const Spend = lazy(() => import('./views/spend.tsx'), { export: 'Spend' });
const Balancing = lazy(() => import('./views/balancing.tsx').then(m => ({ default: m.Balancing })));

function QuestionsChunkLoading() {
  const [expired, setExpired] = createSignal(false);
  onSettled(() => {
    const timer = setTimeout(() => setExpired(true), Math.max(0, initialQuestionsRemaining() ?? QUESTIONS_COLD_DEADLINE_MS));
    return () => clearTimeout(timer);
  });
  return <Show when={expired()} fallback={<Empty text="Loading…" />}>
    <ErrorBanner text="Questions unavailable." onRetry={() => location.reload()} />
  </Show>;
}

function PrivateRoutes(props: { menu: ReturnType<typeof usePersonalMenu>; menuEnabled: boolean }) {
  const [loc, go] = useLocation();
  const search = useSearch();
  // The address bar names a project by its code (routes.ts): once the codes are known, the current address takes them.
  // A screen whose address names a project waits for them, so no read asks for a code as if it were an id.
  const projects = useOp('project_list', {});
  createEffect(() => [projects.data?.projects, projects.error] as const, ([ps, err]) => {
    if (!ps && !err) return;
    setProjectIdentities((ps ?? []).map(p => ({ code: typeof p.code === 'string' ? p.code : '', color: typeof p.color === 'string' && p.color ? p.color : typeof p.autoColor === 'string' ? p.autoColor : null, pattern: typeof p.pattern === 'string' ? p.pattern : null })));
    if (setProjectCodes((ps ?? []).map(p => ({ id: String(p.id), code: typeof p.code === 'string' ? p.code : null })))) syncLocation();
  });
  const codesPending = createMemo(() => projectCodesPending(targetUrl(loc() + '?' + search())));
  // Library speaks its target routes (routes.ts): /library, /library/<root>, /library/<root>/<id>.
  const libMatch = createMemo(() => /^\/library(?:\/(agents|pipelines|methods|bots|skills|changes)(?:\/([^/]+))?)?\/?$/.exec(loc()));
  // System (pages/system.md): every root and item renders in one view, so the tree stays mounted between them.
  const infraRoute = createMemo<{ section: InfraSection; id?: string } | null>(() => {
    const p = loc();
    const one = (re: RegExp) => re.exec(p);
    let x: RegExpExecArray | null;
    if ((x = one(/^\/hosts\/limits(?:\/([^/]+))?\/?$/))) return { section: 'limits', id: x[1] ? decodeSegment(x[1]) : undefined };
    if ((x = one(/^\/(hosts|keys|humans)(?:\/([^/]+))?\/?$/))) return { section: x[1] === 'humans' ? 'people' : x[1] as InfraSection, id: x[2] ? decodeSegment(x[2]) : undefined };
    if ((x = one(/^\/(runners|access)\/?$/))) return { section: x[1] as InfraSection };
    if ((x = one(/^\/agent-gaps(?:\/([^/]+))?\/?$/))) return { section: 'agents', id: x[1] ? decodeSegment(x[1]) : undefined };
    if ((x = one(/^\/problems(?:\/([^/]+))?\/?$/))) return { section: 'problems', id: x[1] ? decodeSegment(x[1]) : undefined };
    return null;
  });
  const libSection = createMemo(() => { const m = libMatch(); return m ? (m[1] ?? 'idle') as LibrarySection : null; });
  const libId = createMemo(() => { const m = libMatch(); return m?.[2] ? decodeSegment(m[2]) : undefined; });
  const botConversation = createMemo(() => botConversationRoute(loc()));
  const suspendedLibrary = createMemo<ReturnType<typeof botConversationOrigin>>(previous => {
    search();
    const path = loc();
    return botConversationRoute(path) ? botConversationOrigin() ?? previous ?? null : null;
  });
  const conversation = createMemo(() => /^\/(conversations)\/([^/]+)\/?$/.exec(loc()));
  // The method of a purpose (pages/laboratory.md): the address names its project, so a person of that project opens it from a link.
  const labMethod = createMemo(() => /^\/lab\/methods\/([^/]+)\/([^/]+)\/?$/.exec(loc()));
  const run = createMemo(() => /^\/executions\/([^/]+)\/?$/.exec(loc())?.[1]);
  const infraSection = createMemo(() => infraRoute()?.section ?? null);
  const infraId = createMemo(() => infraRoute()?.id);
  // Projects (pages/projects.md): the catalogue and its facets render in one view.
  const projectsMatch = createMemo(() => /^\/(projects|tasks|results|delivery)(?:\/([^/]+))?\/?$/.exec(loc()));
  const projectsScreen = createMemo(() => (projectsMatch()?.[1] ?? null) as 'projects' | 'tasks' | 'results' | 'delivery' | null);
  const screenMatch = createMemo(() => {
    const p = loc();
    for (const s of SCREENS) {
      const m = new RegExp(s.focus ? `^/${s.id}(?:/([^/]+))?/?$` : `^/${s.id}/?$`).exec(p);
      if (m) return { screen: s, id: m[1] ? decodeSegment(m[1]) : undefined };
    }
    return null;
  });
  const screen = createMemo(() => screenMatch()?.screen ?? null);
  const itemId = createMemo(() => projectsMatch()?.[2] ? decodeSegment(projectsMatch()![2]) : screenMatch()?.id);
  return (
    <Loading fallback={/^\/questions(?:\/|$)/.test(loc()) ? <QuestionsChunkLoading /> : <Empty text="Loading…" />}>
      <Show when={props.menuEnabled && loc() !== catalogue.href}>
        <MenuPinAction menu={props.menu} path={loc()} />
      </Show>
      <Show when={!!(libSection() || suspendedLibrary())}>
        <Library section={libSection() ?? 'bots'} id={libId() ?? suspendedLibrary()?.bot}
          suspended={!!suspendedLibrary()} search={suspendedLibrary()?.query ?? search()} />
      </Show>
      <Switch fallback={<Empty text="This page does not exist." action={<Button label="Live" icon="activity" onClick={() => go('/live')} />} />}>
        <Match when={loc() === catalogue.href && props.menuEnabled}>
          <MenuEditor items={props.menu.items()} groups={props.menu.groups()} custom={prefs.value.menu ? !prefs.value.menu.standard : !!prefs.value.pins.length || prefs.value.railPinned}
            onOpen={(row, opener) => go(row.href, { retainSource: true, opener })}
            onToggle={props.menu.toggle} onOrder={orderVisibleMenu} onReset={resetMenu} />
        </Match>
        <Match when={codesPending()}>
          <Empty text="Loading…" />
        </Match>
        <Match when={libSection()}>{null}</Match>
        <Match when={botConversation()} keyed>{route => <BotConversation {...route} />}</Match>
        <Match when={conversation()?.[1] === 'conversations' && conversation()?.[2] === 'new'}><StartConversation /></Match>
        <Match when={conversation()} keyed>{m =>
          <StandaloneConversation id={decodeSegment(m[2])} />
        }</Match>
        <Match when={run()} keyed>{id => <ProducingRun id={decodeSegment(id)} />}</Match>
        <Match when={labMethod()}>{m => <LabMethod projectId={decodeSegment(m()[1])} capability={decodeSegment(m()[2])} />}</Match>
        <Match when={loc() === '/balancing' || loc() === '/balancing/'}><Balancing /></Match>
        <Match when={/^\/history\/time\/?$/.test(loc())}><Time /></Match>
        <Match when={loc() === '/spend' || loc() === '/spend/'}><Spend /></Match>
        <Match when={infraSection()}>
          {sec => <Infrastructure section={sec()} id={infraId()} />}
        </Match>
        <Match when={projectsScreen() !== null}>
          <Projects screen={projectsScreen()!} id={itemId()} />
        </Match>
        {SCREENS.map(s => (
          <Match when={screen() === s}>
            {s.view({ get id() { return itemId(); } })}
          </Match>
        ))}
      </Switch>
    </Loading>
  );
}

function MenuPinAction(p: { menu: ReturnType<typeof usePersonalMenu>; path: string }) {
  const id = createMemo(() => {
    const project = /^\/projects\/([^/]+)\/?$/.exec(p.path)?.[1];
    if (project && !['tasks', 'delivery', 'results'].includes(project)) return 'project:' + decodeSegment(project);
    const screen = workspaceAt(p.path);
    return screen && screenID(screen.id);
  });
  const target = () => { const key = id(); return key ? p.menu.targets().get(key) : undefined; };
  return <Show when={target()}>{row => <ShellActions>
    <Button label={p.menu.contains(row().id) ? 'Remove from menu' : 'Pin to menu'}
      icon={p.menu.contains(row().id) ? 'pin' : 'pin-off'} iconOnly pressed={p.menu.contains(row().id)}
      kind="quiet" onClick={() => p.menu.toggle(row().id)} />
  </ShellActions>}</Show>;
}

/** The focus chip with its own project list, so a definition change re-renders only the chip. */
function Focus(props: { go: ReturnType<typeof useLocation>[1]; outside?: number }) {
  const projects = useOp('project_list', {});
  const list = createMemo<{ id: string; name: string }[]>(() => (projects.data?.projects ?? []).map(p => ({ id: String(p.id), name: String(p.name ?? p.id) })));
  const [loc] = useLocation(), search = useSearch();
  const here = createMemo(() => loc() === '/questions' && new URLSearchParams(search()).get('scope') === 'outside');
  return <FocusControl projects={list()} value={prefs.value.focus.filter(p => !prefs.value.ignored.includes(p))} presets={prefs.value.focusPresets} ignored={prefs.value.ignored} outside={props.outside === undefined ? undefined : { n: props.outside, onOpen: () => { if (!here()) props.go('/questions?scope=outside'); } }}
    onChange={setFocus} onSavePreset={n => saveFocusPreset(n)} onRemovePreset={removeFocusPreset} onIgnore={setIgnored} />;
}

const agent = createAgent();
if (typeof window !== 'undefined') window.__fleetAgent = agent;
registerTools(agent, { allow: step => !step.confirm });

render(() => <App />, document.getElementById('app')!);
