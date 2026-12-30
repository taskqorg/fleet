// History (docs/designs/fleet-history.md, docs/design-system/pages/history.md): what happened in Fleet, newest first. One
// list for every scope: the History page reads everything, a section its own (Lab: section lab), an object its own
// (taskId, sessionId, hostId, botId, experimentId). Data: history_view; its first page rereads on activity changes and
// older pages load on scroll (OR-65). Every event is its own row; Fold repeats asks
// the server to fold them with ×N. The time is rightmost (OR-64).
import type { JSX } from '@solidjs/web';
import { createEffect, createMemo, createSignal, createUniqueId, For, onCleanup, Show, untrack } from 'solid-js';
import { useLocation, useSearch } from '../router.ts';
import {
  glossary, historyKinds,
  AgeChip, Button, Empty, ErrorBanner, Icon, InfiniteList, LiveRow, Skeleton, WorkFacts, agentLabel, clock, day, dayStart, exact, harnesses, hostLabel, peerFence, plural, zone, type Life, type Pages,
} from '../../../packages/ui/src/index.ts';
import { readAccessLost, type Ops } from '../api.ts';
import { access } from '../access.ts';
import { useOpPages } from '../op-pages.ts';
import { useOp } from '../store.ts';
import { useSearchBox } from '../url.ts';
import { scopeIds } from '../prefs.ts';
import { MenuViewPresets } from '../personal-menu.tsx';
import { historyCondition, parseView } from '../../../packages/view-url/view-url.ts';
import { useHostName } from '../host-names.ts';
import { REFUSALS } from '../live-stall.ts';
import { HistorySearch, type SearchChoice } from './history-search.tsx';
import { HistoryEventCard } from '../../../packages/ui/src/controls/history-event-card.tsx';
import { HistoryScale } from '../../../packages/ui/src/controls/history-scale.tsx';
import { historyBucketCount, historyDay, historyWidth, historyDefaultSpan, historySelectionRange, type HistoryRange, type HistorySelection } from '../../../packages/ui/src/controls/history-period.ts';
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
const KIND_WORDS: Partial<Record<Entry['kind'], string>> = { run: glossary.run.label.toLowerCase(), task: 'task', question: 'question', lab: 'experiment', settings: 'settings', access: 'access grant', delivery: 'delivery', release: 'release', problem: 'problem', conversation: glossary.conversation.label.toLowerCase(), call: glossary.externalAgent.label };

/** The subject's words when it has no title: its kind, never its id (OR-38). */
function untitled(e: Entry): string {
  const k = e.detail?.executionKind;
  return e.kind === 'run' && typeof k === 'string' && k in RUN_WORDS ? RUN_WORDS[k] : KIND_WORDS[e.kind] ?? e.kind;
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

/** Why a start waits, without the list of every host's refusal. */
export const startWait = (e: Entry) => stopReason(e).split(REFUSALS)[0];

export const capital = (word: string) => word.charAt(0).toUpperCase() + word.slice(1);

export function runFailureReason(e: Entry): string {
  const detail = e.detail?.failure;
  return failedReason(e) || (typeof detail === 'string' ? detail : '') || stopReason(e);
}

export function callStatus(e: Entry): string {
  if (e.outcome === 'failed') return ['Failed', failedReason(e) || SQL_WORDS[String(e.detail?.sqlState)]].filter(Boolean).join(' · ');
  if (e.outcome === 'ok' && e.detail?.reads === true) return '';
  if (e.outcome === 'ok' && e.detail?.reads === false) return 'Changed';
  return capital(e.verb);
}

function historySentence(e: Entry, hostName: (id: string) => string): JSX.Element {
  if (e.kind === 'call') {
    const status = callStatus(e);
    const operation = historyTitle(e, true);
    return [operation, status].filter(Boolean).join(' · ');
  }
  const full = historyText(e, hostName);
  if (e.kind !== 'task' && e.kind !== 'delivery' && e.kind !== 'run') return full;
  if (e.kind === 'run' && ['placed', 'not placed', 'start failed, moved on'].includes(e.verb)) return full;
  if (e.kind === 'run' && e.outcome === 'failed' && e.title) {
    const why = runFailureReason(e).split('. ')[0].replace(/\.$/, '');
    if (why) return `${e.title} · ${capital(e.verb)}: ${why}`;
  }
  if (e.kind === 'delivery' && (e.verb.startsWith('review ') || e.verb.includes(':'))) return full;
  const word = e.kind === 'task' ? taskWord(e) : e.verb;
  return e.title && full === `${e.title} ${word}` ? `${e.title} · ${capital(word)}` : full;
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

/** Keep a disclosed event stationary as its list changes. Short panes need
 * temporary scroll room past the last row to absorb a prepend. */
export function useEventRowAnchor(opener: () => HTMLButtonElement | undefined) {
  let reserved: HTMLElement | undefined;
  let pending = false;
  const clear = () => {
    reserved?.removeAttribute('data-event-scroll-room');
    reserved?.style.removeProperty('--event-scroll-room');
    reserved = undefined;
  };
  onCleanup(clear);
  return {
    clear,
    beforeUpdate() {
      if (pending) return;
      const row = untrack(opener);
      const pane = row?.closest<HTMLElement>('.work-route:not([inert])');
      if (!pane || !row?.getClientRects().length) return;
      const top = row.getBoundingClientRect().top;
      pending = true;
      queueMicrotask(() => {
        pending = false;
        if (opener() !== row || !row.isConnected) {
          if (opener() === row) clear();
          return;
        }
        if (pane.inert) return;
        const target = Math.max(0, pane.scrollTop + row.getBoundingClientRect().top - top);
        if (target > pane.scrollHeight - pane.clientHeight) {
          pane.style.setProperty('--event-scroll-room', `${Math.ceil(target)}px`);
          pane.setAttribute('data-event-scroll-room', '');
          reserved = pane;
        }
        pane.scrollTop = target;
      });
    },
  };
}

/** The rows of a history list: state icon, sentence, actor and ×N, age rightmost; with days, a heading where the day
 *  changes; still (Live's wall) opens nothing. */
type EventFilter = NonNullable<Entry['filters']>[number];
type CardActions = {
  selected: (facet: EventFilter) => boolean;
  toggle: (facet: EventFilter) => void;
  around: (at: number, seq: number) => void;
  preload?: () => void;
};

/** Shared history_view inspection for lists on both routes. Only the server-supplied facets become conditions. */
export function InspectHistoryEvent(p: {
  id: string; entry: Entry; href: string | null; opener?: HTMLButtonElement;
  actions: CardActions; close: () => void; live?: boolean;
}) {
  const [, go] = useLocation();
  const facets = (fields: readonly EventFilter['field'][]) => fields.flatMap(field => {
    const value = p.entry.filters?.find(f => f.field === field);
    if (!value) return [];
    const label = field === 'sqlState' ? `SQLSTATE ${value.label}`
      : field === 'outcome' ? value.value === 'ok' ? 'Done' : capital(value.value)
      : field === 'whom' ? `for ${value.label}`
      : field === 'kind' ? eventKindLabel(value.value) ?? capital(value.label)
      : field === 'section' ? capital(value.label)
      : field === 'session' ? p.entry.kind === 'call' ? glossary.mcpSession.label : glossary.conversation.label
      : value.label;
    return [{ label, field: fieldLabel(field), selected: p.actions.selected(value), toggle: () => {
      if (!p.live) p.close();
      p.actions.toggle(value);
    } }];
  });
  const related = () => {
    const href = p.href;
    if (!href) return undefined;
    const label = ({ tasks: 'Open task', conversations: 'Open conversation', problems: 'Open Problem',
      questions: 'Open question', lab: 'Open experiment', hosts: 'Open host' } as Record<string, string>)[href.split('/')[1]] ?? 'Open related item';
    return { href, label, open: () => go(href, { retainSource: true, opener: p.opener }) };
  };
  const detailText = (key: string) => {
    const value = p.entry.detail?.[key];
    return typeof value === 'string' && value ? value : undefined;
  };
  const duration = () => {
    const ms = p.entry.detail?.ms;
    return typeof ms === 'number' && Number.isFinite(ms) && ms >= 0 ? ms : undefined;
  };
  const operation = () => !!detailText('tool');
  const signatureFacets = () => {
    const { agent, work, whom } = p.entry.signature ?? {};
    const represented = agent ? ['whom'] as const : whom && whom !== work ? ['anyRole'] as const : [];
    return facets(['agent', 'work', ...represented, 'host']);
  };
  return <HistoryEventCard id={p.id} at={p.entry.at} live={p.live}
    connection={detailText('connection')} status={detailText('status')} ms={duration()}
    failure={p.entry.kind === 'run' && p.entry.outcome === 'failed'
      ? p.live
        ? runFailureReason(p.entry) ? undefined : 'Failure reason unavailable'
        : detailText('failure') ?? (!stopReason(p.entry) ? 'Failure reason unavailable' : undefined)
      : undefined}
    filters={[facets([operation() ? 'operation' : 'kind', 'outcome', 'sqlState']), signatureFacets()]}
    more={facets(operation() ? ['kind', 'section', 'session'] : ['section', 'session'])}
    related={related()} around={() => {
      const { at, seq } = p.entry;
      if (!p.live) p.close();
      p.actions.around(at, seq);
    }} close={p.close} />;
}

export function HistoryRows(p: { entries: readonly Entry[]; card?: CardActions; inside?: 'task'; days?: boolean; compactLive?: boolean; relatedTaskId?: string; still?: boolean; groupedFinished?: boolean; trackReturns?: boolean; experimentCode?: (id: string) => string | null | undefined }) {
  const hostName = useHostName();
  const [, go] = useLocation();
  const fence = createMemo(() => peerFence(p.entries.map(e => e.verb === 'trials' ? 1 : e.n)));
  const now = Date.now();
  const [opened, setOpened] = createSignal<{ seq: number; opener: HTMLButtonElement }>();
  const anchor = useEventRowAnchor(() => opened()?.opener);
  const bySeq = createMemo(() => {
    const rows = p.entries;
    anchor.beforeUpdate();
    return new Map(rows.map(e => [e.seq, e]));
  });
  const close = () => {
    const opener = opened()?.opener;
    setOpened(undefined);
    anchor.clear();
    opener?.focus({ preventScroll: true });
  };
  const row = (entry: () => Entry, i: () => number, seq: number) => {
    const e = entry();
    const to = () => {
      const e = entry();
      if (!p.experimentCode || !e.experimentId) return historyPath(e, p.inside);
      const code = p.experimentCode(e.experimentId);
      return code ? `/lab/${encodeURIComponent(code)}` : null;
    };
    const open = to() && !p.still ? () => { const href = to(); if (href) go(href, { retainSource: p.trackReturns }); } : undefined;
    const returnKey = p.trackReturns ? `history:${e.seq}` : undefined;
    const attempts = () => entry().verb === 'trials' ? 1 : entry().n;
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
        facts={<WorkFacts attempts={attempts()} attemptsFence={fence()} by={e.signature} code={shownTaskCode(subject)} time={<AgeChip t={e.at} />} />} />;
    }
    const prev = () => i() > 0 ? p.entries[i() - 1] : null;
    const head = () => p.days && (!prev() || dayStart(prev()!.at) !== dayStart(entry().at));
    const card = p.card;
    const expanded = () => opened()?.seq === seq;
    const id = createUniqueId();
    const chosen = (button: HTMLButtonElement) => {
      if (expanded()) close();
      else {
        anchor.clear();
        setOpened({ seq, opener: button });
        card?.preload?.();
      }
    };
    return <>
      <Show when={head()}><li class="history-day" data-ui="history-day"><h3>{dayLabel(entry().at, now)}</h3></li></Show>
      <LiveRow kind="event" at={entry().at} state={LIFE[entry().outcome]}
        text={card ? historySentence(entry(), hostName) : p.groupedFinished ? historyTitle(entry()) : historyText(entry(), hostName)}
        returnKey={card ? `history:${seq}` : returnKey} onOpen={card ? chosen : open}
        cls={[card && 'history-disclosure', stopReason(entry()) && 'lr-whole'].filter(Boolean).join(' ')}
        controls={card && expanded() ? id : undefined} expanded={card ? expanded() : undefined}
        onKeyDown={card ? event => {
          if (event.key === 'Escape' && expanded()) {
            event.stopPropagation();
            close();
          }
        } : undefined}
        facts={<WorkFacts attempts={attempts()} attemptsFence={fence()} by={entry().signature} code={shownTaskCode(entry().title)} />}
        details={<Show when={expanded() ? card : undefined}>{actions =>
          <InspectHistoryEvent id={id} entry={entry()} href={to()} opener={opened()?.opener}
            actions={actions()} close={close} />
        }</Show>} />
    </>;
  };
  return p.card
    ? <For each={[...bySeq().keys()]}>{(seq, i) => {
      const entry = createMemo((previous: Entry | undefined) => bySeq().get(seq) ?? previous);
      return row(() => entry()!, i, seq);
    }}</For>
    : <For each={p.entries}>{(e, i) => row(() => e, i, e.seq)}</For>;
}

/** A scoped history that loads on scroll: the History page and an object's History tab. */
export function HistoryFeed(p: { request: () => Req | null; label: string; rollingSpan?: number; inside?: 'task'; trackReturns?: boolean; obscured?: boolean; busy?: boolean; card?: CardActions; leading?: (count: () => number | undefined, first: () => Ops['history_view']['reply'] | null, failed: () => boolean, pages: Pages<Entry>) => JSX.Element; empty?: () => JSX.Element }) {
  const request = createMemo(() => {
    const scope = p.request();
    return scope ? { ...scope, inspect: true } : null;
  });
  const paged = useOpPages('history_view', request, {
    opts: { cancelUnused: p.trackReturns },
    page: r => ({ rows: r.entries, next: r.nextCursor ?? null }), after: (before, first) => ({ before, ...first?.period }), key: e => String(e.seq),
    tail: (first, kept) => {
      const cursor = first.next!;
      const request = p.request();
      if (!request) return null;
      if (!request.eventTime && !/[\p{L}\p{N}\p{M}]/u.test(request.query ?? '') && !request.conditions?.length) {
        return kept[0].seq < cursor ? null : kept.filter(e => (e.firstSeq ?? e.seq) < cursor);
      }
      // Search cursors carry a sequence but order by event time, with sequence breaking ties.
      const boundary = first.rows.find(e => e.seq === cursor || e.firstSeq === cursor);
      if (!boundary) return null;
      const at = boundary.seq === cursor ? boundary.at : boundary.firstAt;
      const before = (time: number, seq: number) => time < at || time === at && seq < cursor;
      return before(kept[0].at, kept[0].seq) ? null : kept.filter(e => before(e.firstAt, e.firstSeq ?? e.seq));
    },
  });
  const displayed = createMemo<{ generation: number; rows: readonly Entry[]; days: boolean }>(previous => {
    const { state, generation } = access.value;
    const retained = p.trackReturns && previous?.generation === generation ? previous : undefined;
    const data = paged.first.data, bounds = data?.period ?? request();
    // Pinning a rolling window's start changes its measured length, but its selected scale still owns the headings.
    const span = p.rollingSpan ?? (bounds?.since == null ? Infinity : (bounds.until ?? Date.now()) - bounds.since);
    const days = span >= historyDay + 1000;
    return {
      generation, days: !data && retained ? retained.days : days,
      rows: state === 'open' && !readAccessLost(paged.first.status) ? data ? paged.pages.rows : retained?.rows ?? [] : [],
    };
  });
  const rows = () => displayed().rows;
  const scoped = scopedCard(() => {
    const r = p.request() ?? {};
    const params = new URLSearchParams();
    for (const key of OBJECT_KEYS) if (r[key]) params.set(key, r[key]!);
    if (r.section) params.set('section', r.section);
    if (r.kinds?.length === 1) params.set('kind', r.kinds[0]);
    if (r.excludeKinds?.includes('problem')) params.set('problems', '0');
    if (r.projectIds?.length === 1) params.append('condition', tokenFor({ field: 'project', value: r.projectIds[0], label: r.projectIds[0] }));
    return params;
  });
  const days = () => displayed().days;
  return <>
    {p.leading?.(() => paged.first.data ? rows().length : undefined, () => paged.first.data, () => !!paged.first.error, paged.pages)}
    <div hidden={p.obscured} class="history-feed-body"><Show when={paged.first.data || paged.first.error || rows().length} fallback={<Skeleton rows={8} />}>
      <Show when={!paged.first.error || paged.first.data && !readAccessLost(paged.first.status)} fallback={<ErrorBanner text={`History did not load: ${paged.first.error}`} onRetry={() => paged.first.reload()} />}>
        <Show when={rows().length > 0} fallback={p.empty?.() ?? <Empty text="Nothing has happened here yet." />}>
          <InfiniteList pages={paged.pages} label={p.label} endLabel="Older entries">
            <ul class="live-list" data-ui="history-list" aria-busy={p.busy || !paged.first.data ? 'true' : undefined}>
              <HistoryRows entries={rows()} inside={p.inside} days={days()} trackReturns={p.trackReturns}
                card={{ ...(p.card ?? scoped), preload: paged.pages.more }} />
            </ul>
          </InfiniteList>
        </Show>
      </Show>
    </Show></div>
  </>;
}

/** A section's newest entries for its empty detail pane, read by the section's own view (lab_view history); the heading
 *  opens the full scoped History. */
export function HistoryPreview(p: { entries: readonly Entry[] | undefined; to: string; experimentCode?: (id: string) => string | null | undefined }) {
  const [, go] = useLocation();
  const card = scopedCard(() => new URL(p.to, location.origin).searchParams);
  return <Show when={(p.entries?.length ?? 0) > 0}>
    <section class="panel" aria-label="History" data-ui="history-preview">
      <header class="panel-h"><Icon name="history" /><h2>
        <a class="dsec-open" href={p.to} onClick={e => { if (!e.metaKey && !e.ctrlKey) { e.preventDefault(); go(p.to); } }}>History<Icon name="chevron-right" /></a>
      </h2></header>
      <ul class="live-list"><HistoryRows entries={p.entries!} experimentCode={p.experimentCode} card={card} /></ul>
    </section>
  </Show>;
}

// The History page's filters, kept in the address so a scope is a link (Lab's History heading opens ?section=lab).
export type KindTab = 'all' | Entry['kind'];
export const HISTORY_KINDS: readonly { id: KindTab; label: string }[] = [
  { id: 'all', label: 'All' },
  ...Object.keys(historyKinds).map(key => {
    const id = key as Entry['kind'];
    const kind = historyKinds[id];
    if ('label' in kind) return { id, label: kind.label };
    const term = glossary[kind.term as keyof typeof glossary];
    return { id, label: 'plural' in term ? term.plural : term.label };
  }),
];
const eventKindLabel = (value: string) => HISTORY_KINDS.find(kind => kind.id === value)?.label;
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
const FIVE_MINUTES = String(historyDefaultSpan / 3_600_000);
const SECTIONS = [['work', 'Work'], ['lab', 'Lab'], ['system', 'System']] as const;
const OBJECT_KEYS = ['taskId', 'sessionId', 'experimentId', 'hostId', 'botId'] as const;

type Condition = NonNullable<Req['conditions']>[number];
type Suggestion = Ops['history_suggestions']['reply']['suggestions'][number];
type Term = { label: string; key: string; token: string; exclude?: boolean; editField?: Field };
type Field = Condition['field'] | 'section' | 'actor';
const FIELDS: Record<Field, string> = {
  kind: glossary.kind.label, agent: glossary.agentApp.label, work: glossary.work.label, whom: glossary.forWhom.label,
  project: 'Project', host: glossary.eventHost.label, operation: glossary.operation.label, outcome: glossary.outcome.label, session: 'Session',
  section: glossary.section.label, actor: 'Who',
  sqlState: 'SQL state', anyRole: glossary.anyRole.label, noAgent: glossary.noAgent.label,
};
const GROUPS: readonly (readonly [string, readonly Field[]])[] = [
  ['What', ['kind', 'operation', 'outcome', 'sqlState']],
  ['Who', ['actor', 'agent', 'work', 'whom', 'anyRole', 'noAgent']],
  ['Where & when', ['project', 'host', 'section', 'session']],
];
const localField = (f: Field) => f === 'section' || f === 'actor';
const fieldLabel = (field: Field) => FIELDS[field];
const readConditions = (params: URLSearchParams) => [...new Set(params.getAll('condition'))].map(readCondition).filter(c => c !== undefined);
const removeFrom = (params: URLSearchParams, term: Term) => params.delete(term.key, term.token);
const optionLabel = (options: readonly (readonly [string, string])[], value: string) => options.find(([id]) => id === value)?.[1];

function typedField(text: string): { field?: Field; prefix: string } {
  const typed = /^([\w &-]+):\s*(.*)$/.exec(text);
  if (!typed) return { prefix: text };
  const key = typed[1].trim().toLowerCase();
  const field = (Object.keys(FIELDS) as Field[]).find(f => (f.toLowerCase() === key || FIELDS[f].toLowerCase() === key ||
    (f === 'anyRole' || f === 'noAgent') && glossary[f].aliases.some(alias => alias.toLowerCase() === key)));
  return field ? { field, prefix: typed[2] } : { prefix: text };
}

function readCondition(token: string): (Condition & { label: string }) | undefined {
  const value = historyCondition(token);
  if (!value) return;
  const [name, id, label, exclude] = value;
  if (!Object.hasOwn(FIELDS, name)) return;
  const field = name as Field;
  return { field, value: id, label: field === 'kind' ? eventKindLabel(id) ?? label : label, exclude };
}

const tokenFor = (item: EventFilter, exclude = false) => JSON.stringify([item.field, item.value, item.label, exclude]);

function aroundEvent(params: URLSearchParams, at: number) {
  params.delete('hours');
  params.delete('buckets');
  params.set('since', String(Math.floor(at) - 300_000));
  params.set('until', String(Math.floor(at) + 300_000));
}

export function liveHistoryPath(at: number, facet?: EventFilter) {
  const params = new URLSearchParams();
  aroundEvent(params, at);
  if (facet) params.append('condition', tokenFor(facet));
  return '/history?' + params;
}

function scopedCard(scope: () => URLSearchParams): CardActions {
  const [, go] = useLocation();
  const apply = (change: (params: URLSearchParams) => void) => {
    const params = scope();
    if (!params.has('section') && !params.has('hours') && !OBJECT_KEYS.some(k => params.has(k))) params.set('hours', '0');
    change(params);
    go('/history?' + params, { retainSource: true });
  };
  return {
    selected: () => false,
    toggle: facet => apply(params => params.append('condition', tokenFor(facet))),
    around: at => apply(params => aroundEvent(params, at)),
  };
}

export function History() {
  const [, go] = useLocation();
  const search = useSearch();
  const q = createMemo(() => new URLSearchParams(search()));
  const setAddress = (n: URLSearchParams) => {
    const s = n.toString();
    go('/history' + (s ? '?' + s : ''), { replace: true });
  };
  const changeAddress = (change: (n: URLSearchParams) => void) => {
    const n = new URLSearchParams(q());
    change(n);
    setAddress(n);
  };
  const set = (key: string, value: string | null) => changeAddress(n => value === null ? n.delete(key) : n.set(key, value));
  const [text, setText] = useSearchBox(() => q().get('q') ?? undefined, value => set('q', value.trim() ? value : null));
  const [open, setOpen] = createSignal(false);
  const [field, setField] = createSignal<Field>();
  const [editing, setEditing] = createSignal<Term>();
  const [sessionsOpen, setSessionsOpen] = createSignal(false);
  const timezone = zone() || undefined;

  const kind = createMemo<KindTab>(() => HISTORY_KINDS.find(k => k.id === q().get('kind'))?.id ?? 'all');
  const typed = createMemo(() => typedField(q().get('q')?.trim() ?? ''));
  const selectedField = () => field() ?? typed().field;
  const failed = createMemo(() => q().get('outcome') === 'failed');
  const folded = createMemo(() => q().get('fold') === '1');
  const hours = createMemo(() => {
    const token = q().get('hours');
    if (token !== null) {
      const span = Math.round(Number(token) * 3_600_000);
      return span > 0 && span < 8.64e15 ? token : '0';
    }
    return q().get('section') || OBJECT_KEYS.some(key => q().get(key)) ? '0' : FIVE_MINUTES;
  });
  const absolute = createMemo<HistoryRange | undefined>(() => {
    const from = q().get('since'), to = q().get('until');
    if (from === null || to === null || !/^-?\d+$/.test(from) || !/^-?\d+$/.test(to)) return;
    const since = Number(from), until = Number(to);
    if (Number.isSafeInteger(since) && Number.isSafeInteger(until) && since < until
      && Math.abs(since) <= 8.64e15 && Math.abs(until) <= 8.64e15) return { since, until };
  });
  const rollingSpan = () => Math.round(Number(hours()) * 3_600_000);
  const [periodClock, setPeriodClock] = createSignal({ now: Date.now(), pinnedSince: undefined as number | undefined });
  const [previewing, setPreviewing] = createSignal(false);
  const [calendarDraft, setCalendarDraft] = createSignal<{ range?: HistoryRange }>();
  const [settledDraft, setSettledDraft] = createSignal<{ range?: HistoryRange }>();
  const [draftRowCount, setDraftRowCount] = createSignal<() => number | undefined>();
  const [draftRowsReady, setDraftRowsReady] = createSignal(false);
  createEffect(calendarDraft, draft => {
    if (!draft) { setSettledDraft(undefined); return; }
    const timer = setTimeout(() => setSettledDraft(draft), 120);
    return () => clearTimeout(timer);
  });
  const calendarRead = () => settledDraft() === calendarDraft() ? settledDraft() : undefined;
  const [timeReset, setTimeReset] = createSignal(0);
  const fromLive = history.state?.historyEvent;
  const [eventFocus, setEventFocus] = createSignal<{ at: number; seq: number; search: string; waiting?: HTMLButtonElement } | undefined>(
    Number.isFinite(fromLive?.at) && Number.isSafeInteger(fromLive?.seq)
      ? { at: fromLive.at, seq: fromLive.seq, search: untrack(q).toString() } : undefined,
  );
  let head: HTMLElement | undefined;
  let calendarScroll: number | undefined;
  const previewCalendar = (draft?: { range?: HistoryRange }) => {
    const current = period();
    if (draft && draft.range?.since === current?.since && draft.range?.until === current?.until) draft = undefined;
    if (!draft && !calendarDraft()) return;
    const pane = head?.closest<HTMLElement>('.work-route');
    if (draft && calendarScroll === undefined) calendarScroll = pane?.scrollTop;
    setCalendarDraft(draft);
    if (!draft) {
      const top = calendarScroll;
      calendarScroll = undefined;
      if (pane && top !== undefined) queueMicrotask(() => { pane.scrollTop = top; });
    }
  };
  const conditions = createMemo(() => readConditions(q()));
  const committedText = () => q().getAll('text').join(' ').trim();
  const query = () => [committedText(), selectedField() ? '' : typed().prefix].filter(Boolean).join(' ').trim() || undefined;
  const rolling = () => !absolute() && rollingSpan() > 0;
  const period = createMemo<HistoryRange | undefined>(() => {
    const fixed = absolute(), { now, pinnedSince } = periodClock();
    if (fixed) return fixed;
    if (rolling()) return { since: pinnedSince ?? now - rollingSpan(), until: now };
    if (conditions().length || /[\p{L}\p{N}\p{M}]/u.test(query() ?? '')) {
      return { since: pinnedSince ?? now - 30 * historyDay, until: now };
    }
  });
  const selection = createMemo<HistorySelection | undefined>(() => {
    const match = /^(\d{1,2})-(\d{1,2})$/.exec(q().get('buckets') ?? '');
    const range = absolute();
    if (!match || !range) return;
    const first = Number(match[1]), last = Number(match[2]);
    if (first > last || last >= historyBucketCount) return;
    const bounds = historySelectionRange(range, { first, last });
    if (bounds.since < bounds.until) return { first, last };
  });
  const selectedRange = () => selection() ? historySelectionRange(absolute()!, selection()!) : undefined;
  const filtersFor = (params: URLSearchParams): Req => {
    const object = OBJECT_KEYS.some(key => key !== 'hostId' && params.get(key));
    const conditions = readConditions(params);
    const explicitProject = conditions.some(c => c.field === 'project' && !c.exclude);
    const savedProjects = parseView('/history?' + params.toString())?.project;
    const scope = savedProjects?.length ? { projectIds: savedProjects.map(id => id ?? '-') } : scopeIds();
    const r: Req = { ...(object || explicitProject ? {} : scope), timezone };
    for (const key of OBJECT_KEYS) { const v = params.get(key); if (v) r[key] = v; }
    const section = params.get('section');
    if (section === 'work' || section === 'lab' || section === 'system') r.section = section;
    const kind = HISTORY_KINDS.find(k => k.id === params.get('kind'))?.id ?? 'all';
    Object.assign(r, kindsAsked(kind, params.get('problems') === '0'));
    if (params.get('actor')) r.actor = params.get('actor')!;
    if (params.get('outcome') === 'failed') r.outcome = 'failed';
    if (conditions.length) r.conditions = conditions.map(({ field, value, exclude }) => ({ field, value, exclude }));
    return r;
  };
  const filter = createMemo<Req>(() => ({ ...filtersFor(q()), ...period(), query: query() }));
  const request = createMemo<Req>(() => ({
    ...filter(),
    // Tail arrivals are immediate while the minute snapshot counts to its fixed end.
    ...(rolling() ? { until: undefined } : {}),
    ...selectedRange(), eventTime: true, ...(folded() ? { fold: true, foldCalls: true } : {}),
  }));
  const draftFilter = createMemo<Req | null>(() => {
    const reading = calendarRead();
    if (!reading) return null;
    const { since, until, ...rest } = filter();
    return { ...rest, ...reading.range };
  });
  const committedSummary = useOp('history_summary', () => ({ filter: filter() }), { cancelUnused: true, revalidate: true });
  const draftSummary = useOp('history_summary', () => {
    const bounds = draftFilter();
    return bounds ? { filter: bounds } : null;
  }, { cancelUnused: true, revalidate: true });
  const summary = () => calendarDraft() ? draftSummary : committedSummary;
  const draftRequest = (): Req | null => {
    const bounds = draftFilter();
    return bounds ? { ...bounds, eventTime: true, ...(folded() ? { fold: true, foldCalls: true } : {}) } : null;
  };
  const prefix = createMemo(() => typed().prefix.trim() || undefined);
  const suggestions = useOp('history_suggestions', () => {
    const chosen = selectedField();
    if (!open() || chosen && localField(chosen)) return null;
    const params = new URLSearchParams(q());
    const old = editing();
    if (old) {
      removeFrom(params, old);
      // Includes in the same field are alternatives. Keep sibling values on
      // the list, but leave them out while looking for a replacement.
      for (const token of params.getAll('condition')) {
        const condition = readCondition(token);
        if (condition?.field === chosen && !condition?.exclude) params.delete('condition', token);
      }
      if (chosen === 'kind') params.delete('kind');
    }
    return { filter: { ...filtersFor(params), ...period(), ...selectedRange(), query: committedText() || undefined }, field: chosen as Condition['field'] | undefined, prefix: prefix() };
  }, { cancelUnused: true });
  const advance = () => {
    const pane = head?.closest<HTMLElement>('.work-route');
    if (document.hidden || pane?.inert || calendarDraft()) return;
    const old = period(), now = Date.now();
    const moving = !absolute() && !!old && old.until !== now;
    const pin = pane && (pane.scrollTop > 0 || pane.querySelector('[data-ui=history-list] .history-event-card'));
    setPeriodClock({ now, pinnedSince: !absolute() && pin ? old?.since : undefined });
    if (!moving) {
      committedSummary.reload();
      suggestions.reload();
    }
  };
  const timer = setInterval(advance, 60_000);
  document.addEventListener('visibilitychange', advance);
  onCleanup(() => { clearInterval(timer); document.removeEventListener('visibilitychange', advance); });

  const projects = useOp('project_list', {});
  const hosts = useOp('hosts_list', () => q().get('hostId') ? {} : null, { quiet: 30_000 });
  const people = useOp('people_list', () => selectedField() === 'actor' || q().get('actor') ? {} : null);
  const bots = useOp('bot_list', () => selectedField() === 'actor' || q().get('actor') ? scopeIds(false) : null, { quiet: 30_000 });
  const actors = createMemo(() => ([
    ['fleet', 'Fleet'], ['claude', 'Claude'], ['codex', 'Codex'], ['antigravity', 'Antigravity'],
    ...(bots.data?.bots ?? []).map(b => [b.id, b.name]),
    ...(people.data?.people ?? []).filter(p => !p.machine && p.name).map(p => [String(p.email), String(p.name)]),
  ] as [string, string][]).sort((a, b) => a[1].localeCompare(b[1])));
  const projectLabel = (value: string) => value === '-' ? 'Outside projects' :
    projects.data?.projects.find(p => p.id === value)?.name || 'Unnamed project';
  const first = useOp('history_view', () => ({ ...request(), inspect: true }), { cancelUnused: true });
  const terms = createMemo<Term[]>(() => {
    const out: Term[] = [];
    for (const [key, token] of q()) {
      let term: Omit<Term, 'key' | 'token'> | undefined;
      if (key === 'condition') {
        const c = readCondition(token);
        if (c) term = {
          label: c.field === 'section' || c.field === 'actor' ? c.label : `${fieldLabel(c.field)} · ${c.field === 'project' ? projectLabel(c.value) : c.label}`,
          editField: c.field, exclude: c.exclude,
        };
      }
      if (key === 'text' && token.trim()) term = { label: token };
      if (key === 'kind' && kind() !== 'all') term = { label: HISTORY_KINDS.find(k => k.id === kind())!.label, editField: 'kind' };
      if (key === 'problems' && token === '0') term = { label: 'Problems', editField: 'kind', exclude: true };
      if (key === 'section' && optionLabel(SECTIONS, token)) term = { label: `Section · ${optionLabel(SECTIONS, token)}`, editField: 'section' };
      if (key === 'actor' && token) term = { label: `Who · ${optionLabel(actors(), token) ?? (token.includes('@') ? 'Unnamed' : token)}`, editField: 'actor' };
      if (key === 'hostId' && token) {
        const host = hosts.data?.hosts.find(h => h.id === token);
        term = { label: host ? hostLabel(host) : 'Event host', editField: 'host' };
      }
      if (key !== 'hostId' && OBJECT_KEYS.some(objectKey => key === objectKey) && token) {
        const label = ({ taskId: 'Task', sessionId: glossary.conversation.label, experimentId: 'Experiment', botId: 'Bot' } as Record<string, string>)[key];
        term = { label: first.data?.scopeTitle || label };
      }
      if (term && !out.some(t => t.key === key && t.token === token)) out.push({ ...term, key, token });
    }
    const chosen = selectedRange();
    if (chosen && !calendarDraft()) {
      const fullClock = historyWidth(absolute()!) < 3_600_000;
      const stamp = (time: number) => fullClock ? clock(time) : clock(time).slice(0, 5);
      const rightDay = dayStart(chosen.since) !== dayStart(chosen.until) ? `${day(chosen.until)} · ` : '';
      out.push({ key: 'buckets', token: q().get('buckets')!, label: `${day(chosen.since)} · ${stamp(chosen.since)} – ${rightDay}${stamp(chosen.until)}` });
    }
    return out;
  });
  const remove = (term: Term) => {
    changeAddress(n => removeFrom(n, term));
    setEditing(undefined);
  };
  const commitText = () => {
    const value = text().trim();
    if (!value || typedField(value).field || field()) return;
    changeAddress(n => {
      n.delete('q');
      if (!n.getAll('text').includes(value)) n.append('text', value);
    });
    setText('');
    close();
  };
  const chooseField = (f?: Field) => {
    if (typed().field) { set('q', null); setText(''); }
    setField(f);
    setSessionsOpen(false);
    setOpen(true);
  };
  const showSuggestions = () => setOpen(true);
  const close = () => {
    setOpen(false);
    setField(undefined);
    setEditing(undefined);
    setSessionsOpen(false);
  };
  const toTop = () => {
    const pane = head?.closest<HTMLElement>('.work-route');
    if (pane) pane.scrollTop = 0;
  };
  const setPeriod = (value: HistoryRange | number, bins?: HistorySelection) => {
    calendarScroll = undefined;
    setPeriodClock({ now: Date.now(), pinnedSince: undefined });
    changeAddress(n => {
      for (const key of ['since', 'until', 'hours', 'buckets']) n.delete(key);
      if (typeof value === 'number') n.set('hours', String(value / 3_600_000));
      else {
        n.set('since', String(value.since));
        n.set('until', String(value.until));
        if (bins) n.set('buckets', `${bins.first}-${bins.last}`);
      }
    });
    close();
    toTop();
  };
  const setSelection = (value: HistoryRange, bins?: HistorySelection) => {
    if (!bins) {
      if (selection()) { set('buckets', null); toTop(); }
      return;
    }
    const selected = historySelectionRange(value, bins);
    if (selected.since < selected.until) setPeriod(value, bins);
  };
  const clear = (keepPeriod = false) => {
    const fixed = absolute();
    const kept = new URLSearchParams(keepPeriod ? fixed
      ? { since: String(fixed.since), until: String(fixed.until) } : { hours: hours() } : {});
    setPeriodClock({ now: Date.now(), pinnedSince: undefined });
    setTimeReset(n => n + 1);
    setText('');
    setAddress(kept);
    close();
    toTop();
  };
  const localOptions = (f: Field) => f === 'section' ? SECTIONS : actors();
  const chosenTerm = (item: EventFilter) => terms().find(t => {
    if (t.key === 'kind') return item.field === 'kind' && item.value === t.token;
    if (t.key === 'problems') return item.field === 'kind' && item.value === 'problem';
    if (t.key === 'hostId') return item.field === 'host' && item.value === t.token;
    const c = t.key === 'condition' ? readCondition(t.token) : undefined;
    return c?.field === item.field && c.value === item.value;
  });
  const select = (item: Suggestion, negative: boolean) => {
    const old = editing(), selected = chosenTerm(item);
    const isFailed = item.field === 'outcome' && item.value === 'failed';
    changeAddress(n => {
      if (old) removeFrom(n, old);
      if (selected) removeFrom(n, selected);
      n.delete('q');
      if (isFailed) {
        n.delete('outcome');
        if (!negative && !failed()) n.set('outcome', 'failed');
        if (negative && !selected?.exclude) n.append('condition', tokenFor(item, true));
      } else if (!selected || !!selected.exclude !== negative) {
        const existingKind = n.get('kind');
        const typedKind = conditions().some(c => c.field === 'kind' && !c.exclude);
        if (item.field === 'kind' && !negative && !existingKind && !typedKind) {
          n.set('kind', item.value);
        } else {
          if (item.field === 'kind' && !negative && existingKind && existingKind !== 'all') {
            n.delete('kind');
            const label = HISTORY_KINDS.find(k => k.id === existingKind)?.label ?? existingKind;
            n.append('condition', tokenFor({ field: 'kind', value: existingKind, label }, false));
          }
          n.append('condition', tokenFor(item, negative));
        }
      }
    });
    setText('');
    close();
  };
  const editTerm = (term: Term) => {
    if (!term.editField) return;
    setEditing(term);
    chooseField(term.editField);
  };
  const termPolarity = (term: Term) => {
    const c = term.key === 'condition' ? readCondition(term.token) : undefined;
    const item = c ?? (term.key === 'section' || term.key === 'actor'
      ? { field: term.key, value: term.token, label: term.label }
      : term.key === 'kind' || term.key === 'problems'
      ? { field: 'kind' as const, value: term.key === 'problems' ? 'problem' : term.token, label: term.label }
      : term.key === 'hostId' ? { field: 'host' as const, value: term.token, label: term.label } : undefined);
    if (!item) return undefined;
    return () => {
      changeAddress(n => {
        removeFrom(n, term);
        if (item.field === 'section' || item.field === 'actor') {
          if (term.exclude) n.set(item.field, item.value);
          else n.append('condition', tokenFor(item, true));
        } else if (item.field === 'outcome' && item.value === 'failed') {
          if (term.exclude) n.set('outcome', 'failed');
          else {
            n.delete('outcome');
            n.append('condition', tokenFor(item, true));
          }
        } else n.append('condition', tokenFor(item, !term.exclude));
      });
      close();
    };
  };
  const choices = createMemo<{ heading?: string; rows: SearchChoice[] }[]>(() => {
    const f = selectedField(), t = typedField(text().trim()).prefix;
    if (f && localField(f)) {
      const key = f;
      const rows = localOptions(f).filter(([, label]) => label.toLowerCase().includes(t.toLowerCase())).map(([value, label]) => ({
        key: f + ':' + value, label, pressed: q().get(key) === value,
        select: () => {
          changeAddress(n => {
            const old = editing();
            if (old?.key === 'condition') removeFrom(n, old);
            n.delete('q');
            if (n.get(key) === value) n.delete(key); else n.set(key, value);
          });
          setText('');
          setEditing(undefined);
          setField(undefined);
        },
      }));
      return [{ rows }];
    }
    const matching = t === (prefix() ?? '') ? suggestions.data?.suggestions ?? [] : [];
    const toChoice = (item: Suggestion, qualified: boolean): SearchChoice => {
      const selected = chosenTerm(item);
      const excluded = !!selected?.exclude;
      return {
        key: `${item.field}:${item.value}`, label: qualified ? `${fieldLabel(item.field)} · ${item.label}` : item.label,
        detail: item.field === 'session' && item.lastAt != null ? exact(item.lastAt) : undefined,
        count: item.count, pressed: selected && !excluded || item.field === 'outcome' && item.value === 'failed' && failed(),
        select: () => select(item, selected ? excluded : !!editing()?.exclude),
        alternate: { include: excluded, select: () => select(item, true) },
      };
    };
    if (!t && !f) return [
      { heading: 'Events', rows: matching.filter(item => item.field === 'kind').slice(0, 4).map(item => toChoice(item, false)) },
      ...GROUPS.map(([heading, fields]) => ({
        heading, rows: fields.map(value => ({ key: value, label: fieldLabel(value), next: true, select: () => chooseField(value) })),
      })),
    ].filter(group => group.rows.length);
    const sessions = matching.filter(item => item.field === 'session');
    const groupSessions = sessions.length > 1;
    const rows = matching.filter(item => !groupSessions || item.field !== 'session').map(item => toChoice(item, !!t));
    if (groupSessions) rows.push({ key: 'sessions', label: `Sessions · ${sessions.length}`, expanded: sessionsOpen(), select: () => setSessionsOpen(!sessionsOpen()) },
      ...(sessionsOpen() ? sessions.map(item => toChoice(item, !!t)) : []));
    return [{ rows }];
  });

  const card: CardActions = {
    selected: item => {
      if (item.field === 'outcome' && item.value === 'failed' && failed()) return true;
      if (item.field === 'section' && q().get('section') === item.value) return true;
      const term = chosenTerm(item);
      return !!term && !term.exclude;
    },
    toggle: item => {
      const selected = card.selected(item);
      const term = chosenTerm(item);
      changeAddress(n => {
        if (item.field === 'section' && n.get('section') === item.value) n.delete('section');
        if (item.field === 'outcome' && item.value === 'failed' && failed()) n.delete('outcome');
        if (term) removeFrom(n, term);
        if (!selected) {
          const oldKind = item.field === 'kind' && n.get('kind');
          if (oldKind && oldKind !== 'all') {
            n.delete('kind');
            n.append('condition', tokenFor({ field: 'kind', value: oldKind,
              label: HISTORY_KINDS.find(k => k.id === oldKind)?.label ?? oldKind }));
          }
          const oldSection = item.field === 'section' && n.get('section');
          if (oldSection) {
            n.delete('section');
            n.append('condition', tokenFor({ field: 'section', value: oldSection, label: optionLabel(SECTIONS, oldSection) ?? oldSection }));
          }
          n.append('condition', tokenFor(item));
        }
      });
      close();
    },
    around: (at, seq) => {
      const waiting = head?.querySelector<HTMLButtonElement>('button[data-return-key="history-time"]');
      waiting?.focus({ preventScroll: true });
      calendarScroll = undefined;
      setTimeReset(n => n + 1);
      changeAddress(params => {
        aroundEvent(params, at);
        if (waiting) setEventFocus({ at, seq, search: params.toString(), waiting });
      });
    },
  };

  const validSummary = () => {
    const read = summary();
    return access.value.state === 'open' && !read.error && !read.awaitingReply && !read.stale ? read.data : null;
  };
  const intervals = createMemo<{ generation: number; bins?: Ops['history_summary']['reply']['intervals'] }>(previous => {
    const { state, generation } = access.value;
    if (state !== 'open' || readAccessLost(summary().status)) return { generation };
    const data = validSummary();
    return { generation, bins: data ? data.intervals : previous?.generation === generation ? previous.bins : undefined };
  });
  const totals = createMemo(() => {
    const data = validSummary(), bins = calendarDraft() ? undefined : selection();
    if (!data || previewing()) return undefined;
    if (!bins) return data;
    if (data.intervals.length !== historyBucketCount) return undefined;
    return data.intervals.slice(bins.first, bins.last + 1).reduce(
      (sum, bin) => ({ events: sum.events + bin.events, errors: sum.errors + bin.errors }), { events: 0, errors: 0 });
  });
  const counting = () => totals() ? plural(totals()!.events, 'event') : summary().error ? 'Event count unavailable' : 'Counting events…';
  const chartRange = () => calendarDraft() ? calendarDraft()!.range ?? (validSummary()?.period as HistoryRange | undefined) : absolute() ?? (!rolling() && validSummary()?.period?.since != null && validSummary()?.period?.until != null
    ? { since: validSummary()!.period!.since!, until: validSummary()!.period!.until! } : period());
  return <div class="live" data-ui="history">
    <HistoryFeed request={request} label="History" rollingSpan={rolling() ? rollingSpan() : undefined} trackReturns card={card} obscured={draftRowsReady()} busy={!!calendarDraft()} leading={(rowCount, first, failed, pages) => {
      createEffect(() => {
        const target = eventFocus();
        if (!target) return;
        const search = q().toString(), settled = !calendarDraft() && (first() || failed());
        const rows = pages.rows, last = rows.at(-1);
        const more = !!first() && !pages.done && !pages.error
          && !rows.some(row => row.seq === target.seq) && (!last || last.at >= target.at);
        return { target, search, settled, more, loading: pages.loading };
      }, state => {
        if (!state) return;
        const { target, search, settled, more, loading } = state;
        if (target.search !== search) { setEventFocus(undefined); return; }
        if (!settled || more && loading) return;
        const frame = requestAnimationFrame(() => {
          const pane = head?.closest('.work-route:not([inert])');
          const focused = document.activeElement;
          if (!pane || (target.waiting ? focused !== target.waiting : focused !== pane && focused !== document.body)) {
            setEventFocus(undefined);
            return;
          }
          if (more) { pages.more(); return; }
          setEventFocus(undefined);
          const list = head?.parentElement?.querySelector('.history-feed-body:not([hidden]) [data-ui=history-list]');
          const row = list?.querySelector<HTMLElement>(`[data-live-return="history:${target.seq}"]`)
            ?? list?.querySelector<HTMLElement>('.lr-in');
          if (!row) return;
          row.focus({ focusVisible: true, preventScroll: true });
          const paneBounds = pane.getBoundingClientRect();
          const top = Math.max(paneBounds.top, head?.getBoundingClientRect().bottom ?? 0,
            head?.querySelector('.history-search')?.getBoundingClientRect().bottom ?? 0);
          const bounds = row.getBoundingClientRect();
          pane.scrollTop += bounds.top - top - Math.max(0, (paneBounds.bottom - top - bounds.height) / 2);
        });
        return () => cancelAnimationFrame(frame);
      });
      const visibleRows = () => calendarDraft() ? draftRowCount()?.() : rowCount();
      const editingActions = () => {
        const t = editing();
        return t ? { label: t.exclude ? 'Include' : 'Exclude', polarity: termPolarity(t), remove: () => remove(t) } : undefined;
      };
      return <header class="history-head" ref={el => { head = el; }}>
        <HistorySearch text={text()} onInput={value => { setText(value); setSessionsOpen(false); showSuggestions(); }}
          open={open()} onOpen={showSuggestions} onClose={close} editing={editingActions()}
          field={selectedField() && fieldLabel(selectedField()!)} onFields={() => { setEditing(undefined); chooseField(); }}
          reset={q().size > 0 || !!text() || !!calendarDraft()} onReset={() => clear()}
          onEnter={commitText} onBackspace={() => {
            const last = terms().at(-1);
            if (last) remove(last); else if (failed()) set('outcome', null);
          }}
          groups={choices()} error={suggestions.error} retry={suggestions.reload}
          conditions={terms().map(t => ({ timeRange: t.key === 'buckets', label: t.exclude ? `− ${t.label}` : t.label,
            edit: t.editField ? () => editTerm(t) : undefined, remove: () => remove(t) }))} />
        <MenuViewPresets name="history" />
        <HistoryScale range={chartRange()} intervals={intervals().bins} pending={!validSummary()} selection={calendarDraft() ? undefined : selection()} reset={timeReset()}
          onPeriod={setPeriod} onSelection={setSelection} onPreview={setPreviewing} onCalendarDraft={previewCalendar} />
        <div class="history-results">
          <span role="status">{counting()}</span>
          <Button cls={totals()?.errors ? 'history-errors' : undefined} label={totals() ? String(totals()!.errors) : '—'}
            name={totals() ? plural(totals()!.errors, 'failed event') : 'Failed events, count unavailable'}
            tip={failed() ? 'Show all results' : 'Show failed events'} icon="triangle-alert" kind="quiet"
            pressed={failed()} onClick={() => set('outcome', failed() ? null : 'failed')} />
          <Button label={glossary.fold.label} icon="layers-2" iconOnly kind="quiet" pressed={folded()} onClick={() => set('fold', folded() ? null : '1')} />
          <Show when={folded() && visibleRows() !== undefined}><span>{plural(visibleRows()!, 'loaded row')}</span></Show>
          <Button cls="history-time" label="Time" icon="clock" kind="quiet" returnKey="history-time"
            onClick={e => go('/history/time', { retainSource: true, opener: e.currentTarget as HTMLElement })} />
        </div>
      </header>;
    }} empty={() => <Empty text="No matching events" action={<>
      <Button label="Search 30 days" onClick={() => setPeriod(30 * historyDay)} />
      <Button label="Clear filters" onClick={() => clear(true)} />
    </>} />} />
    <Show when={calendarDraft()}>
      <HistoryFeed request={draftRequest} label="History preview" trackReturns card={card} obscured={!draftRowsReady()} busy={!calendarRead()}
        leading={(count, first, failed) => {
          setDraftRowCount(() => count);
          createEffect(() => !!first() || failed(), ready => { if (ready) setDraftRowsReady(true); });
          onCleanup(() => { setDraftRowCount(undefined); setDraftRowsReady(false); });
          return undefined;
        }}
        empty={() => <Empty text="No matching events" />} />
    </Show>
  </div>;
}
