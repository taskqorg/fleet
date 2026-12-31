import { createMemo } from 'solid-js';
import { Presets, type MenuDestination, type MenuGroup, type SpotlightProvider, type Workspace, workspaces, matchSearch } from '../../packages/ui/src/index.ts';
import { formatView, historyCondition, parseView, viewProblem, type View } from '../../packages/view-url/view-url.ts';
import { menuOrder, noProject, PIN_LISTS, prefs, toggleMenuEntry, useViews, viewID, viewScope } from './prefs.ts';
import { internalUrl, targetUrl } from './routes.ts';
import { useOp } from './store.ts';
import { useWorkPins } from './rail-pinned.ts';
import { type navigate, useLocation, useSearch } from './router.ts';

export const catalogue: MenuDestination = { id: 'all-sections', label: 'All sections', icon: 'rows-3', href: '/all-sections' };
export const screenID = (id: string) => 'screen:' + id;

const registry: readonly Workspace[] = workspaces;
const byID = new Map(registry.map(w => [w.id, w]));
const pathOf = (w: Workspace) => w.path ?? '/' + (w.root ?? w.id);
const libraryScreens = registry.filter(w => !w.nav && w.section === 'library');
const namesakes = new Set(registry.filter(w => registry.some(other => other !== w && other.label === w.label)).map(w => w.id));

export function workspaceAt(path: string) {
  if (/^\/conversations\/[^/]+\/from\//.test(path)) return byID.get('library');
  if (path.startsWith('/executions/')) return byID.get('results');
  const libraryRoot = /^\/library\/([^/]+)/.exec(path)?.[1];
  if (libraryRoot) return libraryScreens.find(w => targetUrl(pathOf(w)) === '/library/' + libraryRoot) ?? byID.get('library');
  return registry.find(w => w.path && (path === w.path || path.startsWith(w.path + '/')))
    ?? registry.find(w => w.id === path.split('/')[1])
    ?? registry.find(w => !w.nav && targetUrl(pathOf(w)) === path.replace(/\/$/, ''));
}

/** Strip work focus and selection when saving or matching a list destination. */
export function menuView(v: View): View {
  const { focus: _focus, sel: _sel, preset: _preset, exclude: _exclude, ...saved } = v;
  return saved;
}

const historyProjects = (v: View) => (v.condition ?? (v.extra?.condition ? [v.extra.condition] : []))
  .flatMap(token => {
    const parts = historyCondition(token);
    return parts?.[0] === 'project' ? [parts[1]] : [];
  });

/** The existing saved-view control for screens that own their filtering outside ListPage. */
export function MenuViewPresets(p: { name: 'history' | 'problems' }) {
  const [loc, go] = useLocation();
  const search = useSearch();
  const v = () => {
    const view = menuView(parseView(loc() + '?' + search()) ?? { view: p.name });
    if (view.view === 'history' && !view.project?.length && !historyProjects(view).length) {
      const project = viewScope(view).projectIds;
      return project?.length ? { ...view, project: project.map(noProject) } : { ...view, extra: { ...view.extra, scope: 'all' } };
    }
    return view;
  };
  const views = useViews(p.name, []);
  return <Presets presets={views.list.map(row => row.name)}
    active={views.list.find(row => formatView(row.view) === formatView(v()))?.name ?? null}
    onPick={name => { const saved = views.list.find(row => row.name === name); if (saved) go(formatView(saved.view)); }}
    onSave={name => views.save({ name, view: v() })} onUnpin={views.remove} />;
}

function normalized(href: string) {
  const route = internalUrl(href);
  const v = parseView(route);
  if (v && !v.focus) return formatView(menuView(v));
  const [path, search] = route.split('?');
  const params = new URLSearchParams(search);
  params.sort();
  return path.replace(/\/$/, '') + (params.size ? '?' + params.toString() : '');
}

export function usePersonalMenu(o: {
  enabled: () => boolean;
  show: (w: Workspace) => boolean;
  sectionPath: (w: Workspace) => string;
  go: typeof navigate;
}) {
  const visibleScreens = createMemo(() => registry.filter(o.show));
  const projectsRead = useOp('project_list', () => o.enabled() ? {} : null);
  const projects = createMemo(() => new Map((o.enabled() ? projectsRead.data?.projects ?? [] : []).flatMap(p => {
    if (typeof p.id !== 'string' || typeof p.name !== 'string') return [];
    return [[p.id, { id: 'project:' + p.id, label: p.name, icon: 'folder-open', detail: 'Project',
      href: targetUrl('/projects/' + encodeURIComponent(p.id)) } as MenuDestination]] as const;
  })));
  const { pins, canOpenBot } = useWorkPins(o.enabled);
  const objects = createMemo<MenuDestination[]>(() => o.enabled() ? [
    ...projects().values(),
    ...pins().map((p): MenuDestination => ({ id: p.key, label: p.name, detail: p.key.startsWith('bot:') ? 'Bot' : 'Conversation',
      icon: p.key.startsWith('bot:') ? 'bot' : 'messages-square', href: targetUrl(p.href),
      mark: p.mark, status: p.word, statusState: p.state,
    })),
  ] : []);
  const workCatalogue = createMemo(() => objects().filter(row =>
    !row.id.startsWith('project:') || (prefs.value.rowPins[PIN_LISTS.projects] ?? []).includes(row.id.slice('project:'.length))
  ));
  const views = createMemo<MenuDestination[]>(() => {
    if (!o.enabled()) return [];
    const visible = new Set(visibleScreens().map(w => w.id));
    return prefs.value.views.flatMap(row => {
      const v = row.view as unknown as View;
      if (viewProblem(v) || !visible.has(v.view)) return [];
      const projectIds = v.project
        ?? (v.view === 'delivery' && v.extra?.project ? v.extra.project.split(',') : undefined);
      const requested = [...projectIds ?? [], ...(v.view === 'history' ? historyProjects(v) : [])];
      if (requested.some(id => id !== null && id !== '-' && !projects().has(id))) return [];
      if (v.bot && !canOpenBot(v.bot)) return [];
      const screen = byID.get(v.view);
      if (!screen) return [];
      const labels = projectIds?.flatMap(id => id !== null && projects().has(id) ? [projects().get(id)!.label] : []);
      return [{ id: viewID(row.list, row.name), label: row.name, icon: screen.icon,
        href: targetUrl(formatView(menuView(v))), detail: [screen.label, ...labels ?? []].join(' · ') }];
    });
  });
  const screens = createMemo<MenuDestination[]>(() => {
    const savedPaths = new Set(prefs.value.views.flatMap(row => {
      const v = row.view as unknown as View;
      return viewProblem(v) ? [] : [formatView(menuView(v))];
    }));
    return visibleScreens().map(w => {
      const owner = w.nav ? undefined : byID.get(w.section)?.label;
      const remembered = targetUrl(o.sectionPath(w));
      return { id: screenID(w.id), label: w.label, icon: w.icon, detail: owner,
        menuLabel: owner && namesakes.has(w.id) ? w.label + ' · ' + owner : undefined,
        // A remembered filter may be a saved view. Keep the plain screen reachable in that case.
        href: savedPaths.has(normalized(remembered)) ? targetUrl(pathOf(w)) : remembered,
      };
    });
  });
  const groups = createMemo<MenuGroup[]>(() => [
    { title: 'Sections', rows: screens() }, { title: 'Saved views', rows: views() }, { title: 'Work objects', rows: workCatalogue() },
  ]);
  const targets = createMemo(() => new Map([...screens(), ...views(), ...objects()].map(row => [row.id, row])));
  const items = createMemo(() => (o.enabled() ? menuOrder(prefs.value) : [screenID('live')])
    .flatMap(key => {
      const row = targets().get(key);
      return row ? [row] : [];
    }));
  const contains = (id: string) => items().some(x => x.id === id);
  const toggle = (id: string) => { if (o.enabled() && targets().has(id)) toggleMenuEntry(id); };
  const providers: SpotlightProvider[] = ['Sections', 'Saved views', 'Work objects'].map(title => ({
    id: 'menu-' + title,
    label: title,
    find: q => (groups().find(group => group.title === title)?.rows ?? []).filter(
      row => q.trim() && matchSearch(q, [row.label, row.detail].filter(Boolean).join(' '))
    ).map(row => ({
      key: row.id, label: row.label, icon: row.icon, sub: row.detail,
      run: opener => o.go(row.href, { retainSource: true, opener }),
      action: {
        label: contains(row.id) ? 'Remove from menu' : 'Pin to menu',
        pressed: contains(row.id), icon: contains(row.id) ? 'pin' : 'pin-off',
        run: () => toggle(row.id),
      },
    })),
  }));

  function current(url: string) {
    if (url.split('?')[0] === catalogue.href) return catalogue.id;
    const href = normalized(url);
    const exact = items().find(row => !row.id.startsWith('screen:') && normalized(row.href) === href);
    if (exact) return exact.id;
    const w = workspaceAt(url.split('?')[0]);
    if (w && contains(screenID(w.id))) return screenID(w.id);
    return w && contains(screenID(w.section)) ? screenID(w.section) : '';
  }
  return { targets, items, groups, toggle, contains, providers, current };
}
