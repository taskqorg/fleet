import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  ActionMenu, AgeChip, Button, DetailSection, Disclosure, Empty, ErrorBanner, FilterBar, GroupControl,
  GroupHeader, Icon, ListFrame, PickMenu, RowCheck, SelectBar, SelectToggle, Skeleton, SortControl, StateBadge,
  formatView, matchSearch, states, type View,
} from '../../../../../../src/index.ts';
import { projectName, originNames, type Actor, type Conversation, type SessionState } from './lifecycle-fixture.ts';
import { NOW } from '../../../../../clock.ts';
import { BookOnly } from '../book-tools.tsx';

const groups = [['project', 'Project'], ['state', 'State'], ['agent', 'Agent'], ['room', 'Room'], ['none', 'None']] as const;
const sorts = [['activity', 'Activity'], ['created', 'Created']] as const;
const attention: SessionState[] = ['waiting', 'failed', 'running', 'preparing', 'idle', 'succeeded', 'cancelled'];
const without = (items: string[], item: string) => items.includes(item) ? items.filter(x => x !== item) : [...items, item];

type Props = {
  view: View;
  rows: Conversation[];
  pinned: string[];
  actor: Actor;
  cases: JSX.Element;
  selecting: boolean;
  setSelecting: (show: boolean) => void;
  patch: (patch: Partial<View>, typing?: boolean) => void;
  endTyping: () => void;
  launch: (code: string, key: string) => void;
  pin: (codes: string[], on: boolean) => void;
  archive: (codes: string[], archived: boolean) => void;
};
export function ConversationCatalogue(p: Props) {
  const [folded, setFolded] = createSignal<string[]>([]);
  const [confirm, setConfirm] = createSignal<string[]>([]);
  const [note, setNote] = createSignal('');
  const scope = () => p.view.project?.[0];
  const archival = () => !!p.view.archived;
  const steps = () => !!p.view.steps;
  const display = () => p.view.extra?.pilotList;
  const group = () => (p.view.group ?? 'none') as typeof groups[number][0];
  const sort = () => p.view.sort ?? '-activity';
  const selected = () => p.view.sel ?? [];
  const selector = (code: string) => p.patch({ sel: without(selected(), code) });
  const clear = () => p.patch({ q: undefined, state: undefined, project: undefined, origin: undefined, preset: undefined });
  const listScope = (row: Conversation) => (!p.view.project?.length ||
    p.view.project.some(id => id === row.project || id === 'fleet' && row.sharedWithFleet));
  const base = createMemo(() => p.rows.filter(row => !!row.archived === archival() && !!row.step === steps() && listScope(row)));
  const queried = createMemo(() => base().filter(row => matchSearch(p.view.q ?? '', `${row.title} ${row.code} ${row.summary}`, {
    state: row.state, project: projectName(row.project), agent: row.origin === 'bot' ? 'HAL0' : row.origin === 'lab' ? 'Lab' : 'Codex',
  })));
  const eligible = createMemo(() => queried().filter(row => !p.view.origin?.length || p.view.origin.includes(row.origin)));
  const filtered = createMemo(() => eligible().filter(row => !p.view.state?.length || p.view.state.includes(row.state)));
  const pinned = createMemo(() => p.pinned.flatMap(code => {
    const item = filtered().find(row => row.code === code && !row.step);
    return item ? [item] : [];
  }));
  const buckets = createMemo(() => {
    const rowOrder = sort().startsWith('-') ? -1 : 1;
    const field = sort().endsWith('created') ? 'created' : 'activity';
    const sorted = filtered().filter(row => !pinned().some(x => x.code === row.code)).slice().sort((a,b) => {
      const attentionOrder = !p.view.group && !p.view.sort && !archival() && !steps()
        ? Number(b.state === 'waiting') - Number(a.state === 'waiting') : 0;
      return attentionOrder || rowOrder * (a[field] - b[field]);
    });
    const entries = new Map<string, Conversation[]>();
    const label = (row: Conversation) => group() === 'none' ? '' : group() === 'state' ? states.session[row.state].label
      : group() === 'agent' ? row.origin === 'bot' ? row.title : row.step ? 'Agent steps' : row.project === 'fleet' ? 'PM · Fleet' : projectName(row.project)
      : group() === 'room' ? row.origin === 'telegram' ? 'Telegram room · sample' : 'No room'
      : row.state === 'waiting' ? 'Waiting for you' : projectName(row.project);
    for (const row of sorted) {
      const key = label(row);
      const list = entries.get(key);
      if (list) list.push(row);
      else entries.set(key, [row]);
    }
    return [...entries.entries()].sort(([a], [b]) => group() === 'state'
      ? attention.findIndex(s => states.session[s].label === a) - attention.findIndex(s => states.session[s].label === b)
      : a === 'Waiting for you' ? -1 : b === 'Waiting for you' ? 1 : a.localeCompare(b));
  });
  const waitingRow = () => !archival() && !steps() ? filtered().find(row => row.state === 'waiting') : undefined;
  const all = () => [...pinned(), ...buckets().flatMap(([,rows]) => rows)].map(row => row.code);
  const exitSelection = () => { p.setSelecting(false); if (selected().length) p.patch({ sel: undefined }); };
  const setMembership = (key: 'steps' | 'archived') => {
    p.setSelecting(false); setConfirm([]); setNote('');
    p.patch({ [key]: !p.view[key] || undefined, sel: undefined, preset: undefined, ...(key === 'steps' ? { origin: undefined } : {}) });
  };
  const setPreset = (key: string, state: SessionState[]) => p.patch({
    state: p.view.preset === key ? undefined : state, preset: p.view.preset === key ? undefined : key,
  });
  const archiveReason = (row?: Conversation) => p.actor === 'viewer' ? 'Current access is read only'
    : row && ['running', 'preparing', 'waiting'].includes(row.state) ? 'Execution active' : undefined;

  const rowLink = (row: Conversation) => {
    const key = 'conversation-row-' + row.code;
    const isPinned = () => p.pinned.includes(row.code);
    const checked = () => selected().includes(row.code);
    const open = (event: MouseEvent) => {
      if (event.metaKey || event.ctrlKey || event.altKey || event.button !== 0) return;
      event.preventDefault();
      if (p.selecting || event.shiftKey) { p.setSelecting(true); selector(row.code); return; }
      p.launch(row.code, key);
    };
    return <div class={['life-row', { 'is-selected': p.view.focus === row.code, 'is-checked': checked() }]} data-session-code={row.code}>
      <Show when={p.selecting}><RowCheck checked={checked()} label={'Select ' + row.title} onToggle={() => selector(row.code)} /></Show>
      <a href={'#' + formatView({ ...p.view, focus: row.code })} data-return={key} data-row-code={row.code}
        aria-current={p.view.focus === row.code ? 'page' : undefined} class="life-row-main" onClick={open}
        onKeyDown={event => {
          if (event.key === 'x') { event.preventDefault(); p.setSelecting(true); selector(row.code); }
          if (event.key === 'p') { event.preventDefault(); p.pin([row.code], !isPinned()); }
        }}>
        <Show when={isPinned()}><Icon name="pin" /></Show>
        <StateBadge family="session" state={row.state} compact />
        <span class="life-row-title">
          <span class="life-row-titleline"><strong>{row.title}</strong><span class="mono life-row-code">{row.code}</span></span>
          <span class="life-row-meta">
            <Show when={row.step}><span>{originNames[row.origin]} step</span></Show>
            <Show when={row.synthetic}><span>Sample</span></Show>
            <Show when={row.summary}><span class="life-row-summary">{row.summary.replace(/ · sample wording$/i, '')}</span></Show>
          </span>
        </span>
        <AgeChip t={NOW - (30 - row.activity) * 3600000} />
      </a>
      <span class="life-row-menu"><ActionMenu label={'Actions for ' + row.code} items={[
        { label: isPinned() ? 'Unpin' : 'Pin', icon: isPinned() ? 'pin-off' : 'pin', onClick: () => p.pin([row.code], !isPinned()) },
        { label: 'Select', icon: 'square', onClick: () => { p.setSelecting(true); selector(row.code); } },
        ...(row.step ? [] : [{
          label: archival() ? 'Unarchive' : 'Archive', icon: archival() ? 'archive-restore' as const : 'archive' as const,
          disabledReason: archiveReason(row), onClick: () => {
            if (archival()) { p.archive([row.code], false); setNote('Simulation · Conversation moved to active.'); }
            else setConfirm([row.code]);
          },
        }]),
      ]} /></span>
    </div>;
  };
  const section = (label: string, rows: Conversation[]) => (
    <section class="life-group" aria-label={label || 'Conversation rows'}>
      <Show when={label}>
        <GroupHeader icon={label === 'Pinned' ? 'pin' : label === 'Waiting for you' ? 'bell' : 'folder-open'} label={label}
          count={rows.length} open={!folded().includes(label)} onToggle={() => setFolded(items => without(items, label))} />
      </Show>
      <Show when={!folded().includes(label)}><For each={rows}>{rowLink}</For></Show>
    </section>
  );
  return <div class="life-catalogue" aria-label="Conversation catalogue" onFocusOut={p.endTyping}>
    <ListFrame pending={display() === 'loading'} bar={
      <div class="life-filter">
        <FilterBar placeholder="Search conversations" query={p.view.q ?? ''} onQuery={q => p.patch({ q: q || undefined }, true)}
          total={display() ? 0 : base().length} shown={display() ? 0 : filtered().length}
          extra={<>
            <Button label="Needs me" kind="quiet" pressed={p.view.preset === 'Needs me'} onClick={() => setPreset('Needs me', ['waiting', 'failed'])} />
            <Button label="Running" kind="quiet" pressed={p.view.preset === 'Running'} onClick={() => setPreset('Running', ['preparing', 'running', 'waiting'])} />
          </>}
          tools={<>
            <SelectToggle on={p.selecting} onClick={() => p.selecting ? exitSelection() : p.setSelecting(true)} />
            <GroupControl value={group()} options={groups} onChange={group => p.patch({ group })} />
            <SortControl fields={sorts} value={sort()} onChange={sort => p.patch({ sort })} />
            <Button label={steps() || display() ? 'Steps' : 'Steps ' + p.rows.filter(row => row.step && !row.archived && listScope(row)).length}
              pressed={steps()} kind="quiet" onClick={() => setMembership('steps')} />
            <Button label="Archived" icon="archive" iconOnly pressed={archival()} kind="quiet" onClick={() => setMembership('archived')} />
          </>}
          selection={p.selecting ? <SelectBar count={selected().length} total={all().length}
            onAll={() => p.patch({ sel: all() })} onNone={() => p.patch({ sel: undefined })} onExit={exitSelection}
            actions={[
              { label: 'Pin selected', icon: 'pin', onClick: () => p.pin(selected(), true) },
              { label: 'Unpin selected', icon: 'pin-off', onClick: () => p.pin(selected(), false) },
              { label: archival() ? 'Unarchive selected' : 'Archive selected', icon: archival() ? 'archive-restore' : 'archive',
                disabledReason: archiveReason(), onClick: () => {
                  const codes = selected().filter(code => {
                    const row = p.rows.find(r => r.code === code);
                    return !!row && !row.step && !archiveReason(row);
                  });
                  if (!codes.length) { setNote('No selected conversation can change archive membership.'); return; }
                  if (archival()) { p.archive(codes, false); p.patch({ sel: undefined }); }
                  else setConfirm(codes);
                } },
            ]} /> : undefined}
        />
        <Disclosure summary="View options">
          <div class="life-filters-extra">
            <PickMenu label="Scope" icon="folder-open" value={scope() === undefined ? 'all' : scope() ?? '-'}
              options={ [['all', 'All projects'], ['fleet', 'Fleet'], ['archive', 'ARC'], ['-', 'No project']] }
              onChange={value => p.patch({ project: value === 'all' ? undefined : [value === '-' ? null : value] })} />
            <PickMenu label="Origin" icon="list-filter" value={p.view.origin?.length === 1 ? p.view.origin[0]! : ''}
              options={ [['', 'All origins'], ...Object.entries(originNames)] }
              onChange={origin => p.patch({ origin: origin ? [origin] : undefined })} />
          </div>
        </Disclosure>
        <BookOnly><Disclosure summary="Preview cases">{p.cases}</Disclosure></BookOnly>
      </div>
    }>
      <div class="life-list-scroll" data-lifecycle-list tabindex="-1">
        <Show when={confirm().length > 0}>
          <div class="life-list-notice">
            <strong>Archive {confirm().length} {confirm().length === 1 ? 'conversation' : 'conversations'}?</strong>
            <p class="muted">Simulation · They leave Active. An authorized operator can restore them.</p>
            <Button label="Confirm archive" kind="primary" onClick={() => { p.archive(confirm(), true); setConfirm([]); p.patch({ sel: undefined }); }} />
            <Button label="Keep active" kind="quiet" onClick={() => setConfirm([])} />
          </div>
        </Show>
        <Show when={note()}><p role="status" class="life-list-notice">{note()}</p></Show>
        <Show when={!display()} fallback={
          <div class="life-list-notice">
            <Show when={display() === 'loading'} fallback={<ErrorBanner text="Conversations did not load. List membership is unknown."
              onRetry={() => p.patch({ extra: { ...p.view.extra, pilotList: undefined } })} />}>
              <Skeleton rows={6} />
              <BookOnly><Button label="Finish sample load" onClick={() => p.patch({ extra: { ...p.view.extra, pilotList: undefined } })} /></BookOnly>
            </Show>
          </div>
        }>
          <Show when={!p.view.focus && waitingRow()} keyed>{row =>
            <div class="life-phone-waiting">
              <DetailSection title="Waiting for you">
                <span data-return="phone-waiting"><Button label={row.title} icon="bell" onClick={() => p.launch(row.code, 'phone-waiting')} /></span>
              </DetailSection>
            </div>
          }</Show>
          <Show when={pinned().length}>{section('Pinned', pinned())}</Show>
          <For each={buckets()}>{([label, rows]) => section(label, rows)}</For>
          <Show when={filtered().length === 0}>
            <Empty text={p.view.q || p.view.state?.length || p.view.origin?.length || p.view.project?.length
              ? 'No conversations match these filters.' : archival() ? 'No archived conversations.' : 'No conversations in this view.'}
              action={<Button label={archival() && !p.view.q ? 'Show active' : 'Clear filters'} onClick={() => archival() && !p.view.q ? setMembership('archived') : clear()} />} />
          </Show>
        </Show>
      </div>
    </ListFrame>
  </div>;
}

export function ConversationSummary(p: { rows: Conversation[]; view: View; launch: (code: string,key: string) => void }) {
  const recent = createMemo(() => p.rows.filter(row => ['succeeded', 'failed', 'cancelled'].includes(row.state) && !!row.archived === !!p.view.archived && !!row.step === !!p.view.steps &&
    (!p.view.project?.length || p.view.project.some(id => id === row.project || id === 'fleet' && row.sharedWithFleet)) &&
    (!p.view.q || matchSearch(p.view.q, row.title + ' ' + row.code)) &&
    (!p.view.state?.length || p.view.state.includes(row.state)) &&
    (!p.view.origin?.length || p.view.origin.includes(row.origin))).slice().sort((a,b) => b.activity - a.activity).slice(0,4));
  return <article class="detail life-summary" aria-label="Conversations overview">
    <h2 data-return="heading" tabindex="-1">{p.view.archived ? 'Archived conversations' : p.view.steps ? 'Pipeline and Lab steps' : 'Conversations'}</h2>
    <Show when={!p.view.archived && !p.view.steps && !p.view.q}>
      <DetailSection title="Waiting for you">
        <p>Review the unresolved conversation evidence before continuing the result check.</p>
        <span data-return="recent-waiting"><Button label="Open waiting conversation" icon="bell" onClick={() => p.launch('C-FLT-8164', 'recent-waiting')} /></span>
      </DetailSection>
    </Show>
    <Show when={!p.view.extra?.pilotList && recent().length > 0}>
      <DetailSection title="Recently finished">
        <For each={recent()}>{row => {
          const key = 'recent-' + row.code;
          return <div class="life-recent">
            <a href={'#' + formatView({ ...p.view, focus: row.code })} data-return={key}
              onClick={e => { if (!e.metaKey && !e.ctrlKey && !e.shiftKey) { e.preventDefault(); p.launch(row.code, key); } }}>
              <StateBadge family="session" state={row.state} compact /> <span>{row.title}</span>
            </a>
            <Show when={row.summary}><span class="muted">{row.summary.replace(/ · sample wording$/i, '')}</span></Show>
          </div>;
        }}</For>
      </DetailSection>
    </Show>
  </article>;
}
