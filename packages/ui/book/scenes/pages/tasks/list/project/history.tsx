// History (docs/designs/fleet-history.md, docs/design-system/pages/history.md): what happened in Fleet, newest first. One
// list for every scope: the History page reads everything, a section its own (Lab: section lab), an object its own
// (taskId, sessionId, hostId, botId, experimentId). Data: history_view; its first page rereads on activity changes and
// older pages load on scroll (OR-65). Repeats come folded from the server with ×N (OR-58); the time is rightmost (OR-64).
import { createMemo, For, Show } from 'solid-js';
import { useLocation, useSearch } from './navigation.ts';
import {
  Button, Empty, ErrorBanner, Icon, InfiniteList, LiveRow, Skeleton, WorkFacts, day, dayStart, harnesses, peerFence, type Life,
} from '../../../../../../src/index.ts';
import type { Ops } from '../../../../../../src/index.ts';
import { useView } from './port.ts';
import { NOW } from '../../../../../clock.ts';
import { pipelinePath } from './paths.ts';

type Req = Ops['history_view']['request'];
type Entry = Ops['history_view']['reply']['entries'][number];

/** An entry's outcome in the one state vocabulary (OR-55); a plain record (a change, a created task) is neutral. */
const LIFE: Record<Entry['outcome'], Life> = { ok: 'done', failed: 'failed', stopped: 'stopped', waiting: 'waiting', running: 'working', info: 'asleep' };
const TASK_WORDS: Record<string, string> = { in_progress: 'in progress', completed: 'done', cancelled: 'cancelled', waiting: 'waiting', paused: 'paused', failed: 'failed', queued: 'queued' };

/** An actor as a row shows it: a person by the name part of their email, an agent execution as "agent", never a raw UUID (OR-38). */
const UUID_ACTOR = /^(?:bot:)?[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const shortActor = (a: string) => a.startsWith('execution:') ? 'agent' : UUID_ACTOR.test(a) ? 'bot' : a.includes('@') ? a.slice(0, a.indexOf('@')) : a;

/** What a run is called when it has no title (execution kinds, as the entity card names them). */
const RUN_WORDS: Record<string, string> = { agent_run: 'agent run', pipeline_run: 'pipeline run', pipeline_step: 'pipeline step', child_agent: 'child agent', tool_run: 'tool run', host_job: '' };
const KIND_WORDS: Record<Entry['kind'], string> = { run: 'run', task: 'task', question: 'question', lab: 'experiment', settings: 'settings', access: 'access grant' };

/** The subject's words when it has no title: its kind, never its id (OR-38). */
function untitled(e: Entry): string {
  const k = e.detail?.executionKind;
  return e.kind === 'run' && typeof k === 'string' && k in RUN_WORDS ? RUN_WORDS[k] : KIND_WORDS[e.kind] ?? '';
}

/** The row's sentence: the subject's title and what happened to it. */
export function historyText(e: Entry): string {
  const what = e.title || untitled(e);
  if (e.kind === 'task' && e.verb !== 'created') return `${what} ${TASK_WORDS[e.verb] ?? e.verb}`;
  if (e.kind === 'question') return `Question ${e.verb}: ${what}`;
  if (e.kind === 'lab') return `${what} ${e.verb === 'decided' ? 'decided' : e.verb}`;
  if (e.kind === 'run' && e.verb === 'trials') {
    // An experiment's trials in one entry (history_view folds them): how many, and how they stand.
    const d = e.detail ?? {}, c = (k: string) => (typeof d[k] === 'number' ? d[k] as number : 0);
    const parts = [`${e.n} ${e.n === 1 ? 'trial' : 'trials'}`, ...(['running', 'finished', 'failed', 'stopped'] as const).filter(k => c(k) > 0).map(k => `${c(k)} ${k}`)];
    return `${e.title.replace(/ trial$/, '')}: ${parts.join(', ')}`;
  }
  if (e.kind === 'run') {
    // A host job names its host; an untitled run (written before fleet_activity named it) its harness.
    if (e.detail?.executionKind === 'host_job') {
      const on = e.hostId ? ` on ${e.hostId}` : '';
      return e.title && e.title !== 'Host job' ? `${e.title} · host job ${e.verb}${on}` : `Host job ${e.verb}${on}`;
    }
    const harness = typeof e.detail?.harness === 'string' ? e.detail.harness : null;
    return `${e.title || (harness ? `${harness} run` : 'Run')} ${e.verb}`;
  }
  return `${what} ${e.verb}`;
}

/** Where a row opens: the object it belongs to, most specific first. Inside an object's own history (a task's tab) a
 *  row opens what it adds there, the conversation, rather than the object already open. */
export function historyPath(e: Entry, inside?: 'task'): string | null {
  if (e.taskId && inside !== 'task') return `/tasks/${encodeURIComponent(e.taskId)}`;
  if (e.experimentId) return pipelinePath + '?tab=experiments';
  if (e.sessionId) return `/conversations/${encodeURIComponent(e.sessionId)}`;
  if (e.hostId) return `/hosts/${encodeURIComponent(e.hostId)}`;
  return null;
}

/** A day heading's words (board screens/history.bl): Today, Yesterday, else the date. */
const dayLabel = (t: number, now: number) => t >= dayStart(now) ? 'Today' : t >= dayStart(now, -1) ? 'Yesterday' : day(t, now);

/** The rows of a history list: state icon, sentence, actor and ×N, age rightmost; with days, a heading where the day
 *  changes; still (Live's wall) opens nothing. */
export function HistoryRows(p: { entries: readonly Entry[]; inside?: 'task'; days?: boolean; still?: boolean }) {
  const [, go] = useLocation();
  const fence = createMemo(() => peerFence(p.entries.map(e => e.verb === 'trials' ? 1 : e.n)));
  const now = NOW;
  return <For each={p.entries}>{(e, i) => {
    const to = historyPath(e, p.inside);
    const prev = i() > 0 ? p.entries[i() - 1] : null;
    const head = p.days && (!prev || dayStart(prev.at) !== dayStart(e.at));
    return <>
      <Show when={head}><li class="history-day" data-ui="history-day"><h3>{dayLabel(e.at, now)}</h3></li></Show>
      <LiveRow kind="event" at={e.at} state={LIFE[e.outcome]} text={historyText(e)} onOpen={to && !p.still ? () => go(to) : undefined}
        facts={<>
          {/* A harness shows as its mark in the work facts; a person, bot or system actor as a quiet name. */}
          <Show when={e.actor && !(e.actor in harnesses)}><span class="lr-fact muted">{shortActor(e.actor!)}</span></Show>
          <WorkFacts attempts={e.verb === 'trials' ? 1 : e.n} attemptsFence={fence()} agent={e.actor} />
        </>} />
    </>;
  }}</For>;
}

/** A scoped history that loads on scroll: the History page and an object's History tab. */
export function HistoryFeed(p: { request: () => Req; label: string; inside?: 'task' }) {
  const read = useView('history_view', p.request);
  return <Show when={!read.error} fallback={<ErrorBanner text={`History did not load: ${read.error}`} />}>
    <Show when={read.data?.entries.length} fallback={<Empty text="Nothing has happened here yet." />}>
      <ul class="live-list" aria-label={p.label} data-ui="history-list"><HistoryRows entries={read.data!.entries} inside={p.inside} days /></ul>
    </Show>
  </Show>;
}
