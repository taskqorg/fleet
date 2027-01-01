// Project configuration editor and readiness checks (docs/design-system/pages/projects.md).
import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled, untrack } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useLocation } from '../router.ts';
import {
  Button, Choice, CodeEditor, DetailSection, Disclosure, Empty, ErrorBanner, IdentityPicker, KvRow, Skeleton, StatusLine, SwitchField, TextField, focusOnMount,
  ProjectRoleEditor, editRoleProfile, pickRoleMode, roleDraftProblem, type RoleAssignments, type RoleMode, type RoleModes,
} from '../../../packages/ui/src/index.ts';
import {
  op, useAlive, writeOnce, preparedResourcesAvailable, createDraftPersistence, authorizedDraftScope,
  AccessChanged, OpError, type DraftPersistence, type Ops,
} from '../api.ts';
import { canonical, useOp } from '../store.ts';
import { retentionRuleLabel, retentionRules } from '../project-retention.ts';
import { accessGeneration, isAccessCurrent } from '../access.ts';
import { useProjectResources, PreparedProjectResources } from './resources.tsx';
import type { ProjectBundle, ProjectInitialAccess } from '../../../contracts/generated/ops.ts';

type Bundle = ProjectBundle & { settings: Record<string, unknown> };
export type ProjectDetailData = Ops['project_detail']['reply'] | Ops['project_context']['reply'];
type Detail = ProjectDetailData;
type Readiness = Ops['project_readiness']['reply'];
// Project settings, list rows and readiness records are open JSON in the contract: read their fields by type here.
export const str = (v: unknown) => (typeof v === 'string' ? v : '');
const isRec = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v);
const recs = (v: unknown): Record<string, unknown>[] => (Array.isArray(v) ? v.filter(isRec) : []);

const MERGE: Record<string, string> = { squash: 'squash', merge: 'merge commit', rebase: 'rebase' };

export function projectChanges(integration: Record<string, unknown>, repos: Record<string, unknown>[]) {
  const request = repos.length > 0 && repos.every(r => r.forge === 'gitlab') ? 'merge request' : 'pull request';
  const method = str(integration.mergeMethod) || 'squash';
  return { direct: integration.mode === 'direct', request, method: MERGE[method] ?? method, autoMerge: integration.autoMerge !== false };
}

/** Who accepts a visible result (go/coordinator/projects.go settingsDefaults, docs/contracts/task-lifecycle.md). */
export function visualAcceptance(settings: Record<string, unknown>) {
  const integration = isRec(settings.integration) ? settings.integration : {};
  return { person: integration.visualAcceptance === 'person',
    conditions: typeof integration.visualConditions === 'string' ? integration.visualConditions : 'Matches the approved design. Deviations go to the owner.' };
}
export const visualAcceptanceScope = (person: boolean) => person ? 'Only a person accepts a visible result, also when the evidence is complete.'
  : 'When evidence is missing, the agent needs an approved design to compare with. Only project Fleet keeps these, so in other projects a person decides such a result. A person also decides after a failed check or a deviation.';

type ListReconciliation = { fields: Set<string>; useDraft: boolean };

function listLayout(values: unknown[]): string[] | null {
  const keys = values.map(value => isRec(value) ? str(value.id) || str(value.scope) || str(value.hostId) : '');
  return keys.every(Boolean) && new Set(keys).size === keys.length ? keys : null;
}

function rebaseProjectValue(base: unknown, edited: unknown, saved: unknown, lists: ListReconciliation, field: string): unknown {
  if (canonical(edited) === canonical(base)) return saved;
  if (canonical(saved) === canonical(base) || canonical(saved) === canonical(edited)) return edited;
  // An inherited integration has no authored fields, so a draft can add one without replacing the saved section.
  const baseFields = isRec(base) ? base : field === 'integration' && base == null ? {} : null;
  if (baseFields && isRec(edited) && isRec(saved)) {
    if (field !== 'artifact_rules') return rebaseProjectFields(baseFields, edited, saved, lists, field);
    // A retention rule's scope, action and destination must stay consistent.
    lists.fields.add(field);
    return lists.useDraft ? edited : saved;
  }
  if ([base, edited, saved].some(Array.isArray)) {
    if (Array.isArray(base) && Array.isArray(edited) && Array.isArray(saved)) {
      const layout = listLayout(base);
      if (layout && canonical(layout) === canonical(listLayout(edited)) && canonical(layout) === canonical(listLayout(saved))) {
        const merged = edited.map((item, index) => rebaseProjectValue(base[index], item, saved[index], lists, field));
        if (!lists.fields.has(field)) return merged;
      }
    }
    lists.fields.add(field);
    return lists.useDraft ? edited : saved;
  }
  return edited;
}

function rebaseProjectFields(base: Record<string, unknown>, edited: Record<string, unknown>, saved: Record<string, unknown>,
  lists: ListReconciliation, field?: string): Record<string, unknown> {
  const next = { ...saved };
  for (const key of new Set([...Object.keys(base), ...Object.keys(edited)])) {
    const original = Object.hasOwn(base, key) ? base[key] : undefined;
    const draft = Object.hasOwn(edited, key) ? edited[key] : undefined;
    const current = Object.hasOwn(saved, key) ? saved[key] : undefined;
    if (canonical(draft) === canonical(original)) continue;
    const value = rebaseProjectValue(original, draft, current, lists, field ?? key);
    if (value === undefined && !Object.hasOwn(edited, key)) {
      delete next[key];
    } else {
      Object.defineProperty(next, key, { value, enumerable: true, writable: true, configurable: true });
    }
  }
  return next;
}

function rebaseProjectBundle(base: Bundle, edited: Bundle, saved: Bundle, lists: ListReconciliation): Bundle {
  const settings = rebaseProjectFields(base.settings, edited.settings, saved.settings, lists);
  const originalFiles = new Map(base.contextFiles.map(file => [file.path, file.text]));
  const files = new Map(saved.contextFiles.map(file => [file.path, file]));
  for (const file of edited.contextFiles) {
    if (originalFiles.get(file.path) !== file.text) files.set(file.path, file);
  }
  settings.contextFiles = [...files.keys()];
  return { settings, contextFiles: [...files.values()] };
}

const fresh = (): Bundle => ({
  settings: { id: '', name: '', contextFiles: ['rules.md'], roles: { pm: 'pm' }, repos: [], environments: [] },
  contextFiles: [{ path: 'rules.md', text: '' }],
});

/** Configuration and creation editor for a project, including draft persistence, readiness checks, and resource breakdown. */
export function ProjectEditor(props: {
  id?: string;
  /** The project's code, for its tile in the colour picker (OR-72). */
  code?: string;
  /** The stored automatic colour the Auto swatch shows. */
  autoColor?: string;
  onClose?: () => void;
  onSaved: (id: string) => void;
  renderWork?: (projectId: string, detail: Detail | null) => JSX.Element;
  /** Inside a project's Setup facet: the project head above names it, so the editor shows no title of its own (OR-17). */
  embedded?: boolean;
  retentionOnly?: boolean;
  repositoriesFirst?: boolean;
  /** Setup's Who works pencil: the editor shows only the agent roles and saves them (Save roles). */
  rolesOnly?: boolean;
  /** The name as edited, before Save: the project head shows it while the editor is open. */
  onName?: (name: string) => void;
}) {
  const [, go] = useLocation();
  const editorGeneration = accessGeneration();
  const [bundle, applyBundle] = createSignal<Bundle>(fresh(), { ownedWrite: true });
  createEffect(() => str(bundle().settings.name), name => { props.onName?.(name); });
  let baseline = JSON.stringify(untrack(bundle));
  let latest = untrack(bundle);
  type EditBase = { content: Bundle; revision: number; contentSha: string; repoSha: string | null };
  type Receipt = { revision: number; contentSha: string };
  type PendingSave = ({ name: 'project_update'; body: Ops['project_update']['request'] } | { name: 'project_create'; body: Ops['project_create']['request'] })
    & { body: { content: Bundle }; acknowledged?: Receipt };
  let draft: DraftPersistence | null = null;
  let editBase: EditBase | null = null;
  let pendingSave: PendingSave | null = null;
  let earlierReceipt: (Receipt & { requestId: string }) | null = null;
  const [priorSave, setPriorSave] = createSignal(false, { ownedWrite: true });
  let requestId: string = crypto.randomUUID();
  const alive = useAlive();
  const [error, setError] = createSignal('', { ownedWrite: true });
  const [conflict, setConflict] = createSignal('', { ownedWrite: true });
  const [prepared, setPrepared] = createSignal<boolean | null>(null, { ownedWrite: true });
  const [breakdown, setBreakdown] = createSignal<'tools' | 'costs' | null>(null);
  const summary = useProjectResources(() => props.id, () => prepared() === true && !breakdown());
  onSettled(() => {
    let active = true;
    preparedResourcesAvailable()
      .then(v => { if (active) setPrepared(v); })
      .catch(e => { if (active && !(e instanceof AccessChanged)) setPrepared(false); });
    return () => { active = false; };
  });
  const [revision, setRevision] = createSignal(0, { ownedWrite: true });
  const [busy, setBusy] = createSignal(false, { ownedWrite: true });
  let saving = false;
  const [ready, setReady] = createSignal<Readiness | null>(null, { ownedWrite: true });
  const [access, setAccess] = createSignal<ProjectInitialAccess | undefined>(undefined, { ownedWrite: true });
  const [repoSha, setRepoSha] = createSignal<string | null>(null, { ownedWrite: true });
  const [sourceState, setSourceState] = createSignal('', { ownedWrite: true });
  const [defaultRoles, setDefaultRoles] = createSignal<RoleAssignments>({});
  // The roles editor's mode per role, explicit state set only by the mode picker (and reset when a revision loads).
  const [roleModes, setRoleModes] = createSignal<RoleModes>({});
  const [loaded, setLoaded] = createSignal(false, { ownedWrite: true });
  let reloadAfterSave = false;

  const remember = (value: Bundle) => {
    if (!draft || !editBase) return;
    try {
      draft.write(
        JSON.stringify(value) === baseline && !pendingSave && !earlierReceipt
          ? ''
          : JSON.stringify({ bundle: value, base: editBase, requestId, pendingSave, earlierReceipt }),
      );
    } catch (e) {
      if (!(e instanceof AccessChanged)) setError('Draft storage unavailable; keep this page open.');
    }
  };
  const setBundle = (next: Bundle | ((old: Bundle) => Bundle)) => {
    const value = typeof next === 'function' ? next(latest) : next;
    latest = value;
    applyBundle(value);
    remember(value);
  };
  const validBundle = (value: unknown): value is Bundle =>
    isRec(value) && isRec(value.settings) && Array.isArray(value.contextFiles)
    && value.contextFiles.every(file => isRec(file) && typeof file.path === 'string' && typeof file.text === 'string');
  const restoreEdit = () => {
    try {
      const text = draft?.read();
      if (!text) return null;
      const saved = JSON.parse(text);
      // Projects are not compared with the repository: a draft saved before that carries a stale repoSha.
      if (isRec(saved?.base)) saved.base.repoSha = null;
      return validBundle(saved.bundle) && validBundle(saved.base?.content) && Number.isSafeInteger(saved.base.revision) && typeof saved.base.contentSha === 'string' && typeof saved.requestId === 'string' && (!saved.pendingSave || (['project_create', 'project_update'].includes(saved.pendingSave.name) && typeof saved.pendingSave.body?.requestId === 'string' && validBundle(saved.pendingSave.body.content)))
        ? (saved as { bundle: Bundle; base: EditBase; requestId: string; pendingSave?: PendingSave | null; earlierReceipt?: typeof earlierReceipt })
        : null;
    } catch { return null; }
  };

  createEffect(
    () => props.id,
    id => {
      if (id || !isAccessCurrent(editorGeneration)) return;
      draft = createDraftPersistence(authorizedDraftScope({ kind: 'project-create', id: '' }));
      const saved = restoreEdit();
      editBase = saved?.base ?? { content: fresh(), revision: 0, contentSha: '', repoSha: null };
      baseline = JSON.stringify(editBase.content);
      requestId = saved?.requestId ?? crypto.randomUUID();
      pendingSave = saved?.pendingSave ?? null;
      setPriorSave(!!pendingSave);
      if (saved) setBundle(saved.bundle);
      setLoaded(true);
    },
  );

  // The project's definition: project_detail where prepared reads are advertised (503: not on this server), else
  // project_context; both reread when the server says a change touches them. A save fences them: what arrives while it
  // runs is applied after it, and the save's readback is the first answer at or past the saved revision.
  const detailDoc = useOp('project_detail', () => (props.id && prepared() === true ? { projectId: props.id } : null));
  const contextDoc = useOp('project_context', () => (props.id && prepared() === false ? { projectId: props.id } : null));
  const doc = () => (prepared() ? detailDoc : contextDoc);
  createEffect(() => detailDoc.status, status => { if (status === 503) setPrepared(false); });
  let currentRef: Detail | null = null;

  const apply = (p: Detail) => {
    const id = untrack(() => props.id);
    if (!id || !isAccessCurrent(editorGeneration) || alive.aborted) return;
    try {
      if (JSON.stringify(latest) !== baseline) {
        if (pendingSave?.acknowledged && p.revision > pendingSave.acknowledged.revision) {
          setConflict('Save acknowledged. A newer project revision is available. Review it before saving again.');
        } else if (!pendingSave && (p.revision !== editBase?.revision || null !== editBase?.repoSha)) setConflict('Project definition changed while you were editing. Review your edits before saving; reload cannot discard them.');
        return;
      }
      // The target is freshly authorized before authored input for this actor is inspected.
      draft = createDraftPersistence(authorizedDraftScope({ kind: props.retentionOnly ? 'project-retention' : 'project-editor', id }));
      const saved = restoreEdit();
      if (editBase?.contentSha !== p.contentSha || editBase?.repoSha !== null) setReady(null);
      editBase = saved?.base ?? { content: p.content, revision: p.revision, contentSha: p.contentSha, repoSha: null };
      baseline = JSON.stringify(editBase.content);
      requestId = saved?.requestId ?? crypto.randomUUID();
      pendingSave = saved?.pendingSave ?? null;
      earlierReceipt = saved?.earlierReceipt ?? null;
      setPriorSave(!!pendingSave);
      setError('');
      setBundle(saved?.bundle ?? p.content);
      setRevision(editBase.revision);
      setAccess(p.initialAccess);
      setDefaultRoles(p.defaultRoles ?? {});
      setRoleModes({}); // a loaded revision: every role starts in the mode its saved value has
      setRepoSha(editBase.repoSha);
      setSourceState('');
      setConflict(pendingSave?.acknowledged && p.revision > pendingSave.acknowledged.revision
        ? 'Save acknowledged. A newer project revision is available. Review it before saving again.'
        : saved && !pendingSave && (saved.base.contentSha !== p.contentSha || saved.base.repoSha !== null)
          ? 'Project definition changed while you were editing. Review your edits before saving; reload cannot discard them.' : '');
      setLoaded(true);
    } catch (e) {
      if (!(e instanceof AccessChanged)) setError(e instanceof Error ? e.message : String(e));
    }
  };

  createEffect(
    () => doc().data,
    cur => {
      currentRef = cur;
      if (!cur) return;
      if (saving) { reloadAfterSave = true; return; }
      apply(cur);
    },
  );
  createEffect(
    () => [doc().error, doc().status] as const,
    ([err, status]) => {
      if (!err || status === 503) return;
      if (!saving) setError(err);
    },
  );

  // The latest answer, never the one of the render a save started in (its finally runs this after the save).
  const load = () => {
    const now = currentRef;
    if (now && !saving) apply(now);
    untrack(doc).reload();
  };
  const setting = (key: string, value: unknown) => setBundle(b => ({ ...b, settings: { ...b.settings, [key]: value } }));
  // A cleared identity setting (Auto, Solid) leaves the key out: the project takes the automatic colour and bar.
  const unsetting = (key: string, value: string | null) => setBundle(b => {
    const { [key]: _, ...rest } = b.settings;
    return { ...b, settings: value == null ? rest : { ...rest, [key]: value } };
  });
  const save = async () => {
    if (saving || (props.id && conflict()) ||
        (props.retentionOnly && !pendingSave && invalidRetention()) || (!pendingSave && roleProblem())) return;
    saving = true;
    const id = untrack(() => props.id);
    const curBundle = untrack(bundle), curRev = untrack(revision), curRepoSha = untrack(repoSha);
    // Ordinary reads cannot replace the optimistic base or frozen request during a save (the reads' effect checks saving).
    const generation = accessGeneration();
    const retrying = pendingSave !== null;
    const mutation: PendingSave = pendingSave ?? (id
      ? { name: 'project_update', body: { projectId: id, requestId, baseRevision: curRev, content: curBundle, repoSha: curRepoSha } }
      : { name: 'project_create', body: { id: str(curBundle.settings.id), requestId, content: curBundle } });
    const submitted = mutation.body.content;
    pendingSave = mutation; setPriorSave(true); remember(latest); setBusy(true);
    try {
      const unknown = () => setError('unknown, retrying');
      const p = mutation.name === 'project_update'
        ? await writeOnce(mutation.name, mutation.body, unknown, { signal: alive })
        : await writeOnce(mutation.name, mutation.body, unknown, { signal: alive });
      if (!isAccessCurrent(generation)) return;
      if (typeof p.projectId !== 'string' || typeof p.revision !== 'number' || !Number.isSafeInteger(p.revision) || typeof p.contentSha !== 'string') throw Error('Saved reply has no verifiable project version.');
      mutation.acknowledged = { revision: p.revision, contentSha: p.contentSha };
      remember(latest);
      if (!id) { // created: the editor reopens on the new project and reads and checks it there
        pendingSave = null; setPriorSave(false); requestId = crypto.randomUUID();
        baseline = JSON.stringify(submitted); remember(latest); setError(''); props.onSaved(p.projectId); return;
      }
      const check = await untrack(doc).refresh();
      if (!isAccessCurrent(generation) || alive.aborted) return;
      if (check.revision > p.revision) {
        setConflict('Save acknowledged. A newer project revision is available. Review it before saving again.');
        return;
      }
      if (check.revision !== p.revision || check.contentSha !== p.contentSha) throw Error('Saved version changed; reload before editing.');
      setError(''); pendingSave = null; setPriorSave(false); requestId = crypto.randomUUID();
      earlierReceipt = null;
      baseline = JSON.stringify(check.content);
      if (editBase?.contentSha !== check.contentSha || editBase?.repoSha !== null) setReady(null);
      editBase = { content: check.content, revision: check.revision, contentSha: check.contentSha, repoSha: null };
      if (JSON.stringify(latest) === JSON.stringify(submitted)) setBundle(check.content); else remember(latest);
      setRevision(check.revision); setAccess(check.initialAccess);
      setRepoSha(null); setSourceState('');
      setConflict(''); props.onSaved(p.projectId);
    } catch (e) {
      if (isAccessCurrent(generation) && !alive.aborted) {
        if (mutation.acknowledged) {
          setError('Save acknowledged. Readback is unverified. Retry original save.');
          return;
        }
        if (retrying && e instanceof OpError && (e.status === 403 || e.status === 404)) {
          setError('Previous save is unverified. Retry original save when access is available.');
          return;
        }
        if (e instanceof OpError && [400, 403, 404, 409].includes(e.status)) {
          pendingSave = null; setPriorSave(false); requestId = crypto.randomUUID(); remember(latest);
        }
        if (id && e instanceof OpError && e.status === 409) {
          setConflict('Revision changed. Your draft is still here.');
          untrack(doc).reload();
        } else {
          setError(e instanceof OpError && e.status === 403 ? 'Access denied. Your draft is still here.'
            : e instanceof Error ? e.message : String(e));
        }
      }
    } finally {
      saving = false;
      if (isAccessCurrent(generation) && !alive.aborted) {
        setBusy(false);
        if (reloadAfterSave) { reloadAfterSave = false; load(); }
      }
    }
  };

  const integration = () => {
    const value = bundle().settings.integration;
    return isRec(value) ? value : {};
  };
  const changes = createMemo(() => projectChanges(integration(), recs(bundle().settings.repos)));
  const renderBindings = (kind: 'repos' | 'environments', title: string, keys: string[]) => {
    const items = () => recs(bundle().settings[kind]);
    const change = (i: number, k: string, v: string) => setting(kind, items().map((item, n) => (n === i ? { ...item, [k]: v } : item)));
    return (
      <DetailSection title={title}>
        <Show when={kind === 'repos' && props.repositoriesFirst && !changes().direct}>
          <SwitchField label="Auto-merge" checked={changes().autoMerge}
            description={(changes().request === 'merge request' ? 'Merge request' : 'Pull request') + ' · ' + changes().method}
            onChange={autoMerge => setBundle(b => ({ ...b, settings: {
              ...b.settings, integration: { ...(isRec(b.settings.integration) ? b.settings.integration : {}), autoMerge },
            } }))} />
        </Show>
        <For each={items()} keyed={false}>
          {(item, i) => (
            <div>
              <For each={keys}>
                {k => <TextField
                  label={`${title} ${i + 1} ${{ id: 'ID', remote: 'URL', defaultBranch: 'Default branch', connection: 'Git connection', hostId: 'Host', checkoutPath: 'Checkout path', repo: 'Repository' }[k] ?? k}`}
                  value={str(item()[k])} onChange={v => change(i, k, v)} />}
              </For>
              <Button label={`Remove ${title} ${i + 1}`} icon="x" onClick={() => setting(kind, items().filter((_, n) => n !== i))} />
            </div>
          )}
        </For>
        <Button
          label={`Add ${title}`}
          icon="plus"
          onClick={() => setting(kind, [...items(), kind === 'repos' ? { id: 'repo-' + (items().length + 1), remote: '', forge: 'github', defaultBranch: 'main' } : { hostId: '', checkoutPath: '' }])}
        />
      </DetailSection>
    );
  };

  // Agent roles (docs/designs/fleet-pm-agent.md §4a): each role is the system default, the project's own profile or blocked
  // ("none"). The draft keeps the profiles in the bundle and each role's mode in roleModes, explicit state that only a
  // mode pick changes (project-roles-state.ts): clearing the profile or typing "none" never changes the mode.
  const ownRoles = createMemo<RoleAssignments>(() => (isRec(bundle().settings.roles)
    ? Object.fromEntries(Object.entries(bundle().settings.roles as Record<string, unknown>).map(([role, profile]) => [role, str(profile)]))
    : {}));
  const pickRole = (role: string, mode: RoleMode) => {
    const next = pickRoleMode(ownRoles(), roleModes(), role, mode);
    setRoleModes(next.modes);
    setting('roles', next.own);
  };
  const roleProblem = () => roleDraftProblem(ownRoles(), roleModes());
  const roleFields = () => (
    <ProjectRoleEditor defaults={defaultRoles()} own={ownRoles()} modes={roleModes()} onMode={pickRole}
      onProfile={(role, profile) => { const next = editRoleProfile(ownRoles(), roleModes(), role, profile); setRoleModes(next.modes); setting('roles', next.own); }} />
  );

  const editedRules = createMemo(() => retentionRules(bundle().settings.artifact_rules));
  const updateRule = (index: number, change: Record<string, unknown>) => setting('artifact_rules', editedRules().map((item, i) =>
    i === index && isRec(item) ? { ...item, ...change } : item));
  const invalidRetention = () => editedRules().some(rule => !isRec(rule)
    || !Number.isSafeInteger(rule.older_than_days) || Number(rule.older_than_days) < 0
    || (rule.action === 'delete' && rule.to !== undefined)
    || (rule.action === 'move' && (!recsOfStrings(rule.to).length || recsOfStrings(rule.to).some(host => !host.trim() || host !== host.trim()))));
  const visual = createMemo(() => visualAcceptance(bundle().settings));
  const setVisual = (key: 'visualAcceptance' | 'visualConditions', value: string) => {
    const integration = latest.settings.integration;
    // Conditions left empty return to the default with the choice: a person's project hides the field.
    const empty = key === 'visualAcceptance' && !visual().conditions.trim() ? { visualConditions: undefined } : {};
    setting('integration', { ...(isRec(integration) ? integration : {}), ...empty, [key]: value });
  };
  const saveDisabled = () => {
    if (props.id && conflict()) return 'Review the current saved revision';
    if (priorSave()) return;
    if (roleProblem()) return roleProblem();
    if (!visual().conditions.trim()) return 'Write the conditions for accepting a visible result';
    if (!props.retentionOnly) return;
    if (invalidRetention()) return 'Complete the retention rule fields';
  };
  const recsOfStrings = (value: unknown) => Array.isArray(value) ? value.filter((name): name is string => typeof name === 'string') : [];
  const freshConflictBase = () => {
    const current = doc();
    const saved = current.data;
    const changed = saved && (saved.revision !== revision() || null !== repoSha());
    return conflict() && changed && !current.error && !current.stale && current.state === 'current' ? saved : null;
  };
  const conflictBaseContent = () => pendingSave?.acknowledged ? pendingSave.body.content : editBase?.content;
  const reconcile = (saved: Detail, useDraft: boolean) => {
    const base = conflictBaseContent();
    const lists = { fields: new Set<string>(), useDraft };
    const value = base ? rebaseProjectBundle(base, bundle(), saved.content, lists) : saved.content;
    return { value, fields: [...lists.fields] };
  };
  const rebaseEdit = (saved: Detail, useDraft = false) => {
    if (!editBase) return;
    const content: Bundle = saved.content;
    // Acknowledged input is already saved. Carry forward only changes made since that submission.
    const next = reconcile(saved, useDraft).value;
    baseline = JSON.stringify(content);
    editBase = { content, revision: saved.revision, contentSha: saved.contentSha, repoSha: null };
    setRevision(saved.revision);
    setRepoSha(editBase.repoSha);
    requestId = crypto.randomUUID();
    if (pendingSave?.acknowledged) earlierReceipt = { ...pendingSave.acknowledged, requestId: pendingSave.body.requestId };
    pendingSave = null;
    setPriorSave(false);
    setBundle(next);
    setConflict('');
    setError('');
  };

  const conflictRecovery = () => (
      <Show when={freshConflictBase()} keyed>{saved => {
        const conflictingLists = createMemo(() => reconcile(saved, false).fields);
        const sourceMissing = () => null !== repoSha() && !saved.repositorySource ? 'Repository source unavailable' : undefined;
        return <DetailSection title={props.retentionOnly ? 'Current saved rules' : 'Current saved project'}>
          <Show when={props.retentionOnly} fallback={<p>Fleet reapplies your edited fields to this revision. Review the result before saving.</p>}>
            <For each={retentionRules((saved.content as Bundle).settings.artifact_rules)} fallback={<Empty text="No saved retention rules." />}>
              {rule => <p>{retentionRuleLabel(rule)}</p>}
            </For>
          </Show>
          <KvRow label="Saved Fleet revision" value={String(saved.revision)} />
          <Show when={null !== repoSha()}>
            <Show when={saved.repositorySource} fallback={<p role="status">Repository source changed. The recorded file is unavailable.</p>}>
              <Disclosure summary="Inspect changed repository source">
                <CodeEditor label="Recorded repository source" value={saved.repositorySource!} onChange={() => undefined}
                  disabledReason="Repository snapshot" />
              </Disclosure>
            </Show>
          </Show>
          <Show when={conflictingLists().length > 0} fallback={
            <Button label={props.retentionOnly ? 'Keep draft rules and use this revision' : 'Keep my edits and use this revision'}
              disabledReason={sourceMissing()} onClick={() => rebaseEdit(saved)} />
          }>
            <p>Both versions changed an ordered list. Choose which list to keep before saving.</p>
            <Show when={!props.retentionOnly}>
              <Disclosure summary="Inspect current saved lists">
                <CodeEditor label="Current saved lists" value={JSON.stringify(Object.fromEntries(conflictingLists().map(key => [key, (saved.content as Bundle).settings[key]])), null, 2)}
                  onChange={() => undefined} disabledReason="Saved project settings" />
              </Disclosure>
            </Show>
            <div class="row">
              <Button label={props.retentionOnly ? 'Keep current saved rules' : 'Keep current saved lists'}
                disabledReason={sourceMissing()} onClick={() => rebaseEdit(saved)} />
              <Button label={props.retentionOnly ? 'Replace current rules with draft' : 'Replace current lists with draft'}
                disabledReason={sourceMissing()} onClick={() => rebaseEdit(saved, true)} />
            </div>
          </Show>
        </DetailSection>;
      }}</Show>
  );

  const retentionFields = () => (
    <DetailSection title="Result retention">
      <p class="muted">Fleet saves each rule for separate store confirmation before it can apply.</p>
      {conflictRecovery()}
      <For each={editedRules()} keyed={false}>{(item, index) => {
        const rule = () => isRec(item()) ? item() as Record<string, unknown> : {};
        const number = () => index + 1;
        return <fieldset>
          <legend>Rule {number()}</legend>
          <Choice label={`Rule ${number()} scope`} value={str(rule().scope)}
            options={[{ id: 'prod', label: 'Project' }, { id: 'lab', label: 'Lab' }]} onChange={scope => updateRule(index, { scope })} />
          <Choice label={`Rule ${number()} action`} value={str(rule().action)}
            options={[{ id: 'delete', label: 'Delete' }, { id: 'move', label: 'Move' }]}
            onChange={action => updateRule(index, { action, to: action === 'delete' ? undefined : rule().to })} />
          <TextField label={`Days before rule ${number()} applies`} value={String(rule().older_than_days ?? '')} onChange={value =>
            updateRule(index, { older_than_days: /^\d+$/.test(value) ? Number(value) : value })} />
          <Show when={rule().action === 'move'}>
            <TextField label={`Rule ${number()} destination hosts`} help="Separate host names with commas."
              value={recsOfStrings(rule().to).join(',')} onChange={value => updateRule(index, { to: value.split(',') })} />
          </Show>
          <Button label={`Remove rule ${number()}`} icon="x" onClick={() => setting('artifact_rules', editedRules().filter((_, i) => i !== index))} />
        </fieldset>;
      }}</For>
      <Button label="Add retention rule" icon="plus" onClick={() => setting('artifact_rules', [...editedRules(), { scope: 'prod', action: 'delete', older_than_days: '' }])} />
    </DetailSection>
  );

  return (
    <Switch
      fallback={
        <article class={props.retentionOnly || props.rolesOnly ? 'detail configuration-pane' : 'detail'} data-ui="detail" tabindex={-1}
          aria-label={props.rolesOnly ? 'Edit agent roles' : undefined} ref={el => { if (props.rolesOnly) focusOnMount(el); }}>
          <header class="detail-h">
            <Show when={props.onClose}><Button label="Close" icon="x" iconOnly onClick={props.onClose!} /></Show>
            <Show when={!props.embedded}><h2 class="detail-title">{props.id ? str(bundle().settings.name) : 'Create project'}</h2></Show>
            <span class="grow" />
            <Button label={priorSave() && !busy() ? 'Retry original save' : props.rolesOnly ? 'Save roles' : 'Save project'} icon="save" busy={busy()} disabledReason={saveDisabled()} onClick={save} />
            <Show when={props.id && !props.rolesOnly}>
              <Button
                label={conflict() ? 'Discard edits and reload' : 'Reload project'}
                icon="rotate-cw"
                onClick={() => {
                  if (conflict()) {
                    pendingSave = null; setPriorSave(false);
                    try { draft?.write(''); } catch (e) { if (e instanceof AccessChanged) return; /* cleared in authorized memory before optional persistence */ }
                    baseline = JSON.stringify(latest);
                  }
                  load();
                }}
              />
            </Show>
          </header>
          <StatusLine>{conflict() || error() || (priorSave() && !busy() ? 'Previous save has no verified readback. Retry original save keeps its request identity and original body; newer edits remain local.' : '')}</StatusLine>
          <Show when={!props.rolesOnly} fallback={<>{conflictRecovery()}{roleFields()}</>}><Show when={!props.retentionOnly} fallback={retentionFields()}>
          {conflictRecovery()}
          <Show when={sourceState() === 'repository-changed'}>
            <p>Source configuration changed. Saving keeps this edited project version.</p>
          </Show>
          <Show when={props.repositoriesFirst}>
            {renderBindings('repos', 'Repository', ['id', 'remote', 'defaultBranch', 'connection'])}
          </Show>
          <Show when={props.id} keyed>
            {pid => (
              <DetailSection title="Readiness">
                <Button label="Check readiness" icon="circle-check" onClick={() => op('project_readiness', { projectId: pid }).then(setReady, e => setError(e.message))} />
                <Show when={ready()} keyed>
                  {r => (
                    <Show when={r.hosts.length > 0} fallback={<Empty text="No environment is configured." />}>
                      <For each={r.hosts}>
                        {h => (
                          <Show
                            when={h.executionId}
                            keyed
                            fallback={<KvRow icon="panels-top-left" label={h.hostId ?? 'Environment'} value="Unavailable" meta={h.problem ?? 'Readiness check unavailable'} />}
                          >
                            {exId => <ReadinessResult hostId={h.hostId} executionId={exId} />}
                          </Show>
                        )}
                      </For>
                    </Show>
                  )}
                </Show>
                <Button label="Open PM conversation" icon="messages-square" onClick={() => go('/conversations/new?in=' + encodeURIComponent(pid) + '&role=pm')} />
              </DetailSection>
            )}
          </Show>
          <Show when={props.id && props.renderWork}>{props.renderWork!(props.id!, doc().data)}</Show>
          <Show when={props.id && prepared()}>
            <DetailSection title="Project resources">
              <PreparedProjectResources projectId={props.id!} summary={summary} onOpen={setBreakdown} />
            </DetailSection>
          </Show>
          <DetailSection title="Context">
            <Show when={!props.id}><TextField label="Project ID" value={str(bundle().settings.id)} onChange={v => setting('id', v)} /></Show>
            <TextField label="Name" value={str(bundle().settings.name)} onChange={v => setting('name', v)} />
            <TextField label="Description" value={str(bundle().settings.description)} onChange={v => setting('description', v)} />
            <TextField label="Domain" value={str(bundle().settings.domain)} onChange={v => setting('domain', v)} />
            <KvRow label="Colour" value={<IdentityPicker code={props.code ?? ''} auto={props.autoColor}
              color={str(bundle().settings.color)} pattern={str(bundle().settings.pattern)}
              onColor={c => unsetting('color', c)} onPattern={x => unsetting('pattern', x)} />} />
            <For each={bundle().contextFiles} keyed={file => file.path}>
              {(f, i) => (
                <Disclosure summary={f().path} summaryClass="muted">
                  <CodeEditor
                    label={`Project context ${f().path}`}
                    value={f().text}
                    onChange={text => setBundle(b => ({ ...b, contextFiles: b.contextFiles.map((old, n) => (i() === n ? { ...old, text } : old)) }))}
                  />
                </Disclosure>
              )}
            </For>
            <KvRow icon="folder-open" label="Saved version" value={revision() ? String(revision()) : 'Not saved'} />
          </DetailSection>
          <Show when={!props.repositoriesFirst}>
            {renderBindings('repos', 'Repository', ['id', 'remote', 'defaultBranch', 'connection'])}
          </Show>
          <DetailSection title="Visible results">
            <KvRow label="Accepted by" value={<Choice label="Accepted by" value={visual().person ? 'person' : 'agent'}
              options={[{ id: 'agent', label: 'Another agent' }, { id: 'person', label: 'A person' }]} onChange={id => setVisual('visualAcceptance', id)} />} />
            <Show when={!visual().person}>
              <TextField label="Conditions" multiline value={visual().conditions} onChange={v => setVisual('visualConditions', v)}
                help="The agent reads this text before it accepts." />
            </Show>
            <p class="muted">{visualAcceptanceScope(visual().person)}</p>
          </DetailSection>
          {renderBindings('environments', 'Environment', ['hostId', 'checkoutPath', 'repo'])}
          {roleFields()}
          <Show when={access()} keyed>
            {acc => (
              <DetailSection title="Initial access">
                <KvRow icon="folder-open" label="Initial member" value={acc.member ?? 'None'} />
                <KvRow icon="folder-open" label="State" value={!acc.member ? 'None' : acc.revoked ? 'Revoked' : 'Active'} />
                <Show when={acc.member && !acc.revoked && props.id}>
                  <Button
                    label="Revoke initial access"
                    icon="shield"
                    onClick={() => op('project_initial_access_revoke', { projectId: props.id!, baseAccessVersion: acc.version }).then(load, e => setError(e.message))}
                  />
                </Show>
                <p>Separate explicit grants and full administrator access remain effective.</p>
              </DetailSection>
            )}
          </Show>
          </Show></Show>
        </article>
      }
    >
      <Match when={!loaded()}>
        <article class={props.retentionOnly ? 'detail configuration-pane' : 'detail'} data-ui="detail" tabindex={-1}>
          <header class="detail-h"><Show when={props.onClose}><Button label="Close" icon="x" iconOnly onClick={props.onClose!} /></Show></header>
          <Show when={error()} fallback={<Skeleton rows={6} />}>
            {err => <ErrorBanner text={err()} onRetry={load} />}
          </Show>
        </article>
      </Match>
      <Match when={props.id && prepared() && breakdown()}>
        <PreparedProjectResources projectId={props.id!} summary={summary} category={breakdown()!} onClose={() => setBreakdown(null)} />
      </Match>
    </Switch>
  );
}

function ReadinessResult(props: { hostId: string; executionId: string }) {
  const result = useOp('execution_status', () => ({ executionId: props.executionId }));
  const latest = createMemo(() => {
    const last = result.data?.readiness?.at(-1);
    return isRec(last) ? last : null;
  });
  const checks = createMemo(() => recs(latest()?.checks));
  return (
    <>
      <KvRow
        icon="panels-top-left"
        label={props.hostId}
        value={result.error ? 'Observation unavailable' : latest() ? (latest()!.ok === true ? 'Ready' : 'Not ready') : result.data?.state ?? 'Check requested'}
        meta={result.error ?? (latest() ? undefined : 'Awaiting readiness result')}
      />
      <For each={checks()}>
        {check => (
          <KvRow
            icon="circle-check"
            label={str(check.check)}
            value={str(check.status)}
            meta={[str(check.target), str(check.reason)].filter(Boolean).join(' · ')}
          />
        )}
      </For>
    </>
  );
}
