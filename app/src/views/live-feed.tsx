import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { Ops } from '../api.ts';
import {
  AgeChip, Button, Icon, LiveRow, StateDot, StatusMarker, WorkFacts, harnesses,
  type IconName, type Life,
} from '../../../packages/ui/src/index.ts';
import { historyPath, historyText } from './history.tsx';
import { useHostName } from '../host-names.ts';

type Entry = Ops['history_view']['reply']['entries'][number];
type FeedTone = 'read' | 'change' | 'run' | 'done' | 'waiting' | 'error';

const LIFE: Record<Entry['outcome'], Life> = {
  ok: 'done', failed: 'failed', stopped: 'stopped', waiting: 'waiting', running: 'working', info: 'asleep',
};
const UUID_ACTOR = /^(?:bot:)?[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const shortActor = (a: string) => a.startsWith('execution:') ? 'agent' : UUID_ACTOR.test(a) ? 'bot' : a.includes('@') ? a.slice(0, a.indexOf('@')) : a;

const WRITE_TOKENS = new Set([
  'create', 'update', 'delete', 'remove', 'add', 'save', 'send', 'ask', 'reply', 'start', 'stop', 'kill',
  'cancel', 'close', 'merge', 'publish', 'mark', 'rerun', 'cleanup', 'record', 'attach', 'command',
  'withdraw', 'rename', 'fork', 'resume', 'transition', 'done', 'report', 'request', 'write', 'edit',
  'set', 'put', 'post', 'patch', 'approve', 'reject', 'dismiss', 'resolve', 'reopen', 'hold', 'release',
  'snooze', 'pause', 'assign',
]);
const READ_SUFFIXES = new Set([
  'get', 'list', 'status', 'search', 'history', 'schema', 'query', 'read', 'logs', 'state', 'timers',
  'count', 'view', 'check', 'capabilities', 'projects', 'issues', 'events', 'comments', 'apps',
  'stacktrace', 'presets', 'handoffs', 'context', 'indices', 'series', 'expand', 'time', 'diagnose',
  'catalogue', 'questions', 'grants', 'summary', 'detail', 'details', 'info', 'health', 'metrics',
  'stats', 'diff',
]);

function isReadOnlyTool(tool: string): boolean {
  const name = tool.split(' · ')[0].trim().toLowerCase();
  const tokens = name.split(/[^a-z0-9]+/).filter(Boolean);
  if (!tokens.length) return true;
  if (tokens.some(t => WRITE_TOKENS.has(t))) return false;
  return READ_SUFFIXES.has(tokens[tokens.length - 1]);
}

/** A failure's stored code in a few words. A code outside these tables adds nothing to "Failed". */
const FAILED_WORDS: Record<string, string> = {
  nothing_delivered: 'nothing delivered', 'query-refused': 'query refused', 'bad-query': 'query refused',
};
const SQL_WORDS: Record<string, string> = {
  '42703': 'unknown column', '42P01': 'unknown table', '42883': 'unknown function', '42501': 'no permission',
  '42601': 'syntax error', '22P02': 'invalid value',
};
function failedText(e: Entry): string {
  const words = FAILED_WORDS[String(e.detail?.errorCode ?? e.detail?.problem)];
  if (!words) return e.verb && e.verb !== 'failed' ? `Failed · ${e.verb}` : 'Failed';
  const sql = SQL_WORDS[String(e.detail?.sqlState)];
  return `Failed · ${words}${sql ? `: ${sql}` : ''}`;
}

function classifyEntry(e: Entry): { row: number; tone: FeedTone; icon: IconName; readOp?: string; statusText?: string } {
  if (e.outcome === 'failed') {
    return { row: 5, tone: 'error', icon: 'triangle-alert', statusText: failedText(e) };
  }
  if (e.outcome === 'waiting') {
    return { row: 4, tone: 'waiting', icon: 'message-circle-question', statusText: 'Waiting' };
  }
  const outsidePrefix = 'Outside agent · ';
  const isToolRun = e.kind === 'run' && (e.detail?.executionKind === 'tool_run' || e.title.startsWith(outsidePrefix));
  if (isToolRun) {
    const toolLabel = e.title.startsWith(outsidePrefix) ? e.title.slice(outsidePrefix.length) : e.title;
    const rawTool = typeof e.detail?.tool === 'string' && e.detail.tool ? e.detail.tool : toolLabel;
    if (isReadOnlyTool(rawTool)) {
      return { row: 1, tone: 'read', icon: 'terminal', readOp: toolLabel };
    }
    return { row: 2, tone: 'change', icon: 'terminal', statusText: e.verb ? `Changed · ${e.verb}` : 'Changed' };
  }
  if (e.kind === 'task' && (e.verb === 'completed' || e.outcome === 'ok')) {
    return { row: 3, tone: 'done', icon: 'circle-check', statusText: e.verb === 'completed' ? 'Task done' : `Task ${e.verb}` };
  }
  if (e.kind === 'run') {
    return { row: 3, tone: 'run', icon: 'activity', statusText: e.verb === 'finished' ? 'Run finished' : `Run ${e.verb}` };
  }
  return { row: 2, tone: 'change', icon: 'activity', statusText: e.verb };
}

export function LiveFeedSection(p: {
  heading: JSX.Element;
  entries: readonly Entry[];
  wall: boolean;
  relatedTaskId?: string;
  onOpen: (href: string, opener?: HTMLButtonElement) => void;
}) {
  const hostName = useHostName();
  const [chosenSeq, setChosenSeq] = createSignal<number | null>(null);
  const items = createMemo(() => p.entries.slice(0, 20).map((entry, idx) => ({
    entry,
    idx,
    ...classifyEntry(entry),
  })));

  return <section aria-label="Just now" class="feedgd">
    {p.heading}
    <div class="streampanel">
      <div class="fstreamgrid">
        <span class="name">Read</span>
        <span class="name">Change</span>
        <span class="name">Finished</span>
        <span class="name">Waiting</span>
        <span class="name">Failed</span>
        <For each={items()} keyed={item => item.entry.seq}>{item => {
          const e = () => item().entry;
          const chosen = () => chosenSeq() === e().seq;
          const col = () => Math.max(2, 21 - item().idx);
          return <span class="fstreamcell" style={{ 'grid-row': String(item().row), 'grid-column': String(col()) }} data-tone={item().tone}>
            <Button kind="quiet" cls={['fstreammark', chosen() ? 'chosen' : ''].filter(Boolean).join(' ')}
              label={`${e().title || historyText(e(), hostName)} ${e().verb}`}
              name={[e().title || historyText(e(), hostName), item().tone === 'read' ? 'Read' : item().statusText].filter(Boolean).join(' · ')}
              onClick={() => setChosenSeq(chosen() ? null : e().seq)}>
              <span class="barink" aria-hidden="true" />
            </Button>
          </span>;
        }}</For>
      </div>
    </div>
    <ul class="live-list">
      <For each={items()} keyed={item => item.entry.seq}>{item => {
        const e = () => item().entry;
        const failed = () => e().outcome === 'failed';
        const isRead = () => item().tone === 'read';
        const chosen = () => chosenSeq() === e().seq;
        const to = () => historyPath(e());
        const actor = () => e().actor && !(e().actor! in harnesses) ? shortActor(e().actor!) : undefined;
        const subject = () => isRead() ? (item().readOp || e().title) : (e().title || historyText(e(), hostName));
        const code = () => isRead() ? undefined : subject().match(/^T-[A-Z0-9]+-\d+(?= )/)?.[0];
        const title = () => code() ? subject().slice(code()!.length + 1) : subject();
        const open = () => {
          if (p.wall) return undefined;
          const href = to();
          if (href) return (opener: HTMLButtonElement) => p.onOpen(href, opener);
          return () => setChosenSeq(chosen() ? null : e().seq);
        };
        return <LiveRow kind="event" layout="work"
          cls={['compact', 'vertical', isRead() ? 'read' : '', chosen() ? 'chosen' : ''].filter(Boolean).join(' ')}
          toneAttr={item().tone}
          related={!!p.relatedTaskId && e().taskId === p.relatedTaskId}
          state={LIFE[e().outcome]} stateLabel={e().verb}
          code={code()} title={title()}
          workStatus={isRead() ? undefined : item().statusText}
          returnKey={`history:${e().seq}`}
          onOpen={open()}
          rail={<span class="evrail">
            <Show when={failed()} fallback={<>
              <span class="sig" aria-hidden="true"><Icon name={item().icon} /></span>
              <StateDot state={LIFE[e().outcome]} label={e().verb} bare />
            </>}>
              <StatusMarker icon={item().icon} />
              <span class="sr-only">{e().verb}</span>
            </Show>
          </span>}
          facts={<span class="row-facts" data-ui="row-facts">
            <Show when={isRead() && actor()}><span class="who">{actor()}</span></Show>
            <Show when={!isRead()}>
              <WorkFacts attempts={e().verb === 'trials' ? 1 : e().n} agent={e().actor} time={<AgeChip t={e().at} />} />
            </Show>
            <Show when={isRead()}><AgeChip t={e().at} /></Show>
          </span>} />;
      }}</For>
    </ul>
  </section>;
}
