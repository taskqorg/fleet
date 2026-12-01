import { createMemo, createSignal, For, Match, Show, Switch } from 'solid-js';
import type { JSX } from '@solidjs/web';
import {
  ActionMenu, Button, DetailHead, DetailSection, Empty, ErrorBanner, Icon, InfiniteList, KvRow, LiveRow, Skeleton, Stale,
  WorkFacts, createPages, day, dayStart, moment, type Life,
} from '../../../../../../src/index.ts';
import { NOW } from '../../../../../clock.ts';
import { bookCloseContext, bookHasContext, bookOpenContext, contextPath, historyChange, isLiveEntry } from '../routes.ts';
import { cases, task } from './fixture.ts';
import {
  historyKinds, historyPage, historyRequest, historyRows, questionRecord, scopeKeys, scopes, type HistoryRequest, type HistoryRow,
} from './history-fixture.ts';

const historyPath = '/history';
const focusKey = (key: string) => 'operator-launch-' + key;
const life: Record<HistoryRow['outcome'], Life> = { ok: 'done', failed: 'failed', stopped: 'stopped', waiting: 'waiting', running: 'working', info: 'asleep' };
const fixtures = [
  { id: 'eligible', label: 'Eligible' }, { id: 'readonly', label: 'Read only' },
  { id: 'denied', label: 'Denied' }, { id: 'unavailable', label: 'Unavailable' },
  { id: 'empty', label: 'Empty' }, { id: 'loading', label: 'Loading' },
  { id: 'error', label: 'Error' }, { id: 'stale', label: 'Stale' },
];
const address = (q: URLSearchParams) => historyPath + (q.size ? '?' + q : '');
const dateHeading = (t: number) => t >= dayStart(NOW) ? 'Today' : t >= dayStart(NOW, -1) ? 'Yesterday' : day(t, NOW);
const rowText = (row: HistoryRow) => row.kind === 'question' ? 'Question ' + row.verb + ': ' + row.title : row.title + ' · ' + row.verb;

function snapshotWindow(path: string, row: HistoryRow, rows: HistoryRow[]) {
  history.replaceState({
    ...(isLiveEntry() ? history.state : {}),
    bookInstance: performance.timeOrigin,
    operatorSelected: row.key,
    historyWindow: { path, size: rows.length, last: rows.at(-1)?.seq },
  }, '');
}

function HistoryDetail(p: { row?: HistoryRow; code: string | null; role: string; parent: string; stale: boolean }) {
  const denied = () => p.role === 'denied';
  const read = () => !denied() && p.row?.kind === 'question' && p.code === p.row.code
    ? questionRecord(p.row, p.stale ? 'unavailable' : p.role) : null;
  return <article class="detail stack" data-history-detail data-book-arrival tabindex={-1} aria-label="History event">
    <DetailHead title={denied() ? 'History access denied' : p.row?.kind === 'question' || p.code ? 'Question history' : 'History event'}
      closeLabel="Close history event" onClose={() => bookCloseContext(p.parent)} state="Historical record" />
    <Switch>
      <Match when={denied()}><Empty text="This fixture role cannot read the selected history or question record." /></Match>
      <Match when={!p.row}><Empty text="This event is unavailable in the selected history scope." /></Match>
      <Match when={read()}>{q => <DetailSection title={q().title}>
        <KvRow label="Question" value={<span class="mono">{q().code}</span>} />
        <KvRow label="Owning task" value={q().taskId ?? 'Unavailable'} />
        <KvRow label="Recorded state" value={q().state === 'withdrawn' ? 'Withdrawn' : q().state === 'answered' ? 'Answered' : 'Asked'} />
        <KvRow label="Recorded by" value={q().actor ?? 'Unknown'} />
        <KvRow label="Recorded at" value={moment(q().at, NOW)} />
        <Show when={p.row?.outcome === 'failed'}><KvRow label="Recorded outcome" value="Delivery failed in the fixture" /></Show>
        <Show when={q().answer}><KvRow label="Historical answer" value={q().answer} /></Show>
        <p class="muted">{q().state === 'withdrawn' ? 'This recorded question was withdrawn.' : 'This entry is a read-only activity record.'}</p>
      </DetailSection>}</Match>
      <Match when={p.row?.kind === 'question'}><DetailSection title="Question unavailable">
        <p>{p.stale ? 'The retained event does not confirm current question access.' : 'The precise question could not be read in this rehearsal.'}</p>
        <Show when={p.row?.code && p.code === p.row.code}><KvRow label="Recorded event" value={rowText(p.row!)} /></Show>
      </DetailSection></Match>
      <Match when={p.row}><DetailSection title={rowText(p.row!)}>
        <KvRow label="Recorded by" value={p.row!.actor ?? 'Unknown'} />
        <KvRow label="Recorded at" value={moment(p.row!.at, NOW)} />
        <KvRow label="Outcome" value={p.row!.outcome === 'info' ? 'Recorded' : p.row!.outcome} />
      </DetailSection></Match>
    </Switch>
  </article>;
}

export function HistoryScene(p: { path: string; review: () => JSX.Element }) {
  const q = new URLSearchParams(p.path.split('?')[1]);
  const observation = q.get('observation') === 'stale' ? 'stale' : q.get('fixture') ?? 'eligible';
  const mode = fixtures.some(item => item.id === observation) ? observation : 'unavailable';
  const fixtureLabel = fixtures.find(item => item.id === mode)!.label;
  const request = historyRequest(q);
  const parent = new URLSearchParams(q);
  parent.delete('event'); parent.delete('question');
  const path = address(parent);
  const current = q.get('event');
  const selected = () => isLiveEntry() ? history.state?.operatorSelected : undefined;
  const blocked = mode === 'denied' || mode === 'empty' || mode === 'loading' || mode === 'error';
  const scoped = scopes.find(s => s.key && s.value === q.get(s.key));
  const hasScope = scopeKeys.some(key => q.has(key));
  const saved = isLiveEntry() && history.state?.historyWindow?.path === path ? history.state.historyWindow : null;
  const restoredFrom = saved && Number.isInteger(saved.size) && saved.size > 0 ? historyPage(request, saved.size) : null;
  const restored = restoredFrom?.rows.at(-1)?.seq === saved?.last ? restoredFrom : null;
  const [reads, setReads] = createSignal<HistoryRequest[]>(blocked || current || restored || mode === 'stale' ? [] : [request]);
  const first = blocked || current ? null : mode === 'stale' ? { ...historyPage(request), next: null } : restored ?? historyPage(request);
  const pages = createPages({
    first: () => first,
    key: r => String(r.seq),
    "fetch": async (before: number, signal) => {
      const next = { ...request, before };
      setReads(r => [...r, next]);
      await new Promise<void>(resolve => setTimeout(resolve, 140));
      return signal.aborted ? { rows: [], next: null } : historyPage(next);
    },
  });

  function setQuery(update: (target: URLSearchParams) => void, focus: string) {
    const next = new URLSearchParams(parent);
    update(next);
    if (address(next) === path) return;
    history.replaceState({
      ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin,
      historyWindow: undefined, operatorSelected: undefined,
      bookReturn: { focus, top: 0, regions: [] },
    }, '', '#' + address(next));
    historyChange();
  }
  const set = (key: string, focus: string, value?: string) => setQuery(next => { if (value) next.set(key, value); else next.delete(key); }, focus);
  function selectScope(id: string, focus = 'history-scope') {
    const choice = scopes.find(item => item.id === id);
    setQuery(next => { for (const key of scopeKeys) next.delete(key); if (choice?.key && choice.value) next.set(choice.key, choice.value); }, focus);
  }
  function selectMode(id: string) {
    setQuery(next => {
      next.delete('observation'); next.delete('fixture');
      if (id === 'stale') next.set('observation', 'stale');
      else if (id !== 'eligible') next.set('fixture', id);
    }, 'history-fixture');
  }
  function open(row: HistoryRow) {
    snapshotWindow(path, row, pages.rows);
    const target = new URLSearchParams(parent);
    target.set('event', row.key);
    if (row.code) target.set('question', row.code);
    const owner = mode === 'eligible' ? row.owner : undefined;
    const destination = owner === task ? contextPath(owner) : owner ?? address(target);
    bookOpenContext(destination, focusKey(row.key), ['.shell-main'], owner === task ? { operatorLaunch: row.key } : {});
  }
  const result = createMemo(() => blocked ? undefined : historyRows(request).find(x => x.key === current));
  const hasLauncher = bookHasContext() && history.state?.historyLauncher;

  return <Show when={!current} fallback={<HistoryDetail row={result()} code={q.get('question')} role={mode} parent={path} stale={mode === 'stale'} />}>
    <section class="live history-preview" aria-label="History" data-ui="history" data-book-arrival tabindex={-1}
      data-history-selected={selected()} data-history-restored={restored?.rows.length}
      data-history-reads={JSON.stringify(reads())} data-history-count={pages.size}>
      <Show when={hasLauncher}><DetailHead title="History" closeLabel="Close scoped History"
        onClose={() => bookCloseContext(historyPath)} /></Show>
      <div class="fbar">
        <div class="fbar-line operator-actions">
          <nav class="crumbs" aria-label="Scope">
            <span data-book-focus="history-all-scope"><Button label="All activity" kind="quiet" onClick={() => selectScope('all', 'history-all-scope')} /></span>
            <Show when={hasScope}><Icon name="chevron-right" />
              <span class="chip">{scoped?.label ?? 'Selected scope'}
                <Button label="Remove history scope" icon="x" iconOnly onClick={() => selectScope('all')} /></span>
            </Show>
          </nav>
          <span data-book-focus="history-scope"><ActionMenu label="Change history scope"
            items={scopes.map(({ id, label }) => ({ label, icon: 'history', onClick: () => selectScope(id) }))} /></span>
        </div>
        <div class="fbar-line operator-actions" aria-label="History filters">
          <div class="presets" role="group" aria-label="History kinds">
            <For each={historyKinds}>{item => <span data-book-focus={'history-kind-' + item.id}><Button label={item.label} kind="quiet"
              pressed={(request.kinds?.[0] ?? 'all') === item.id} onClick={() => set('kind', 'history-kind-' + item.id, item.id === 'all' ? undefined : item.id)} /></span>}</For>
          </div>
          <span data-book-focus="history-failed"><Button label="Failed" icon="octagon-x" pressed={request.outcome === 'failed'} onClick={() => set('outcome', 'history-failed', request.outcome ? undefined : 'failed')} /></span>
        </div>
        <div class="fbar-line operator-actions">
          <span class="muted">Fixture · {fixtureLabel}</span>
          <span data-book-focus="history-fixture"><ActionMenu label="Change history fixture"
            items={fixtures.map(({ id, label }) => ({ label, icon: 'settings', onClick: () => selectMode(id) }))} /></span>
          {p.review()}
        </div>
      </div>
      <Show when={mode === 'stale'}><p role="status" data-history-stale><Stale at={NOW - 300_000} now={NOW} />
        {' '}Last confirmed events. Refresh failed. Opening current records is unavailable.</p></Show>
      <Show when={mode === 'readonly' || mode === 'unavailable'}><p role="status" class="muted">{cases[mode === 'readonly' ? 'readonly' : 'unavailable'].reason}</p></Show>
      <section class="panel" aria-label="History feed">
        <Switch>
          <Match when={mode === 'denied'}><Empty text="This fixture role cannot read the requested history." /></Match>
          <Match when={mode === 'loading'}><div role="status" aria-busy="true">Loading history…<Skeleton rows={6} /></div></Match>
          <Match when={mode === 'error'}><ErrorBanner text="History did not load from the fixture." onRetry={() => selectMode('eligible')} /></Match>
          <Match when={!pages.rows.length}><Empty text="No matching events in this fixture." /></Match>
          <Match when={true}><InfiniteList pages={pages} label="History" endLabel="Older entries">
            <ul class="live-list" data-ui="history-list" aria-label="History events">
              <For each={pages.rows}>{(row, index) => <>
                <Show when={index() === 0 || dayStart(pages.rows[index() - 1]!.at) !== dayStart(row.at)}>
                  <li class="history-day"><h3>{dateHeading(row.at)}</h3></li>
                </Show>
                <li class="history-preview-entry" data-history-target={row.key} data-book-focus={focusKey(row.key)}
                  data-history-seq={row.seq} aria-current={selected() === row.key ? 'true' : undefined}>
                  <ul class="live-list" role="presentation"><LiveRow kind="event" text={rowText(row)} state={life[row.outcome]} at={row.at}
                    onOpen={() => open(row)} facts={<><span class="lr-fact muted">{row.actor ?? 'Unknown actor'}</span>
                      <WorkFacts attempts={row.n} /></>} /></ul>
                </li>
              </>}</For>
            </ul>
          </InfiniteList></Match>
        </Switch>
      </section>
    </section>
  </Show>;
}
