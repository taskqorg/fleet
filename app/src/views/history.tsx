// History (docs/designs/fleet-history.md, docs/design-system/pages/history.md): what happened in Fleet, newest first. One
// list for every scope: the History page reads everything, a section its own (Lab: section lab), an object its own
// (taskId, sessionId, hostId, botId, experimentId). Data: history_view; its first page rereads on activity changes and
// older pages load on scroll (OR-65). Every event is its own row; Fold repeats asks
// the server to fold them with ×N. The time is rightmost (OR-64).
import { createMemo, For, Show } from 'solid-js';
import { useLocation, useSearch } from '../router.ts';
import {
  glossary,
  AgeChip, Button, Empty, ErrorBanner, Icon, InfiniteList, LiveRow, PickMenu, Skeleton, WorkFacts, agentLabel, day, dayStart, harnesses, hostLabel, peerFence, type Life,
} from '../../../packages/ui/src/index.ts';
import type { Ops } from '../api.ts';
import { useOpPages } from '../op-pages.ts';
import { useOp } from '../store.ts';
import { scopeIds } from '../prefs.ts';
import { useHostName } from '../host-names.ts';
import { problemPath, problemTitle } from './problem-signals.ts';

type Req = Ops['history_view']['request'];
type Entry = Ops['history_view']['reply']['entries'][number];

/** An entry's outcome in the one state vocabulary (OR-55); a plain record (a change, a created task) is neutral. */
const LIFE: Record<Entry['outcome'], Life> = { ok: 'done', failed: 'failed', stopped: 'stopped', waiting: 'waiting', running: 'working', info: 'asleep' };
const TASK_WORDS: Record<string, string> = { in_progress: 'in progress', completed: 'done', cancelled: 'cancelled', waiting: 'waiting', paused: 'paused', failed: 'failed', queued: 'queued' };

/** What happened to a run. A start that failed on one host names it: the run moved on, so it is no failure. */
export const runVerb = (e: Entry, hostName: (id: string) => string) =>
  e.outcome === 'info' && e.hostId ? e.verb.replace('start failed', `start failed on ${hostName(e.hostId)}`) : e.verb;

/** What a run is called when it has no title (execution kinds, as the entity card names them). */
const RUN_WORDS: Record<string, string> = { agent_run: 'agent run', pipeline_run: 'pipeline run', pipeline_step: 'pipeline step', child_agent: 'child agent', tool_run: 'tool run', host_job: '' };
const KIND_WORDS: Record<Entry['kind'], string> = { run: glossary.run.label.toLowerCase(), task: 'task', question: 'question', lab: 'experiment', settings: 'settings', access: 'access grant', delivery: 'delivery', release: 'release', problem: 'problem', conversation: glossary.conversation.label.toLowerCase(), call: glossary.externalAgent.label };

/** The subject's words when it has no title: its kind, never its id (OR-38). */
function untitled(e: Entry): string {
  const k = e.detail?.executionKind;
  return e.kind === 'run' && typeof k === 'string' && k in RUN_WORDS ? RUN_WORDS[k] : KIND_WORDS[e.kind] ?? '';
}

/** A failure's stored code, or its HTTP status, in a few words. A value outside these tables adds nothing. */
const FAILED_WORDS: Record<string, string> = {
  nothing_delivered: 'nothing delivered', 'query-refused': 'query refused', 'bad-query': 'query refused',
};
const SQL_WORDS: Record<string, string> = {
  '42703': 'unknown column', '42P01': 'unknown table', '42883': 'unknown function', '42501': 'no permission',
  '42601': 'syntax error', '22P02': 'invalid value',
};
const STATUS_WORDS: Record<string, string> = {
  400: 'wrong input', 401: 'no access', 403: 'no access', 404: 'not found', 409: 'conflict', 413: 'too large', 429: 'too many calls',
  500: 'internal error', 502: 'service failed', 503: 'service unavailable', 504: 'timed out',
};
/** What an external agent's failed call asked for, by code, and why it failed. */
export function failedReason(e: Entry): string {
  const d = e.detail ?? {}, sql = SQL_WORDS[String(d.sqlState)];
  const why = FAILED_WORDS[String(d.errorCode ?? d.problem)] ?? STATUS_WORDS[String(d.status)];
  return [d.asked, why && sql ? `${why}: ${sql}` : why].filter(Boolean).join(' · ');
}

/** Why a task was held, paused or cancelled, or a host's update did not succeed, as given then, a review's own summary
 *  of its verdict, or why a run was placed there or found no place; an entry written before reasons were kept has none. */
function stopReason(e: Entry): string {
  const why = e.kind === 'task' || e.kind === 'release' || e.kind === 'delivery' || e.kind === 'run' ? e.detail?.reason : undefined;
  return why === 'fplan' ? "waits for the owner's agreement round (fplan)" : typeof why === 'string' ? why : '';
}
export const taskWord = (e: Entry) => (e.detail?.held ? 'held' : TASK_WORDS[e.verb] ?? e.verb);

/** The task code that a row's title already shows, alone or after its conversation's code, so the signature leaves it out
 *  (docs/contracts/signature.md, rule 11). */
export const shownTaskCode = (title: string) => title.match(/^(?:C-[A-Z0-9]+-\d+ · )?(T-[A-Z0-9]+-\d+)(?= )/)?.[1];

// Hub call titles can carry an alias from an older coordinator. Just now can omit the prefix in its rows.
const externalCallTitle = `${glossary.externalAgent.label} · `;
const callTitlePrefixes = [externalCallTitle, ...glossary.externalAgent.aliases.map(label => `${label} · `)];
export function historyTitle(e: Entry, omitAgent = false): string {
  if (e.kind !== 'call') return e.title;
  const prefix = callTitlePrefixes.find(label => e.title.startsWith(label));
  return prefix ? (omitAgent ? '' : externalCallTitle) + e.title.slice(prefix.length) : e.title;
}

/** The row's sentence: the subject's title and what happened to it. A changed setting or access, a host's release and
 *  Fleet's own delivery steps come with their words from history_view. */
export function historyText(e: Entry, hostName: (id: string) => string = id => id): string {
  const what = historyTitle(e) || untitled(e);
  if (e.kind === 'task' && e.detail?.field === 'live_check_attached') {
    const v = (e.detail.value ?? {}) as Record<string, unknown>;
    return `${what}: live check made outside Fleet ${String(v.outcome ?? '')}, ${v.counted ? 'counted as proof' : 'not counted'}: ${String(v.observed ?? '')}`;
  }
  if (e.kind === 'task' && e.detail?.field === 'review-replan') {
    // Fleet narrowed the task itself after review stopped converging: what was dropped and any Held follow-up.
    const v = (e.detail.value ?? {}) as Record<string, unknown>, list = (k: string) => (Array.isArray(v[k]) ? v[k] as string[] : []);
    const dropped = list('Dropped'), follow = list('FollowUps'), total = Math.max(Number(v.DroppedTotal ?? 0), dropped.length), more = total - dropped.length;
    // Counts and follow-up codes lead (short), then the dropped lines clipped to 60 characters, then the summary; the row ellipsizes the tail.
    const clip = (x: string) => (x.length > 60 ? `${x.slice(0, 59)}…` : x);
    return `${what}: replan applied by Fleet. ${total ? `Dropped ${total}.` : 'Nothing dropped.'}${follow.length ? ` Follow-up: ${follow.join(', ')}.` : ''}${total ? ` ${dropped.map(clip).join('; ')}${more ? `; and ${more} more` : ''}.` : ''} ${String(v.Change ?? '')}`;
  }
  if (e.kind === 'task' && e.verb === 'edited') {
    const fields = Array.isArray(e.detail?.value) ? (e.detail.value as string[]).map(f => f.replace(/[A-Z]/g, x => ' ' + x.toLowerCase())) : [];
    return `${what} edited${fields.length ? `: ${fields.join(', ')}` : ''}`;
  }
  if (e.kind === 'task' && e.verb === 'dependency changed') {
    const { from, to, reason } = e.detail ?? {};
    const change = from && to ? `waits for ${to} instead of ${from}` : to ? `waits for ${to}` : `no longer waits for ${from ?? 'another task'}`;
    return `${what} ${change}${reason ? `: ${reason}` : ''}`;
  }
  if (e.kind === 'task') {
    const why = stopReason(e), word = e.verb === 'created' ? e.detail?.held ? 'created, held' : 'created' : taskWord(e);
    return `${what} ${word}${why && `: ${why}`}`;
  }
  if (e.kind === 'release' && e.detail?.field === 'update') {
    const why = stopReason(e);
    return `${what}${e.hostId ? ` on ${hostName(e.hostId)}` : ''} ${e.verb}${why && `: ${why}`}`;
  }
  if (e.kind === 'delivery') {
    const why = stopReason(e);
    return `${what} ${e.verb}${why && `: ${why}`}`;
  }
  if (e.kind === 'question') return `Question ${e.verb}: ${what}`;
  if (e.kind === 'problem') {
    const how = e.detail?.value;
    return `Problem ${e.verb}${e.verb === 'closed' && typeof how === 'string' ? `, ${how.replaceAll('-', ' ')}` : ''}: ${what.replace(/^(P-\d+ )?([\s\S]*)$/, (_, code = '', text) => code + problemTitle(text))}`;
  }
  // Who wrote is the row's signature; the conversation, which the row opens, has the full text.
  if (e.kind === 'conversation' && e.verb === 'wrote') return `Message in ${what}: ${String(e.detail?.text ?? '')}`;
  if (e.kind === 'conversation') return `Conversation ${e.verb}: ${what}`;
  if (e.kind === 'lab') return `${what} ${e.verb === 'decided' ? 'decided' : e.verb}`;
  if (e.kind === 'run' && e.verb === 'trials') {
    // An experiment's trials in one entry (history_view folds them): how many, and how they stand.
    const d = e.detail ?? {}, c = (k: string) => (typeof d[k] === 'number' ? d[k] as number : 0);
    const parts = [`${e.n} ${e.n === 1 ? 'trial' : 'trials'}`, ...(['running', 'finished', 'failed', 'stopped'] as const).filter(k => c(k) > 0).map(k => `${c(k)} ${k}`)];
    return `${e.title.replace(/ trial$/, '')}: ${parts.join(', ')}`;
  }
  if (e.kind === 'call') {
    const reason = e.outcome === 'failed' ? failedReason(e) : '';
    return `${what} ${e.verb}${reason && ` · ${reason}`}`;
  }
  if (e.kind === 'run') {
    // A host job names its host; an untitled run (written before fleet_activity named it) its harness.
    if (e.detail?.executionKind === 'host_job') {
      const on = e.hostId ? ` on ${hostName(e.hostId)}` : '';
      return e.title && e.title !== 'Host job' ? `${e.title} · host job ${e.verb}${on}` : `Host job ${e.verb}${on}`;
    }
    const harness = typeof e.detail?.harness === 'string' ? e.detail.harness : null;
    if (e.verb === 'placed' || e.verb === 'not placed') {
      const why = stopReason(e), agent = [harnesses[harness ?? '']?.label ?? harness, agentLabel(typeof e.detail?.model === 'string' ? e.detail.model : undefined)].filter(Boolean).join(' ');
      return `${what} ${e.verb}${e.hostId ? ` on ${hostName(e.hostId)}` : ''}${agent && ` with ${agent}`}${why && `: ${why}`}`;
    }
    return `${e.title || (harness ? `${harness} run` : 'Run')} ${runVerb(e, hostName)}`;
  }
  return `${what} ${e.verb}`;
}

/** Where a row opens: the object it belongs to, most specific first. Inside an object's own history (a task's tab) a
 *  row opens what it adds there, the conversation, rather than the object already open. */
export function historyPath(e: Entry, inside?: 'task'): string | null {
  if (e.kind === 'question' && e.subject.startsWith('question:') && e.section !== 'system') {
    return '/questions/' + encodeURIComponent(e.subject.slice('question:'.length));
  }
  if (e.kind === 'conversation' && e.sessionId) return `/conversations/${encodeURIComponent(e.sessionId)}`;
  if (e.kind === 'problem') return problemPath(e.subject.slice('problem:'.length));
  if (e.taskId && inside !== 'task') return `/tasks/${encodeURIComponent(e.taskId)}`;
  if (e.experimentId) return `/lab/${encodeURIComponent(e.experimentId)}`;
  if (e.sessionId) return `/conversations/${encodeURIComponent(e.sessionId)}`;
  if (e.hostId) return `/hosts/${encodeURIComponent(e.hostId)}`;
  return null;
}

/** A day heading's words (board screens/history.bl): Today, Yesterday, else the date. */
const dayLabel = (t: number, now: number) => t >= dayStart(now) ? 'Today' : t >= dayStart(now, -1) ? 'Yesterday' : day(t, now);

/** The rows of a history list: state icon, sentence, actor and ×N, age rightmost; with days, a heading where the day
 *  changes; still (Live's wall) opens nothing. */
export function HistoryRows(p: { entries: readonly Entry[]; inside?: 'task'; days?: boolean; compactLive?: boolean; relatedTaskId?: string; still?: boolean; groupedFinished?: boolean; trackReturns?: boolean; experimentCode?: (id: string) => string | null | undefined }) {
  const hostName = useHostName();
  const [, go] = useLocation();
  const fence = createMemo(() => peerFence(p.entries.map(e => e.verb === 'trials' ? 1 : e.n)));
  const now = Date.now();
  return <For each={p.entries}>{(e, i) => {
    const to = () => {
      if (!p.experimentCode || !e.experimentId) return historyPath(e, p.inside);
      const code = p.experimentCode(e.experimentId);
      return code ? `/lab/${encodeURIComponent(code)}` : null;
    };
    const open = to() && !p.still ? () => { const href = to(); if (href) go(href); } : undefined;
    const returnKey = p.trackReturns ? `history:${e.seq}` : undefined;
    const attempts = e.verb === 'trials' ? 1 : e.n;
    if (p.compactLive) {
      const sentence = p.groupedFinished ? historyTitle(e) : historyText(e, hostName);
      const verb = e.kind === 'task' && e.verb !== 'created' ? taskWord(e) : e.verb;
      const simple = e.title && (sentence === e.title + ' ' + verb || !p.groupedFinished && !!stopReason(e));
      const subject = simple ? e.title : sentence;
      const code = subject.match(/^T-[A-Z0-9]+-\d+(?= )/)?.[0];
      const action = simple ? verb.replaceAll('_', ' ') : undefined;
      return <LiveRow kind="event" layout="work" related={!!p.relatedTaskId && e.taskId === p.relatedTaskId} state={LIFE[e.outcome]}
        code={code} title={code ? subject.slice(code.length + 1) : subject} stateLabel={e.verb}
        workStatus={action && action[0].toUpperCase() + action.slice(1)}
        returnKey={returnKey} onOpen={open}
        facts={<WorkFacts attempts={attempts} attemptsFence={fence()} by={e.signature} code={shownTaskCode(subject)} time={<AgeChip t={e.at} />} />} />;
    }
    const prev = i() > 0 ? p.entries[i() - 1] : null;
    const head = p.days && (!prev || dayStart(prev.at) !== dayStart(e.at));
    return <>
      <Show when={head}><li class="history-day" data-ui="history-day"><h3>{dayLabel(e.at, now)}</h3></li></Show>
      <LiveRow kind="event" at={e.at} state={LIFE[e.outcome]} text={p.groupedFinished ? historyTitle(e) : historyText(e, hostName)} returnKey={returnKey} onOpen={open} cls={stopReason(e) ? 'lr-whole' : undefined}
        facts={<WorkFacts attempts={attempts} attemptsFence={fence()} by={e.signature} code={shownTaskCode(e.title)} />} />
    </>;
  }}</For>;
}

/** A scoped history that loads on scroll: the History page and an object's History tab. */
export function HistoryFeed(p: { request: () => Req; label: string; inside?: 'task' }) {
  const paged = useOpPages('history_view', () => p.request(), {
    page: r => ({ rows: r.entries, next: r.nextCursor ?? null }), after: before => ({ before }), key: e => String(e.seq),
    range: e => [e.seq, e.firstSeq ?? e.seq],
  });
  const rows = createMemo(() => paged.pages.rows);
  return <Show when={paged.first.data || paged.first.error} fallback={<Skeleton rows={8} />}>
    <Show when={!paged.first.error || paged.first.data} fallback={<ErrorBanner text={`History did not load: ${paged.first.error}`} onRetry={() => paged.first.reload()} />}>
      <Show when={rows().length > 0} fallback={<Empty text="Nothing has happened here yet." />}>
        <InfiniteList pages={paged.pages} label={p.label} endLabel="Older entries">
          <ul class="live-list" data-ui="history-list"><HistoryRows entries={rows()} inside={p.inside} days /></ul>
        </InfiniteList>
      </Show>
    </Show>
  </Show>;
}

/** A section's newest entries for its empty detail pane, read by the section's own view (lab_view history); the heading
 *  opens the full scoped History. */
export function HistoryPreview(p: { entries: readonly Entry[] | undefined; to: string; experimentCode?: (id: string) => string | null | undefined }) {
  const [, go] = useLocation();
  return <Show when={(p.entries?.length ?? 0) > 0}>
    <section class="panel" aria-label="History" data-ui="history-preview">
      <header class="panel-h"><Icon name="history" /><h2>
        <a class="dsec-open" href={p.to} onClick={e => { if (!e.metaKey && !e.ctrlKey) { e.preventDefault(); go(p.to); } }}>History<Icon name="chevron-right" /></a>
      </h2></header>
      <ul class="live-list"><HistoryRows entries={p.entries!} experimentCode={p.experimentCode} /></ul>
    </section>
  </Show>;
}

// The History page's filters, kept in the address so a scope is a link (Lab's History heading opens ?section=lab).
export const HISTORY_KINDS = [
  { id: 'all', label: 'All' }, { id: 'run', label: glossary.run.plural }, { id: 'call', label: glossary.externalAgent.plural }, { id: 'task', label: 'Tasks' }, { id: 'question', label: 'Questions' },
  { id: 'lab', label: 'Lab' }, { id: 'settings', label: 'Settings' }, { id: 'access', label: 'Access' },
  { id: 'delivery', label: 'Delivery' }, { id: 'release', label: 'Releases' }, { id: 'problem', label: 'Problems' },
  { id: 'conversation', label: glossary.conversation.plural },
] as const;
export type KindTab = (typeof HISTORY_KINDS)[number]['id'];
/** The kinds a list asks for: one of them, or all, with or without Problems. */
export const kindsAsked = (kind: KindTab, hideProblems: boolean): Pick<Req, 'kinds' | 'excludeKinds'> =>
  kind !== 'all' ? { kinds: [kind] } : hideProblems ? { excludeKinds: ['problem'] } : {};
/** The kind chips, and a switch that leaves Problems, which come by the hundred a day, out of All. */
export function KindChips(p: { kind: KindTab; onKind: (k: KindTab) => void; hideProblems: boolean; onHideProblems: (on: boolean) => void }) {
  return <>
    <div class="presets" role="group" aria-label={glossary.kind.plural}>
      <For each={HISTORY_KINDS}>{k => <Button label={k.label} kind="quiet" pressed={p.kind === k.id} onClick={() => p.onKind(k.id)} />}</For>
    </div>
    <Show when={p.kind === 'all'}>
      <Button label="Hide Problems" icon="circle-alert" pressed={p.hideProblems} onClick={() => p.onHideProblems(!p.hideProblems)} />
    </Show>
  </>;
}
const PERIODS = [['', 'Any time'], ['1', 'Last hour'], ['24', 'Last 24 hours'], ['168', 'Last 7 days']] as const;
const SECTIONS = [['', 'All sections'], ['work', 'Work'], ['lab', 'Lab'], ['system', 'System']] as const;
const SCOPES = [
  { key: 'section', label: (v: string) => SECTIONS.find(([id]) => id === v)?.[1] ?? v },
  { key: 'taskId', label: (v: string) => `Task ${v}` }, { key: 'sessionId', label: (v: string) => `${glossary.conversation.label} ${v}` },
  { key: 'experimentId', label: (v: string) => `Experiment ${v}` }, { key: 'hostId', label: (v: string) => `Host ${v}` },
  { key: 'botId', label: (v: string) => `Bot ${v}` },
] as const;

export function History() {
  const [, go] = useLocation();
  const search = useSearch();
  const q = createMemo(() => new URLSearchParams(search()));
  const set = (key: string, value: string | null) => {
    const n = new URLSearchParams(q());
    if (value === null) n.delete(key); else n.set(key, value);
    const s = n.toString();
    go('/history' + (s ? '?' + s : ''), { replace: true });
  };
  const kind = createMemo<KindTab>(() => (HISTORY_KINDS.find(k => k.id === q().get('kind'))?.id ?? 'all'));
  const failed = createMemo(() => q().get('outcome') === 'failed');
  const folded = createMemo(() => q().get('fold') === '1');
  const request = createMemo<Req>(() => {
    // The header focus, as Live and every cross-project screen apply it (prefs scopeIds); one object's history is that
    // object's, whatever the focus. A host is a filter here, and the focus stays.
    const object = SCOPES.some(s => s.key !== 'section' && s.key !== 'hostId' && q().get(s.key));
    const r: Req = object ? {} : { ...scopeIds() };
    for (const s of SCOPES) { const v = q().get(s.key); if (v) (r as Record<string, string>)[s.key] = v; }
    Object.assign(r, kindsAsked(kind(), q().get('problems') === '0'));
    const actor = q().get('actor'), hours = Number(q().get('hours'));
    if (actor) r.actor = actor;
    if (hours > 0) r.since = Math.floor(Date.now() / 60_000 - hours * 60) * 60_000;
    if (failed()) r.outcome = 'failed';
    if (folded()) r.fold = r.foldCalls = true;
    return r;
  });
  const hosts = useOp('hosts_list', {}, { quiet: 30_000 });
  const people = useOp('people_list', {});
  const bots = useOp('bot_list', () => scopeIds(false), { quiet: 30_000 });
  const byName = (a: readonly [string, string], b: readonly [string, string]) => a[1].localeCompare(b[1]);
  const hostOptions = createMemo(() => [['', 'All hosts'] as const, ...(hosts.data?.hosts ?? []).map(h => [h.id, hostLabel(h)] as const).toSorted(byName)]);
  // A run is stored under its bot, one without a bot under its agent; the rest under the person or Fleet.
  const actorOptions = createMemo(() => [['', 'Anyone'] as const, ['fleet', 'Fleet'] as const,
    ['claude', 'Claude'] as const, ['codex', 'Codex'] as const, ['antigravity', 'Antigravity'] as const,
    ...(bots.data?.bots ?? []).map(b => [b.id, b.name] as const).toSorted(byName),
    ...(people.data?.people ?? []).filter(p => !p.machine).map(p => [String(p.email), String(p.name || p.email)] as const).toSorted(byName)]);
  // The object's readable name comes with the first page (scopeTitle); this read shares the feed's (one cache key).
  const first = useOp('history_view', () => request());
  const scope = createMemo(() => SCOPES.flatMap(s => {
    const v = q().get(s.key);
    if (!v) return [];
    return [{ key: s.key, label: s.key !== 'section' && first.data?.scopeTitle ? s.label(first.data.scopeTitle) : s.label(v) }];
  }));
  return (
    <div class="live" data-ui="history">
      <div class="fbar">
        <div class="fbar-line">
          <nav class="crumbs" aria-label="Scope">
            <a href="/history" onClick={e => { e.preventDefault(); go('/history'); }}>All</a>
            <For each={scope()}>{(s, i) => <>
              <Icon name="chevron-right" />
              <Show when={i() === scope().length - 1} fallback={<span>{s.label}</span>}>
                <span class="chip">{s.label}<Button label={`Widen: remove ${s.label}`} icon="x" iconOnly onClick={() => set(s.key, null)} /></span>
              </Show>
            </>}</For>
          </nav>
          <Button label="Time" icon="clock" kind="quiet" returnKey="history-time" onClick={e => go('/history/time', { retainSource: true, opener: e.currentTarget as HTMLElement })} />
        </div>
        <div class="fbar-line">
          <KindChips kind={kind()} onKind={k => set('kind', k === 'all' ? null : k)}
            hideProblems={q().get('problems') === '0'} onHideProblems={on => set('problems', on ? '0' : null)} />
          <PickMenu label={glossary.section.label} icon="list-filter" value={q().get('section') ?? ''} options={SECTIONS} onChange={v => set('section', v || null)} />
          <PickMenu label="Who" icon="bot" value={q().get('actor') ?? ''} options={actorOptions()} onChange={v => set('actor', v || null)} />
          <PickMenu label={glossary.eventHost.label} icon="panels-top-left" value={q().get('hostId') ?? ''} options={hostOptions()} onChange={v => set('hostId', v || null)} />
          <PickMenu label="Period" icon="clock" value={q().get('hours') ?? ''} options={PERIODS} onChange={v => set('hours', v || null)} />
          <Button label="Failed" icon="octagon-x" pressed={failed()} onClick={() => set('outcome', failed() ? null : 'failed')} />
          <Button label={glossary.fold.label} icon="layers-2" pressed={folded()} onClick={() => set('fold', folded() ? null : '1')} />
        </div>
      </div>
      <section class="panel">
        <HistoryFeed request={request} label="History" />
      </section>
    </div>
  );
}
