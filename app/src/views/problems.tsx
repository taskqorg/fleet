// System › Problems (docs/design-system/pages/system.md, board drafts/anomaly-routing frames B and E): every open
// problem with the bot that owns it and where it stands, grouped stuck first; the opened problem shows its owner's
// conversation. The Snoozed group folds by default and offers Unsnooze to people with full access.
import { createMemo, createSignal, For, Show } from 'solid-js';
import {
  Button, Composer, DetailHead, DetailSection, Empty, ErrorBanner, ProblemRow as ProblemNotice, GapRow, GroupHeader, KvRow, ListDetail, OfflineMarker,
  ShellStatus, Skeleton, day, dayStart, moment, useTick, type Tone,
} from '../../../packages/ui/src/index.ts';
import { online, op } from '../api.ts';
import { closeWork, hasWorkOrigin, useLocation, useSearch } from '../router.ts';
import { outsideFocus } from '../prefs.ts';
import { useOp } from '../store.ts';
import { SessionView } from './session.tsx';
import type { ProblemRow, ProblemUpdateRequest } from '../../../contracts/generated/ops.ts';
import { problemPath as path, problemPausedOwnerLabel } from './problem-signals.ts';

const t = (s?: string | null) => (s ? Date.parse(s) : NaN);

export function useProblemPhaseUpdate(refresh: () => Promise<unknown>, focusAfter: () => HTMLElement | undefined) {
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const update = async (request: ProblemUpdateRequest) => {
    if (busy()) return;
    setError('');
    setBusy(true);
    try {
      await op('problem_update', request);
      await refresh().catch(() => {});
      requestAnimationFrame(() => {
        if (document.activeElement === document.body) focusAfter()?.focus({ preventScroll: true });
      });
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, update };
}

/** A problem's phase in words and tone (status words, never codes). */
export function phaseOf(p: ProblemRow, showMissingOwner = true): { text: string; tone: Tone } {
  if (p.phase === 'snoozed') return { text: 'Snoozed', tone: 'neutral' };
  if (showMissingOwner && !p.ownerBotId) return { text: 'No owner', tone: 'danger' };
  switch (p.phase) {
    case 'stuck': return { text: 'Stuck', tone: 'attention' };
    case 'working': return { text: 'Agent working', tone: 'running' };
    case 'review': return { text: p.work.includes('/pull/') ? `Fix in review #${p.work.split('/pull/')[1]}` : 'Fix in review', tone: 'running' };
    case 'watching': return { text: 'Watching', tone: 'neutral' };
    case 'escalated': return { text: 'Asked you', tone: 'attention' };
  }
  return { text: 'New', tone: 'neutral' };
}

type Group = { id: string; label: string; tone: Tone; rows: ProblemRow[] };

function groupsOf(active: readonly ProblemRow[], snoozed: ProblemRow[]): Group[] {
  const g = (id: string, label: string, tone: Tone, f: (p: ProblemRow) => boolean): Group => ({ id, label, tone, rows: active.filter(f) });
  return [
    g('stuck', 'Stuck', 'attention', p => !!p.ownerBotId && p.phase === 'stuck'),
    g('unowned', 'Without owner', 'danger', p => !p.ownerBotId),
    g('working', 'Agent working', 'running', p => !!p.ownerBotId && (p.phase === 'working' || p.phase === 'review')),
    g('escalated', 'Asked you', 'attention', p => !!p.ownerBotId && p.phase === 'escalated'),
    g('watching', 'Watching', 'neutral', p => !!p.ownerBotId && p.phase === 'watching'),
    g('new', 'New', 'neutral', p => !!p.ownerBotId && p.phase === 'new'),
    { id: 'snoozed', label: 'Snoozed', tone: 'neutral', rows: snoozed } satisfies Group,
  ].filter(x => x.rows.length > 0);
}

/** The head: how many, and who owns them. */
function headOf(rows: readonly ProblemRow[]): string {
  const by = new Map<string, number>();
  let none = 0;
  for (const p of rows) {
    if (p.ownerName) by.set(p.ownerName, (by.get(p.ownerName) ?? 0) + 1);
    else none++;
  }
  const owners = [...by].toSorted((a, b) => b[1] - a[1]).map(([n, c]) => `${n} owns ${c}`);
  return [...owners, none ? `${none} without owner` : 'none without owner'].join(' · ');
}

export function Problems(p: { id?: string; canSnooze: boolean; onOpen: (path: string) => void }) {
  const read = useOp('problems_list', { state: 'open', includeSnoozed: true, limit: 200 });
  const search = useSearch();
  const [, go] = useLocation();
  const outside = () => new URLSearchParams(search()).get('scope') === 'outside';
  const tick = useTick(60_000);
  const now = () => tick();
  const rows = createMemo(() => (read.data?.problems ?? []).filter(x => !outside() || outsideFocus(x.projectId)));
  const active = createMemo(() => rows().filter(x => x.phase !== 'snoozed'));
  const groups = createMemo(() => groupsOf(active(), rows().filter(x => x.phase === 'snoozed')));
  // New folds once other groups show; while it is the only group it stays open.
  const [folded, setFolded] = createSignal<Record<string, boolean>>({});
  const isFolded = (id: string) => folded()[id] ?? (id === 'snoozed' || (id === 'new' && groups().some(g => g.id !== 'new' && g.id !== 'snoozed')));
  const listed = createMemo(() => rows().find(x => x.code === p.id || x.id === p.id));
  // A closed problem (a link from a conversation or History) is read on its own.
  const single = useOp('problem_get', () => (p.id && read.data && !listed() ? { id: p.id } : null));
  const open = createMemo(() => listed() ?? single.data?.problem);
  const idle = createMemo(() => active().find(x => x.phase === 'stuck') ?? active().find(x => x.phase === 'working' || x.phase === 'review') ?? active()[0]);
  const when = (s: string) => { const at = t(s); return dayStart(at) === dayStart(now()) ? moment(at, now()) : day(at, now()); };
  let panel: HTMLElement | undefined;
  const unsnooze = useProblemPhaseUpdate(read.refresh, () => panel);

  const list = (
    <>
      <ShellStatus><OfflineMarker state={read.state} now={now()} /></ShellStatus>
      <Show when={read.error}>{error => <ErrorBanner text={error()} onRetry={read.reload} />}</Show>
      <Show when={read.data} fallback={<Show when={!read.error}><Skeleton rows={8} /></Show>}>
        <section class="panel stack" aria-label="Problems" tabindex={-1} ref={el => { panel = el; }}>
          <Button label={outside() ? 'All problems' : 'Outside focus'} kind="quiet" onClick={() => go(outside() ? '/problems' : '/problems?scope=outside')} />
          <p><b>{rows().length.toLocaleString('en')} {rows().length === 1 ? 'problem' : 'problems'}</b> <span class="muted">{headOf(rows())}</span></p>
          <Show when={unsnooze.error()}>{error => <ErrorBanner text={error()} />}</Show>
          <Show when={rows().length} fallback={<Empty text="No open problem: nothing is failing that a bot does not already handle." />}>
            <For each={groups()}>{g => (
              <div class="stack">
                <GroupHeader icon="circle-alert" label={g.label} count={g.rows.length} tone={g.tone} open={!isFolded(g.id)}
                  onToggle={() => setFolded(f => ({ ...f, [g.id]: !isFolded(g.id) }))} />
                <Show when={!isFolded(g.id)}>
                  <ul class="gap-rows" aria-label={g.label}>
                    <For each={g.rows}>{x => (
                      <GapRow name={x.count > 1 ? `${problemTitle(x.text)} ×${x.count}` : problemTitle(x.text)} detail={x.note || subjectOf(x)}
                        chip={phaseOf(x)}
                        fact={[problemPausedOwnerLabel(x) ?? x.ownerName, x.phase === 'snoozed'
                          ? (x.snoozedUntil ? `Until ${when(x.snoozedUntil)}` : 'Until cleared')
                          : when(x.phaseAt), x.waitsFor && `waits for ${x.waitsFor}`].filter(Boolean).join(' · ')}
                        factTip={x.phase === 'snoozed' && x.snoozedUntil ? moment(t(x.snoozedUntil), now()) : `changed ${moment(t(x.phaseAt), now())}`}
                        href={path(x.code)} current={x === open()} onOpen={() => p.onOpen(path(x.code))}
                        action={<Show when={x.phase === 'snoozed' && p.canSnooze}>
                          <Button label="Unsnooze" name={`Unsnooze ${problemTitle(x.text)}`} kind="quiet" disabledReason={unsnooze.busy() ? 'Updating problem' : undefined}
                            onClick={() => void unsnooze.update({ id: x.id, phase: 'new' })} />
                        </Show>} />
                    )}</For>
                  </ul>
                </Show>
              </div>
            )}</For>
          </Show>
        </section>
      </Show>
    </>
  );

  return (
    <ListDetail
      list={list}
      detailKey={p.id ? `problem:${p.id}` : undefined}
      detail={p.id ? (
        <Show when={open()?.id} keyed fallback={
          <article class="detail stack" data-ui="detail" tabindex={-1} aria-label={p.id}>
            <DetailHead crumb="system · problems" title={p.id} onClose={() => p.onOpen('/problems')} />
            <Show when={read.data && (single.data || single.error)} fallback={<Skeleton rows={6} />}><Empty text={`${p.id} is not yours to see.`} /></Show>
          </article>
        }>{_ => <ProblemDetail p={open()!} onClose={() => p.onOpen('/problems')} reload={read.reload} />}</Show>
      ) : undefined}
      idle={<Show when={idle()?.id} keyed fallback={<Show when={read.data}><Empty text="Bots have nothing to fix right now." /></Show>}>
        {_ => <ProblemDetail p={idle()!} reload={read.reload} />}
      </Show>}
    />
  );
}

/** A problem's title: its first sentence without a generic lead ("Agents lack something: "), a link or the counts that
 * follow, at most 90 characters. */
export function problemTitle(text: string): string {
  const body = text.replace(/^Agents lack something:\s*/, '');
  const s = (/^.*?\.(\s|$)/.exec(body)?.[0] ?? body).replace(/\.\s*$/, '').trim() || body;
  const short = s.replace(/,\s*\d[\d,]* failures? in .*$/, '').replace(/:?\s*https?:\/\/.*$/, '');
  return short.length > 90 ? `${short.slice(0, 87)}…` : short;
}

/** A problem's links from its data (delivery: links, Bugsink: url), named by what they open. */
function linksOf(p: ProblemRow): { label: string; href: string }[] {
  const d = (p.data ?? {}) as { links?: unknown; url?: unknown };
  const hrefs = [...(Array.isArray(d.links) ? d.links : []), d.url];
  return hrefs.flatMap(href => {
    if (typeof href !== 'string') return [];
    if (/^\/results\/[a-zA-Z0-9-]{8,80}$/.test(href)) return [{ label: 'Diagnostic', href }];
    const url = /^https:\/\//.test(href) ? URL.parse(href) : null;
    if (!url) return [];
    const pr = /\/pull\/(\d+)/.exec(href)?.[1];
    const label = pr ? `Pull request #${pr}` : href.includes('/compare/') ? 'What changed (compare)' : href.includes('/actions/runs/') ? 'CI run'
      : href.includes('bugsink') ? 'Bugsink issue' : url.hostname;
    return [{ label, href }];
  });
}

/** What the problem is about, from its cause: its family and subject in plain words. */
function subjectOf(p: ProblemRow): string {
  const body = p.text.replace(/^Agents lack something:\s*/, '');
  const rest = body.slice(problemTitle(p.text).replace(/…$/, '').length).replace(/^[.,:]\s*/, '');
  return rest.length > 160 ? `${rest.slice(0, 157)}…` : rest;
}

function ProblemDetail(props: { p: ProblemRow; onClose?: () => void; reload: () => void }) {
  const p = () => props.p;
  const [, go] = useLocation();
  const full = useOp('problem_get', () => ({ id: p().id }));
  const conv = () => full.data?.problem.conversationId ?? p().conversationId ?? undefined;
  const [err, setErr] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [action, setAction] = createSignal<'retry' | 'resume'>();
  const [receipt, setReceipt] = createSignal('');
  const retried = () => receipt().startsWith('Retry ');

  const fresh = () => online.value && full.state === 'current' && !full.error && !full.stale;
  const canRetry = () => fresh() && full.data?.canRetryPausedOwner;
  const canResume = () => fresh() && full.data?.canResumeOwner;
  const recover = async (kind: 'retry' | 'resume') => {
    const record = full.data?.problem;
    if (action() || !record || (kind === 'retry' ? !canRetry() : !canResume() || !record.ownerBotId)) return;
    setAction(kind);
    setErr('');
    setReceipt('');
    try {
      if (kind === 'retry') {
        const reply = await op('problem_recover', { id: record.id, action: 'retry', reason: 'Operator retried while owner bot is paused' });
        setReceipt(reply.executionId ? 'Retry queued' : 'Retry requested');
      } else {
        await op('bot_pause', { botId: record.ownerBotId!, paused: false });
        setReceipt(`${record.ownerName ?? 'Owner bot'} resumed`);
      }
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    } finally {
      await full.refresh().catch(() => {});
      props.reload();
      setAction(undefined);
    }
  };
  const send = async (text: string) => {
    setErr(''); setBusy(true);
    try { await op('problem_talk', { id: p().id, text, requestId: crypto.randomUUID() }); full.reload(); props.reload(); }
    catch (e) { setErr(e instanceof Error ? e.message : String(e)); }
    finally { setBusy(false); }
  };
  return (
    <article class="detail stack" data-ui="detail" tabindex={-1} aria-label={p().code}>
      <DetailHead crumb={`system · problems · ${p().code}`} title={p().count > 1 ? `${problemTitle(p().text)} ×${p().count}` : problemTitle(p().text)} onClose={hasWorkOrigin() ? () => closeWork("/problems") : props.onClose} />
      <KvRow icon="bot" label={p().ownerName ?? 'No bot owns it'} meta={<span class="muted">{p().note}</span>}
        value={<span>{p().state === 'closed' ? `Closed · ${p().closeReason ?? 'cleared'}` : phaseOf(p()).text}</span>} />
      <Show when={p().waitsFor}>{what => <KvRow icon="clock" label="Waits for" value={<span>{what()}{p().snoozedUntil ? `, until ${moment(t(p().snoozedUntil!), Date.now())}` : ''}</span>} />}</Show>
      <Show when={linksOf(p()).length}>
        <DetailSection title="Links">
          <For each={linksOf(p())}>{l => <KvRow icon="link" label={l.label} value={<a href={l.href} target="_blank" rel="noreferrer">Open</a>} />}</For>
        </DetailSection>
      </Show>
      <Show when={full.data?.problem.ownerPaused || receipt()}>
        <ProblemNotice severity="warning" title={problemTitle(p().text)}
          facts={`${p().code} · ${full.data?.problem.ownerPaused ? 'Owner bot paused' : 'Owner active'}`}
          actions={[
            ...(canRetry() || retried() ? [{ label: retried() ? receipt() : action() === 'retry' ? 'Retrying…' : 'Retry',
              primary: !retried(), onClick: () => { if (!retried()) void recover('retry'); } }] : []),
            ...(canResume() ? [{ label: action() === 'resume' ? 'Resuming…' : `Resume ${p().ownerName ?? 'owner bot'}`, onClick: () => void recover('resume') }] : []),
          ]} />
        <p role="status">{receipt()}</p>
      </Show>
      <Show when={full.error}><ErrorBanner text={full.error!} onRetry={full.reload} /></Show>
      <Show when={full.data?.problem.questionId}>{id =>
        <Button label="Open decision" icon="circle-question-mark" onClick={() => go('/questions/' + encodeURIComponent(id()))} />
      }</Show>
      <Show when={err()}><ErrorBanner text={err()} /></Show>
      <Show when={conv()} fallback={
        <DetailSection title="Conversation">
          <p class="muted">{p().text}</p>
          <Show when={p().ownerBotId && p().state === 'open'} fallback={<p class="muted">{p().state === 'closed' ? 'Closed: nothing to tell its bot.' : 'Give a bot the problems duty and it takes this one.'}</p>}>
            <Composer placeholder={`Tell ${p().ownerName ?? 'the bot'}…`} disabledReason={busy() ? 'Sending' : undefined} draftKey={`problem:${p().id}`} onSend={send} />
          </Show>
        </DetailSection>
      }>{id => <SessionView id={id()} frame="conversations" />}</Show>
    </article>
  );
}
