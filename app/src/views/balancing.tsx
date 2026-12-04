import { createMemo, createSignal, For, onCleanup, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  ActionMenu, Button, Choice, CostFigures, DetailSection, Empty, ErrorBanner, Icon, ReflowRow, ReflowTable,
  ShareBar, Skeleton, TextField, clearDraft, count, createDraft, timeOf, utcClock, zonedTime, type DataTone, type IconName, type SharePart,
} from '../../../packages/ui/src/index.ts';
import type {
  BalanceChange, BalanceHost, BalancePreview, BalanceRoute, BalanceSetReply, BalanceSetRequest,
  BalanceViewReply, BalanceWindow,
} from '../../../contracts/generated/ops-people.ts';
import { op, unknownOutcome } from '../api.ts';
import { hasWorkOrigin, useLocation, useSearch } from '../router.ts';
import { capturePane, restorePane, type PaneSnapshot } from '../route-return.ts';
import { WorkReturn } from '../work-return.tsx';
import { useOp, useView } from '../store.ts';
import { balanceSummary } from './balancing-summary.tsx';

const stack = { display: 'grid', gap: 'var(--space-3)', 'align-content': 'start', 'min-inline-size': '0' };
const bar = { display: 'flex', 'flex-wrap': 'wrap', 'justify-content': 'space-between', gap: 'var(--space-2)', 'align-items': 'center' };
const box = { padding: 'var(--space-3)', border: '1px solid var(--line)', 'border-radius': 'var(--radius-lg)' };
const columns = { display: 'flex', 'flex-wrap': 'wrap', gap: 'var(--space-4)', 'align-items': 'start' };
const windows = [{ id: 'now', label: 'Now' }, { id: '24h', label: '24h' }, { id: '7d', label: '7d' }] as const;
const tones: DataTone[] = ['d1', 'd2', 'd3'];
const time = (value: number | string | null) => {
  const ms = timeOf(value);
  return ms && Number.isFinite(new Date(ms).getTime()) ? utcClock(ms) : 'Unknown time';
};
const stamp = (ms: number) => zonedTime(ms, 'UTC');
const titleCase = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);
const runPath = (id: string) => '/executions/' + encodeURIComponent(id);
const ids = (value: string) => [...new Set(value.split(',').map(x => x.trim()).filter(Boolean))];
const percentUsed = (free: number | null, total: number | null) =>
  free == null || total == null || total <= 0 ? 'unknown' : `${Math.round(100 * (total - free) / total)}%`;
const draftFields = ['cap', 'hosts', 'accounts', 'projects', 'expiry', 'reason'] as const;
const draftKey = (request: BalanceSetRequest, field: typeof draftFields[number]) =>
  ['balance', request.item.kind, request.item.id, request.field, field].join(':');
const intakeValues = ['in', 'out', 'spare'] as const;
const preferenceActions = ['prefer', 'default', 'avoid'] as const;

type EditAction = { label: string; request: BalanceSetRequest };
type Edit = EditAction & { name: string; opener?: HTMLElement; snapshot?: PaneSnapshot };
type Receipt = { changeId: string; name: string; preview: BalancePreview[] };
type Activate = (action: EditAction, name: string, opener?: HTMLElement) => void;

function actions(item: BalanceSetRequest['item'], field: BalanceSetRequest['field'], values: readonly BalanceSetRequest['value'][]): EditAction[] {
  return values.map(value => ({ label: titleCase(String(value)), request: { item, field, value } }));
}

function Change(p: { change: BalanceChange; label: string }) {
  return <Show when={p.change.setAt != null || p.change.until != null || p.change.reason}>
    <p>{p.label}
      {p.change.setBy && ` · ${p.change.setBy}`}
      {p.change.setAt != null && ` · ${stamp(p.change.setAt)}`}
      {p.change.until != null && ` · Until ${stamp(p.change.until)}`}
      {p.change.reason && ` · ${p.change.reason}`}
    </p>
  </Show>;
}

function ResourceRow(p: {
  name: string; icon: IconName; state: string; tone?: string; summary: JSX.Element; detail: JSX.Element;
  selected: boolean; related: boolean; onOpen: () => void; actions?: EditAction[]; editable: boolean; onEdit: Activate;
}) {
  let trigger: HTMLSpanElement | undefined;
  return <ReflowRow name={p.name} lead={<Icon name={p.related ? 'link' : p.icon} label={p.related ? 'Related to selection' : undefined} />}
    selected={p.selected} onOpen={p.onOpen} detail={p.detail} cells={[
      { part: 'state', el: <strong class={p.tone ? `t-${p.tone}` : undefined} style={{ color: p.tone ? 'var(--tone-fg)' : undefined }}>{p.state}</strong> },
      { part: 'meta', el: p.summary },
      { part: 'time', el: <Show when={p.actions?.length}><span ref={el => { trigger = el; }} onClick={e => e.stopPropagation()}>
        <ActionMenu label={`Change ${p.name}`} disabledReason={p.editable ? undefined : 'Balance observation unavailable'} items={p.actions!.map(action => ({
          label: action.label, icon: 'sliders-horizontal', onClick: () => p.onEdit(action, p.name, trigger?.querySelector('button') ?? undefined),
        }))} />
      </span></Show> },
    ]} />;
}

function Resources(p: { title: string; children: JSX.Element }) {
  return <DetailSection title={p.title}><ReflowTable label={p.title}
    head={['Resource', 'State', 'Effective placement', '']} cols="minmax(8rem, 1fr) minmax(4rem, auto) minmax(0, 2fr) auto">
    {p.children}
  </ReflowTable></DetailSection>;
}

function HostSlots(p: {
  host: BalanceHost; projectName: (id: string) => string; scoped: boolean;
  selected: string | undefined; select: (key: string) => void; inspect: (task: string, opener: HTMLElement) => void;
}) {
  const allocation = createMemo(() => {
    const parts: SharePart[] = p.host.work.flatMap((row, i) => {
      if (!row.running.length) return [];
      const key = row.projectId ? 'project:' + row.projectId : 'run:' + row.running[0];
      return [{
        label: row.taskCode ?? (row.projectId ? p.projectName(row.projectId) : 'Outside projects'),
        v: row.running.length, tone: tones[i % tones.length], pressed: row.taskCode ? undefined : () => p.selected === key,
        onSelect: opener => row.taskCode ? p.inspect(row.taskCode, opener) : p.select(key),
      }];
    });
    const remaining = p.host.slots == null ? 0 : Math.max(0, p.host.slots - p.host.running);
    if (!p.scoped && remaining > 0) parts.push({ label: 'Remaining slots', v: remaining, tone: 'd4' });
    return parts;
  });
  return <>
    <div>{p.host.running} {p.scoped ? 'project slots occupied' : `of ${p.host.slots ?? 'unknown'} slots occupied`} · Cap {p.host.cap ?? 'automatic'}</div>
    <div>CPU load {p.host.load.load1 ?? 'unknown'} / {p.host.load.cpus ?? 'unknown'} cores · RAM {percentUsed(p.host.load.memFree, p.host.load.memTotal)} · Disk {percentUsed(p.host.load.diskFree, p.host.load.diskTotal)}</div>
    <Show when={allocation().length}><ShareBar label={`Slot allocation on ${p.host.id}`} parts={allocation()} value={String} partial={p.host.slots == null || p.scoped} /></Show>
  </>;
}

function Preview(p: { rows: BalancePreview[] }) {
  const route = (r?: BalanceRoute | null) => r ? [r.hostId, r.subscriptionId, r.harness, r.model, r.effort].filter(Boolean).join(' · ') || 'Route unknown' : 'Waiting';
  return <>
    <p>{p.rows.length ? `${p.rows.length} queued runs would change placement.` : 'No visible queued runs change placement.'} Running work stays assigned.</p>
    <For each={p.rows}>{row => <p><a href={runPath(row.executionId)}>Run</a> · {route(row.before)} → {route(row.after)}{row.reason && ` · ${row.reason}`}</p>}</For>
  </>;
}

function ReviewChange(p: {
  edit: Edit; busy: boolean; current: boolean; error: string | undefined; preview: { request: BalanceSetRequest; reply: BalanceSetReply } | undefined;
  onPreview: (request: BalanceSetRequest) => void; onApply: () => void; onCancel: () => void; editor: (el: HTMLElement) => void;
}) {
  const request = p.edit.request;
  const initial = request.value && typeof request.value === 'object' ? request.value : undefined;
  const initialOnly = initial && !('projects' in initial) ? initial : undefined;
  const [cap, setCap] = createDraft(draftKey(request, 'cap'), request.field === 'cap' ? String(request.value ?? '') : '');
  const [hosts, setHosts] = createDraft(draftKey(request, 'hosts'), initialOnly?.hosts?.join(', ') ?? '');
  const [accounts, setAccounts] = createDraft(draftKey(request, 'accounts'), initialOnly?.subscriptions?.join(', ') ?? '');
  const [projects, setProjects] = createDraft(draftKey(request, 'projects'), initial && 'projects' in initial ? initial.projects.join(', ') : '');
  const fixedExpiry = request.until != null;
  const [expiry, setExpiry] = createDraft(draftKey(request, 'expiry'));
  const [reason, setReason] = createDraft(draftKey(request, 'reason'));
  const [validation, setValidation] = createSignal<string>();
  function preview() {
    const at = expiry().trim();
    const parsed = at ? Date.parse(at + ':00Z') : undefined;
    const value = request.field === 'cap' ? (cap().trim() ? Number(cap()) : null)
      : request.field === 'only' ? { hosts: ids(hosts()), subscriptions: ids(accounts()) }
        : request.field === 'take' ? { projects: ids(projects()) } : request.value;
    if (request.field === 'cap' && value !== null && (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 1)) {
      setValidation('Enter a positive whole number or leave the cap blank.');
      return;
    }
    if (at && (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}$/.test(at) || !Number.isFinite(parsed) || new Date(parsed!).toISOString().slice(0, 16) !== at)) {
      setValidation('Enter the expiry as YYYY-MM-DDTHH:mm in UTC.');
      return;
    }
    setValidation(undefined);
    p.onPreview({ ...request, value, until: request.until ?? parsed, reason: reason().trim() || undefined });
  }
  const previewUntil = () => {
    const staged = p.preview;
    const until = staged?.reply.setting?.until ?? staged?.request.until;
    return typeof until === 'number' ? until : undefined;
  };
  function settingText(value: BalanceSetRequest['value'] | undefined) {
    if (value == null) return request.field === 'cap' ? 'Cap · Automatic' : undefined;
    if (typeof value !== 'object') return titleCase(request.field) + ' · ' + titleCase(String(value));
    if ('projects' in value) return 'Take rule · ' + (value.projects.join(', ') || 'No projects');
    return `Hosts · ${value.hosts?.join(', ') || 'Any eligible host'} · Accounts · ${value.subscriptions?.join(', ') || 'Any eligible account'}`;
  }
  return <section aria-label="Review routing change" tabindex={-1} style={box} ref={p.editor}>
    <DetailSection title={`${p.edit.label} · ${p.edit.name}`}>
      <Show when={p.preview} fallback={<>
        <Show when={request.field === 'cap'}><TextField label="Concurrent runs" type="number" value={cap()} onChange={setCap} help="Leave blank for automatic capacity." /></Show>
        <Show when={request.field === 'only'}>
          <TextField label="Allowed host IDs" value={hosts()} onChange={setHosts} help="Comma-separated. Leave blank to allow any eligible host." />
          <TextField label="Allowed account IDs" value={accounts()} onChange={setAccounts} help="Comma-separated. Leave blank to allow any eligible account." />
        </Show>
        <Show when={request.field === 'take'}><TextField label="Projects allowed to take this account" value={projects()} onChange={setProjects} help="Comma-separated project IDs. Leave blank to clear the take rule." /></Show>
        <Show when={!fixedExpiry}><TextField label="Until (UTC, optional)" value={expiry()} onChange={setExpiry} help="YYYY-MM-DDTHH:mm" /></Show>
        <TextField label="Reason (optional)" value={reason()} onChange={setReason} />
      </>}>
        {result => <>
          <p>{settingText(result().reply.value ?? result().request.value)}</p>
          <Show when={previewUntil()}>{until => <p>Until {stamp(until())}</p>}</Show>
          <Preview rows={result().reply.preview} />
        </>}
      </Show>
      <Show when={validation() || p.error}>{msg => <ErrorBanner text={msg()} />}</Show>
      <div style={bar}>
        <Show when={p.preview} fallback={<Button label="Preview change" kind="primary" busy={p.busy} disabledReason={p.current ? undefined : 'Balance observation unavailable'} onClick={preview} />}>
          <Button label="Apply change" kind="primary" busy={p.busy} disabledReason={p.current ? undefined : 'Balance observation unavailable'} onClick={p.onApply} />
        </Show>
        <Button label="Cancel" kind="quiet" disabledReason={p.busy ? 'Request in progress' : undefined} onClick={p.onCancel} />
      </div>
    </DetailSection>
  </section>;
}

export function Balancing() {
  const [, go] = useLocation();
  const search = useSearch();
  const project = () => new URLSearchParams(search()).get('project') || undefined;
  const [window, setWindow] = createSignal<BalanceWindow>('24h');
  const read = useView('balance_view', () => ({ project: project(), window: window() }), { quiet: 5000 });
  const projects = useOp('project_list', {});
  const projectName = (id: string) => {
    const name = projects.data?.projects.find(p => p.id === id)?.name;
    return typeof name === 'string' ? name : id;
  };
  const [selected, setSelected] = createSignal<string>();
  const [edit, setEdit] = createSignal<Edit>();
  const [preview, setPreview] = createSignal<{ request: BalanceSetRequest; reply: BalanceSetReply }>();
  const [receipt, setReceipt] = createSignal<Receipt>();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal<string>();
  const [notice, setNotice] = createSignal('');
  let editor: HTMLElement | undefined;
  let page: HTMLElement | undefined;
  let stopRestore: (() => void) | undefined;
  onCleanup(() => stopRestore?.());
  const current = () => !!read.data && read.state === 'current' && !read.stale && !read.error;
  const select = (key: string) => setSelected(selected() === key ? undefined : key);
  const names = createMemo(() => new Map(read.data?.subscriptions.flatMap(s => s.accountIds.map(id => [id, s.name ?? s.id] as const))));
  const nameOf = (id: string) => names().get(id) ?? id;
  const workRelated = (data: BalanceViewReply, resource: string, runs: string[] = [], projects: string[] = [], hosts: string[] = [], accounts: string[] = []) => {
    const key = selected();
    if (!key || key === resource) return false;
    if (runs.some(id => key === 'run:' + id || key.startsWith('pick:' + id + ':')) || projects.some(id => key === 'project:' + id) || hosts.some(id => key === 'host:' + id) || accounts.some(id => key === 'account:' + id)) return true;
    const selectedHost = data.hosts.find(h => key === 'host:' + h.id);
    if (selectedHost?.work.some(w => (w.projectId != null && projects.includes(w.projectId)) || [...w.running, ...w.queued].some(id => runs.includes(id)))) return true;
    const selectedAccount = data.subscriptions.find(a => key === 'account:' + a.id);
    if (selectedAccount && (accounts.some(id => selectedAccount.accountIds.includes(id)) || hosts.some(id => selectedAccount.logins.some(l => l.hostId === id)))) return true;
    const selectedProject = data.projects.find(p => key === 'project:' + p.id);
    return !!selectedProject && (hosts.some(id => selectedProject.hostIds.includes(id)) || accounts.some(id => selectedProject.subscriptionIds.includes(id)));
  };
  const openRoute = (path: string, opener?: HTMLElement) => go(path, { retainSource: true, opener });

  function begin(action: EditAction, name: string, opener?: HTMLElement) {
    if (!current() || busy()) return;
    setError(undefined);
    setPreview(undefined);
    stopRestore?.();
    setEdit({ ...action, name, opener, snapshot: capturePane(opener) });
    requestAnimationFrame(() => editor?.focus());
  }

  function close() {
    const draft = edit();
    setEdit(undefined);
    setPreview(undefined);
    setError(undefined);
    if (!draft) return;
    for (const field of draftFields) clearDraft(draftKey(draft.request, field));
    requestAnimationFrame(() => {
      const pane = page?.closest<HTMLElement>('.work-route');
      if (pane && draft.snapshot) stopRestore = restorePane(pane, draft.snapshot, draft.opener);
      else page?.focus({ preventScroll: true });
    });
  }

  async function check(request: BalanceSetRequest) {
    if (busy() || !current()) return;
    setBusy(true);
    setError(undefined);
    try {
      const reply = await op('balance_set', { ...request, dryRun: true });
      setPreview({ request, reply });
      requestAnimationFrame(() => editor?.focus({ preventScroll: true }));
    } catch (error) {
      setError(error instanceof Error ? error.message : 'Preview failed.');
    } finally {
      setBusy(false);
    }
  }

  async function apply() {
    const draft = edit(), staged = preview();
    if (!draft || !staged || busy() || !current()) return;
    setBusy(true);
    setError(undefined);
    let applied = false;
    try {
      const saved = await op('balance_set', staged.request);
      if (saved.changeId) setReceipt({ changeId: saved.changeId, name: draft.name, preview: saved.preview });
      setNotice(saved.changeId ? `Saved change for ${draft.name}.` : `No change for ${draft.name}.`);
      applied = true;
    } catch (error) {
      setPreview(undefined);
      setError(unknownOutcome(error) ? 'Apply outcome unknown. Check the current setting before previewing again.' : error instanceof Error ? error.message : 'Apply failed.');
    } finally {
      if (applied) {
        // Restore after the affected resource row has received the new observation.
        await read.refresh().catch(() => {});
        setBusy(false);
        close();
      } else {
        read.reload();
        setBusy(false);
      }
    }
  }

  async function undo() {
    const saved = receipt();
    if (!saved || busy() || !current()) return;
    setBusy(true);
    setError(undefined);
    try {
      await op('balance_undo', { change: saved.changeId });
      setReceipt(undefined);
      setNotice(`Restored the previous setting for ${saved.name}.`);
    } catch (error) {
      setError(unknownOutcome(error) ? 'Undo outcome unknown. Check the current setting before retrying.' : error instanceof Error ? error.message : 'Undo failed.');
    } finally {
      read.reload();
      setBusy(false);
    }
  }

  return <article ref={el => { page = el; }} class="detail live" data-ui="balancing" aria-label="Balancing" tabindex={-1} style={stack}>
    <header style={bar}>
      <div><h1 style={{ margin: 0 }}>Balancing</h1>
        <Show when={project()}>{id => <p class="muted" style={{ margin: 0 }}>{projectName(id())}</p>}</Show>
        <p class="muted" role="status" style={{ margin: 0 }}>{current() && read.data ? balanceSummary(read.data) : 'Current placement unknown'}</p>
      </div>
      <nav aria-label="Related Fleet pages" style={bar}>
        <Show when={hasWorkOrigin()}><WorkReturn parent="/system" close={false} /></Show>
        <Button label="Live" kind="quiet" onClick={e => openRoute('/live', e.currentTarget as HTMLElement)} />
        <Button label="Spend" kind="quiet" onClick={e => openRoute('/spend', e.currentTarget as HTMLElement)} />
      </nav>
    </header>
    <section aria-label="Placement and window" style={{ ...bar, ...box }}>
      <div><strong>Placement order</strong>
        <For each={read.data?.placementOrder} fallback={<p class="muted" style={{ margin: 0 }}>Current order unknown</p>}>{line => <p class="muted" style={{ margin: 0 }}>{line}</p>}</For>
      </div>
      <Choice label="Observation window" options={[...windows]} value={window()}
        onChange={id => { const next = windows.find(w => w.id === id); if (next && !edit() && !busy()) setWindow(next.id); }} />
      <Button label="Undo last change" icon="rotate-ccw" kind="quiet" busy={busy() && !edit()}
        disabledReason={!receipt() ? 'No change to undo' : !current() || edit() ? 'Finish the current review or refresh Balancing' : undefined} onClick={undo} />
      <Show when={selected()}><Button label="Clear highlight" kind="quiet" onClick={() => setSelected(undefined)} /></Show>
    </section>
    <Show when={read.error}><ErrorBanner text={`Balancing could not be refreshed. ${read.error}`} onRetry={read.reload} /></Show>
    <Show when={!read.data && !read.error}><Skeleton rows={6} /></Show>
    <Show when={read.data}>{source => {
      const data = source;
      return <>
        <Show when={current()} fallback={<p class="muted" role="status">Showing the last observation. Current routing and measurements are unknown.</p>}>
          <For each={data().suggestions}>{s => <section aria-label="Unused quota" style={{ ...box, ...bar }}>
            <div><strong class="t-attention" style={{ color: 'var(--tone-fg)' }}>Unused quota expected</strong>
              <p class="muted" style={{ margin: 0 }}>{nameOf(s.subscriptionId)} · {s.expectedUnused.toFixed(1)} percentage points at {stamp(s.until)} · {s.queuedAffected} eligible queued runs</p>
            </div>
            <Show when={data().subscriptions.some(a => a.canEdit && a.accountIds.includes(s.subscriptionId))}>
              <Button label="Prefer until reset" onClick={e => begin({
                label: 'Prefer until reset', request: { item: { kind: 'subscription', id: s.subscriptionId }, field: 'preference', value: 'prefer', until: s.until },
              }, nameOf(s.subscriptionId), e.currentTarget as HTMLElement)} />
            </Show>
          </section>}</For>
        </Show>
        <div role="status" hidden={!notice()}>{notice()}</div>
        <Show when={error() && !edit()}><ErrorBanner text={error()!} /></Show>
        <Show when={receipt()}>{saved => <DetailSection title={`Last change · ${saved().name}`}><Preview rows={saved().preview} /></DetailSection>}</Show>
        <Show when={edit()} keyed>{draft => <ReviewChange edit={draft} busy={busy()} current={current()} error={error()}
          preview={preview()} onPreview={check} onApply={apply} onCancel={close} editor={el => { editor = el; }} />}</Show>
        <div style={columns}>
          <div style={{ ...stack, flex: '4 1 28rem' }}>
            <DetailSection title="Recent picks & queue">
              <Show when={data().queue === undefined}><p class="muted">Queue observation unavailable.</p></Show>
              <Show when={data().queue?.length || data().recentPicks.length} fallback={<Empty text="No recent picks or observed queued runs." />}>
                <ReflowTable label="Recent picks and queue" head={['Run', 'State', 'Reason', 'Time']} cols="minmax(5rem, 1fr) auto minmax(0, 1.4fr) auto">
                  <For each={data().queue ?? []}>{row => {
                    const key = 'run:' + row.id;
                    return <ReflowRow name={row.projectId ? projectName(row.projectId) : 'Run'} selected={selected() === key} onOpen={() => select(key)}
                      lead={workRelated(data(), key, [], row.projectId ? [row.projectId] : []) ? <Icon name="link" label="Related to selection" /> : undefined}
                      cells={[{ part: 'state', el: <strong class="t-attention" style={{ color: 'var(--tone-fg)' }}>Waiting</strong> },
                        { part: 'meta', el: row.reason ?? 'Placement reason unknown' }, { part: 'time', el: time(row.at) }]}
                      detail={<Button label="Open queued run" kind="quiet" onClick={e => openRoute(runPath(row.id), e.currentTarget as HTMLElement)} />} />;
                  }}</For>
                  <For each={data().recentPicks}>{row => {
                    const key = 'pick:' + row.executionId + ':' + row.at;
                    const moved = () => !!(row.previousHostId || row.previousSubscriptionId);
                    const routeHosts = () => [row.hostId, ...(row.previousHostId ? [row.previousHostId] : [])];
                    return <ReflowRow name={row.subscriptionId ? nameOf(row.subscriptionId) : 'Run'}
                      selected={selected() === key} onOpen={() => select(key)}
                      lead={workRelated(data(), key, [row.executionId], [], routeHosts(), [row.subscriptionId, row.previousSubscriptionId].filter(id => id !== null)) ? <Icon name="link" label="Related to selection" /> : undefined}
                      cells={[{ part: 'state', el: <strong>{moved() ? 'Moved' : 'Picked'}</strong> },
                        { part: 'meta', el: <>{row.previousHostId && `${row.previousHostId} → `}{row.hostId}{row.reason && ` · ${row.reason}`}</> },
                        { part: 'time', el: time(row.at) }]}
                      detail={<div>
                        <p>{[row.harness, row.model, row.effort].filter(Boolean).join(' · ')}</p>
                        <Show when={row.previousSubscriptionId}>{id => <p>Previous account · {nameOf(id())}</p>}</Show>
                        <Button label="Open picked run" kind="quiet" onClick={e => openRoute(runPath(row.executionId), e.currentTarget as HTMLElement)} />
                      </div>} />;
                  }}</For>
                </ReflowTable>
              </Show>
            </DetailSection>
          </div>
          <div style={{ ...stack, flex: '6 1 33rem' }}>
            <Resources title="Hosts">
              <For each={data().hosts} keyed={item => item.id} fallback={<Empty text="No visible hosts." />}>{host => {
                const key = 'host:' + host().id;
                const item = { kind: 'host', id: host().id } as const;
                return <ResourceRow name={host().id} icon="terminal" state={titleCase(host().intake)} tone={host().intake === 'out' ? 'attention' : undefined}
                  selected={selected() === key} editable={current() && !busy() && !edit()} related={workRelated(data(), key, host().work.flatMap(w => [...w.running, ...w.queued]), host().work.flatMap(w => w.projectId ? [w.projectId] : []), [host().id])}
                  onOpen={() => select(key)} onEdit={begin}
                  actions={host().canEdit ? [...actions(item, 'intake', intakeValues.filter(v => v !== host().intake)),
                    { label: 'Change cap', request: { item, field: 'cap', value: host().cap } }] : undefined}
                  summary={<><HostSlots host={host()} projectName={projectName} scoped={data().allocationComplete !== true}
                    selected={selected()} select={select} inspect={(task, opener) => openRoute('/tasks/' + encodeURIComponent(task), opener)} /><div>{host().queuedAffected} queued affected</div></>}
                  detail={<>
                    <Change label="Intake changed" change={host().intakeChange} /><Change label="Cap changed" change={host().capChange} />
                    <p>CPU and RAM sampled {time(host().load.at)} · Disk sampled {time(host().load.diskSampleAt)}</p>
                    <For each={host().work}>{row => <p>{row.taskCode ?? (row.projectId ? projectName(row.projectId) : 'Outside projects')} · {row.running.length} running · {row.queued.length} queued</p>}</For>
                    <Button label="Open host" kind="quiet" onClick={e => openRoute('/hosts/' + encodeURIComponent(host().id), e.currentTarget as HTMLElement)} />
                  </>} />;
              }}</For>
            </Resources>
            <Resources title="Accounts">
              <For each={data().subscriptions} keyed={item => item.id} fallback={<Empty text="No visible accounts." />}>{account => {
                const key = 'account:' + account().id;
                const item = { kind: 'subscription', id: account().id } as const;
                return <ResourceRow name={account().name ?? account().id} icon="shield"
                  state={titleCase(account().intake === 'out' ? 'out' : account().preference)}
                  selected={selected() === key} editable={current() && !busy() && !edit()} related={workRelated(data(), key, [], account().projectUsage.flatMap(w => w.projectId ? [w.projectId] : []), account().logins.map(l => l.hostId))}
                  onOpen={() => select(key)} onEdit={begin}
                  actions={account().canEdit ? [
                    ...actions(item, 'intake', [account().intake === 'out' ? 'in' : 'out']),
                    ...actions(item, 'preference', preferenceActions.filter(v => v !== account().preference)),
                    ...(account().periods.some(p => p.reading.resetsAt != null && p.reading.resetsAt > data().serverNow) ? [{
                      label: 'Prefer until reset', request: { item, field: 'preference', value: 'prefer', until: 'reset' } as BalanceSetRequest,
                    }] : []),
                    ...(account().takeChange ? [{ label: 'Edit take rule', request: { item, field: 'take', value: { projects: account().editableTakeProjects ?? [] } } } as EditAction] : []),
                  ] : undefined}
                  summary={<>
                    <div>{account().logins.map(l => `${l.hostId} ${l.state}${l.intake === 'out' ? ' · Out' : ''}`).join(' · ') || 'No visible logins'}</div>
                    <For each={account().periods} fallback={<div>Quota {account().quotaState}</div>}>{period => <div>
                      {period.reading.period} · {period.left == null ? 'Remaining unknown' : `${period.left}% left`}
                      {period.reading.resetsAt != null && ` · Resets ${stamp(period.reading.resetsAt)}`}
                    </div>}</For>
                    <CostFigures cost={data().spend.bySubscription.find(row => row.key === account().id)?.cost} showUnavailable empty="Spend unknown" />
                  </>}
                  detail={<>
                    <Change label="Intake changed" change={account().intakeChange} /><Change label="Preference changed" change={account().preferenceChange} />
                    <Show when={account().takeChange}>{change => <Change label="Take rule changed" change={change()} />}</Show>
                    <p>{account().holder ?? 'Holder unknown'} · {account().callerMayUse ? 'Available for your work' : 'Unavailable for your work'} · {account().queuedAffected} queued affected</p>
                    <Show when={account().takeProjects.length}><p>Take rule · {account().takeProjects.map(projectName).join(', ')}</p></Show>
                    <For each={account().logins}>{login => <p>{login.hostId} · {login.state} · {time(login.observedAt)}{login.reason && ` · ${login.reason}`}</p>}</For>
                    <For each={account().periods}>{period => <p>{period.reading.period} · {period.expectedUnused == null ? period.unknownReason ?? 'Projection unknown' : `${period.expectedUnused.toFixed(1)} percentage points projected unused`} · {time(period.reading.at)}</p>}</For>
                    <For each={account().projectUsage}>{row => <p>{row.projectId ? projectName(row.projectId) : 'Outside projects'} · {row.runs} runs · {row.tokens == null ? 'Tokens unknown' : `${count(row.tokens).text} tokens`} · <CostFigures cost={row.cost} showUnavailable empty="Spend unknown" /></p>}</For>
                    <For each={account().usage}>{row => <p>{row.taskCode ?? 'No task'} · {row.runs} runs · {row.tokens == null ? 'Tokens unknown' : `${count(row.tokens).text} tokens`} · <CostFigures cost={row.cost} showUnavailable empty="Spend unknown" /></p>}</For>
                    <Button label="Open account settings" kind="quiet" onClick={e => openRoute('/hosts/limits/' + encodeURIComponent(account().id), e.currentTarget as HTMLElement)} />
                  </>} />;
              }}</For>
            </Resources>
            <Resources title="Model classes">
              <For each={data().modelClasses ?? []} fallback={<Empty text={data().modelClassesReason ?? 'No visible model classes.'} />}>{modelClass => {
                const key = 'class:' + modelClass.id;
                return <ResourceRow name={modelClass.id} icon="bot" state="Effective order" selected={selected() === key} editable={current() && !busy() && !edit()} related={false}
                  onOpen={() => select(key)} onEdit={begin}
                  summary={(modelClass.candidates ?? []).map(c => `${c.harness} ${c.model}`).join(' → ') || 'Order unknown'}
                  detail={<>
                    <Change label="Class changed" change={modelClass.change} />
                    <p>{modelClass.unknownReason ?? `${modelClass.queuedAffected ?? 'Unknown'} queued affected`}</p>
                    <For each={modelClass.candidates}>{candidate => <DetailSection title={`${candidate.harness} · ${candidate.model}`}>
                      <p>Harness {candidate.harnessPreference.value} · Model {candidate.modelPreference.value}{candidate.effort && ` · ${candidate.effort}`}</p>
                      <Change label="Harness preference changed" change={candidate.harnessPreference.change} />
                      <Change label="Model preference changed" change={candidate.modelPreference.change} />
                      <Show when={current()}><div style={bar}>
                        <For each={actions({ kind: 'harness', id: candidate.harness }, 'preference', preferenceActions.filter(v => v !== candidate.harnessPreference.value))}>{a =>
                          <Button label={`${a.label} harness`} kind="quiet" onClick={e => begin(a, candidate.harness, e.currentTarget as HTMLElement)} />}</For>
                        <For each={actions({ kind: 'model', id: candidate.model }, 'preference', preferenceActions.filter(v => v !== candidate.modelPreference.value))}>{a =>
                          <Button label={`${a.label} model`} kind="quiet" onClick={e => begin(a, candidate.model, e.currentTarget as HTMLElement)} />}</For>
                      </div></Show>
                    </DetailSection>}</For>
                  </>} />;
              }}</For>
            </Resources>
            <Resources title="Projects">
              <For each={data().projects} keyed={item => item.id} fallback={<Empty text="No visible projects." />}>{row => {
                const key = 'project:' + row().id;
                const restricted = () => !!(row().only.hosts.length || row().only.subscriptions.length);
                return <ResourceRow name={projectName(row().id)} icon="folder-open" state={restricted() ? 'Restricted' : 'Default'}
                  selected={selected() === key} editable={current() && !busy() && !edit()} related={workRelated(data(), key, [], [row().id], row().hostIds, row().subscriptionIds)} onOpen={() => select(key)} onEdit={begin}
                  actions={data().canEditProject ? [{ label: 'Edit allowed placement', request: { item: { kind: 'project', id: row().id }, field: 'only', value: row().only } }] : undefined}
                  summary={<>
                    <div>Hosts · {row().only.hosts.join(', ') || 'Any eligible host'}</div>
                    <div>Accounts · {row().only.subscriptions.map(nameOf).join(', ') || 'Any eligible account'}</div>
                    <CostFigures cost={row().spend} showUnavailable empty="Spend unknown" />
                  </>}
                  detail={<>
                    <Change label="Placement changed" change={row().change} />
                    <p>{row().running} running · {row().queued} queued · {row().queuedAffected ?? 'Unknown'} queued affected</p>
                    <p>Active hosts · {row().hostIds.join(', ') || 'None observed'}</p>
                    <p>Active accounts · {row().subscriptionIds.map(nameOf).join(', ') || 'None observed'}</p>
                    <Button label="Open Project Setup" kind="quiet" onClick={e => openRoute('/projects/' + encodeURIComponent(row().id) + '?facet=setup', e.currentTarget as HTMLElement)} />
                  </>} />;
              }}</For>
            </Resources>
            <DetailSection title="API-key spend">
              <For each={data().spend.byApiKey} fallback={<p class="muted">No attributed API-key usage observed.</p>}>{row =>
                <p>{row.label} · <CostFigures cost={row.cost} showUnavailable empty="Spend unknown" /></p>}</For>
              <Show when={data().spend.unattributed.length}><p>Unattributed · <CostFigures cost={data().spend.unattributed} showUnavailable /></p></Show>
            </DetailSection>
            <DetailSection title="Budgets">
              <For each={data().budgets} fallback={<p class="muted">No visible budgets.</p>}>{budget =>
                <p>{budget.scope === 'project' ? projectName(budget.scopeId) : budget.scopeId} · {budget.period ?? 'Period unknown'} · {budget.spend?.value ?? 'Unknown'} of {budget.limit} {budget.unit}{budget.spend?.basis && ` · ${budget.spend.basis}`} · {budget.action}</p>}</For>
            </DetailSection>
          </div>
        </div>
      </>;
    }}</Show>
  </article>;
}
