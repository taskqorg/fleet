// System › Problems (docs/design-system/pages/system.md, Q-FLT-2422 / Q-FLT-2423): open problems grouped by priority
// (Needs you, Stuck / failing, Other open problems, Snoozed) using the shared responsibility projection;
// the opened problem shows next step, confirmed action, wait exits, assigned duty and its owner's conversation.
import { createMemo, createSignal, For, Show } from 'solid-js';
import {
  Button, Composer, DetailHead, DetailSection, Empty, ErrorBanner, ProblemRow as ProblemNotice, GapRow, GroupHeader, Icon, KvRow, ListDetail, OfflineMarker,
  ShellStatus, Skeleton, day, dayStart, moment, useTick, type Tone,
} from '../../../packages/ui/src/index.ts';
import { online, op } from '../api.ts';
import { feedState } from '../feed.ts';
import { closeWork, hasWorkOrigin, useLocation, useSearch } from '../router.ts';
import { outsideFocus } from '../prefs.ts';
import { MenuViewPresets } from '../personal-menu.tsx';
import { useOp } from '../store.ts';
import { SessionView } from './session.tsx';
import type { ProblemRow, ProblemUpdateRequest } from '../../../contracts/generated/ops.ts';
import { problemPath as path, problemTitle } from './problem-signals.ts';
import {
  problemAssignedDutyLabel, problemConfirmedActionLabel, problemGroupKey, problemNextStepLabel,
  problemQuestionButtonLabel, problemQuestionTarget, problemResponsibilityChip, problemWaitExitLabels,
  type ProblemGroupKey,
} from './problem-responsibility.ts';

const t = (s?: string | null) => (s ? Date.parse(s) : NaN);
const isLiveConfirmed = (r: { state: string; error: string | null; stale: boolean }) =>
  online.value && feedState.value === 'live' && r.state === 'current' && !r.error && !r.stale;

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

type GroupDef = { id: ProblemGroupKey; label: string; tone: Tone };

const GROUP_DEFS: readonly GroupDef[] = [
  { id: 'needs_you', label: 'Needs you', tone: 'attention' },
  { id: 'stuck', label: 'Stuck / failing', tone: 'danger' },
  { id: 'open', label: 'Other open problems', tone: 'neutral' },
  { id: 'snoozed', label: 'Snoozed', tone: 'neutral' },
];

function groupIdsOf(rows: readonly ProblemRow[]): Record<ProblemGroupKey, string[]> {
  const by: Record<ProblemGroupKey, string[]> = {
    needs_you: [],
    stuck: [],
    open: [],
    snoozed: [],
  };
  for (const row of rows) by[problemGroupKey(row)].push(row.id);
  return by;
}

export function Problems(p: { id?: string; canSnooze: boolean; onOpen: (path: string) => void }) {
  const search = useSearch();
  const [, go] = useLocation();
  const query = createMemo(() => new URLSearchParams(search()));
  const outside = () => query().get('scope') === 'outside';
  const listHref = () => '/problems' + (search() ? '?' + search() : '');
  const rowHref = (code: string) => path(code) + (search() ? '?' + search() : '');
  const read = useOp('problems_list', () => ({
    state: 'open', includeSnoozed: true, limit: 200,
    minSeverity: query().get('severity') === 'critical' ? 'critical' : undefined,
  }), { liveObservation: true });
  const tick = useTick(60_000);
  const now = () => tick();
  const listConfirmed = () => isLiveConfirmed(read);
  const rows = createMemo(() => (read.data?.problems ?? []).filter(x => !outside() || outsideFocus(x.projectId)));
  const byId = createMemo(() => new Map(rows().map(x => [x.id, x])));
  const active = createMemo(() => rows().filter(x => x.phase !== 'snoozed'));
  const groupedIds = createMemo(() => groupIdsOf(rows()));
  const [folded, setFolded] = createSignal<Record<string, boolean>>({});
  const isFolded = (id: string) => folded()[id] ?? (id === 'snoozed');
  const listed = createMemo(() => rows().find(x => x.code === p.id || x.id === p.id));
  // A closed problem (a link from a conversation or History) is read on its own.
  const single = useOp('problem_get', () => (p.id && read.data && !listed() ? { id: p.id } : null), { liveObservation: true });
  const open = createMemo(() => listed() ?? single.data?.problem);
  const idle = createMemo(() =>
    active().find(x => x.phase === 'stuck')
    ?? byId().get(groupedIds().needs_you[0] ?? '')
    ?? active().find(x => listConfirmed() && x.responsibility?.activity === 'running')
    ?? active()[0]);
  const when = (s: string) => { const at = t(s); return dayStart(at) === dayStart(now()) ? moment(at, now()) : day(at, now()); };
  let panel: HTMLElement | undefined;
  const unsnooze = useProblemPhaseUpdate(read.refresh, () => panel);
  // Close removes the focused button with the detail: hand focus back to the row, or to the panel once the row is gone.
  const close = () => {
    const href = rowHref(open()?.code ?? p.id!);
    p.onOpen(listHref());
    requestAnimationFrame(() => (panel?.querySelector<HTMLElement>(`a[href="${CSS.escape(href)}"]`) ?? panel)?.focus());
  };

  const list = (
    <>
      <ShellStatus><OfflineMarker state={read.state} now={now()} /></ShellStatus>
      <Show when={read.error}>{error => <ErrorBanner text={error()} onRetry={read.reload} />}</Show>
      <Show when={read.data} fallback={<Show when={!read.error}><Skeleton rows={8} /></Show>}>
        <section class="panel stack" aria-label="Problems" tabindex={-1} ref={el => { panel = el; }}>
          <Button label={outside() ? 'All scope' : 'Outside focus'} kind="quiet" onClick={() => {
            const next = new URLSearchParams(query());
            if (outside()) next.delete('scope'); else next.set('scope', 'outside');
            go('/problems' + (next.size ? '?' + next : ''));
          }} />
          <Button label="Critical" kind="quiet" pressed={query().get('severity') === 'critical'} onClick={() => {
            const next = new URLSearchParams(query());
            if (next.get('severity') === 'critical') next.delete('severity'); else next.set('severity', 'critical');
            go('/problems' + (next.size ? '?' + next : ''));
          }} />
          <MenuViewPresets name="problems" />
          <p><b>{rows().length.toLocaleString('en')} {rows().length === 1 ? 'problem' : 'problems'}</b></p>
          <Show when={unsnooze.error()}>{error => <ErrorBanner text={error()} />}</Show>
          <Show when={rows().length} fallback={<Empty text="No open problem: nothing is failing that a bot does not already handle." />}>
            <For each={GROUP_DEFS}>{g => {
              const ids = () => groupedIds()[g.id];
              return (
                <Show when={ids().length}>
                  <div class="stack">
                    <GroupHeader icon="circle-alert" label={g.label} count={ids().length} tone={g.tone} open={!isFolded(g.id)}
                      onToggle={() => setFolded(f => ({ ...f, [g.id]: !isFolded(g.id) }))} />
                    <Show when={!isFolded(g.id)}>
                      <ul class="gap-rows" aria-label={g.label}>
                        <For each={ids()}>{id => {
                          const x = () => byId().get(id)!;
                          return (
                            <GapRow name={x().count > 1 ? `${problemTitle(x().text)} ×${x().count}` : problemTitle(x().text)}
                              detail={problemConfirmedActionLabel(x(), listConfirmed())}
                              chip={problemResponsibilityChip(x(), listConfirmed())}
                              fact={x().phase === 'snoozed'
                                ? (x().snoozedUntil ? `Until ${when(x().snoozedUntil!)}` : 'Until cleared')
                                : when(x().phaseAt)}
                              factTip={x().phase === 'snoozed' && x().snoozedUntil ? moment(t(x().snoozedUntil), now()) : `changed ${moment(t(x().phaseAt), now())}`}
                              href={rowHref(x().code)} current={x().id === open()?.id} onOpen={() => p.onOpen(rowHref(x().code))}
                              action={<Show when={x().phase === 'snoozed' && p.canSnooze}>
                                <Button label="Unsnooze" name={`Unsnooze ${problemTitle(x().text)}`} kind="quiet" disabledReason={unsnooze.busy() ? 'Updating problem' : undefined}
                                  onClick={() => void unsnooze.update({ id: x().id, phase: 'new' })} />
                              </Show>} />
                          );
                        }}</For>
                      </ul>
                    </Show>
                  </div>
                </Show>
              );
            }}</For>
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
            <DetailHead crumb="system · problems" title={p.id} onClose={close} />
            <Show when={read.data && (single.data || single.error)} fallback={<Skeleton rows={6} />}><Empty text={`${p.id} is not yours to see.`} /></Show>
          </article>
        }>{_ => <ProblemDetail p={open()!} confirmed={listed() ? listConfirmed() : isLiveConfirmed(single)} onClose={close} reload={read.reload} />}</Show>
      ) : undefined}
      idle={<Show when={idle()?.id} keyed fallback={<Show when={read.data}><Empty text="Bots have nothing to fix right now." /></Show>}>
        {_ => <ProblemDetail p={idle()!} confirmed={listConfirmed()} reload={read.reload} />}
      </Show>}
    />
  );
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

function ProblemDetail(props: { p: ProblemRow; confirmed: boolean; onClose?: () => void; reload: () => void }) {
  const base = () => props.p;
  const [, go] = useLocation();
  const full = useOp('problem_get', () => ({ id: base().id }), { liveObservation: true });
  const p = () => full.data?.problem ?? base();
  const conv = () => p().conversationId ?? undefined;
  const [err, setErr] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [action, setAction] = createSignal<'retry' | 'resume'>();
  const [receipt, setReceipt] = createSignal('');
  const retried = () => receipt().startsWith('Retry ');
  const exits = createMemo(() => problemWaitExitLabels(p()));
  const questionTarget = () => problemQuestionTarget(p());

  const fresh = () => isLiveConfirmed(full);
  const detailConfirmed = () => (full.data ? fresh() : props.confirmed);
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
      <Show when={p().state === 'open'} fallback={
        <KvRow icon="bot" label="Assigned duty" value={<span>Closed · {p().closeReason ?? 'cleared'}</span>} />
      }>
        <dl class="problem-resp" aria-label="Responsibility">
          <div class="problem-resp-row">
            <dt>Next step</dt>
            <dd>{problemNextStepLabel(p(), detailConfirmed())}</dd>
          </div>
          <div class="problem-resp-row">
            <dt><Icon name="activity" /><span>Confirmed action</span></dt>
            <dd>{problemConfirmedActionLabel(p(), detailConfirmed())}</dd>
          </div>
          <div class="problem-resp-row">
            <dt><Icon name="clock" /><span>Wait ends when</span></dt>
            <dd class="problem-resp-exits">
              <For each={exits()}>{line => <span>{line}</span>}</For>
            </dd>
          </div>
        </dl>
        <KvRow icon="bot" label="Assigned duty" value={<span>{problemAssignedDutyLabel(p())}</span>} />
      </Show>
      <Show when={p().note}>{note => (
        <DetailSection title="Latest note">
          <p>{note()}</p>
        </DetailSection>
      )}</Show>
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
      <Show when={questionTarget()}>{target =>
        <Button label={problemQuestionButtonLabel(p())} icon="circle-question-mark" onClick={() => go('/questions/' + encodeURIComponent(target()))} />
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
