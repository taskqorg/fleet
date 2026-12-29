import { createMemo, createSignal, createUniqueId, For, onCleanup, Show, untrack } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { Ops } from '../api.ts';
import {
  glossary, clock, dayStart, durationSeconds, exact,
  AgeChip, Button, Icon, LiveRow, StateDot, StatusMarker, WorkFacts,
  type IconName, type Life,
} from '../../../packages/ui/src/index.ts';
import { callStatus, capital, failedReason, historyPath, historyText, historyTitle, InspectHistoryEvent, liveHistoryPath, runFailureReason, runVerb, shownTaskCode, startWait, taskWord, useEventRowAnchor } from './history.tsx';
import { useHostName } from '../host-names.ts';
import { useLocation } from '../router.ts';

type Entry = Ops['history_view']['reply']['entries'][number];
const lanes = ['Read', 'Change', 'Finished', 'Waiting', 'Failed'];

type FeedTone = 'read' | 'change' | 'run' | 'done' | 'waiting' | 'error';

const LIFE: Record<Entry['outcome'], Life> = {
  ok: 'done', failed: 'failed', stopped: 'stopped', waiting: 'waiting', running: 'working', info: 'asleep',
};

function failedText(e: Entry): string {
  const reason = failedReason(e) || e.verb.replace(/^failed ?/, '');
  return reason ? `Failed · ${reason}` : 'Failed';
}

function classifyEntry(e: Entry, hostName: (id: string) => string): { row: number; tone: FeedTone; icon: IconName; statusText?: string } {
  if (e.outcome === 'failed') {
    return { row: 5, tone: 'error', icon: 'triangle-alert', statusText: failedText(e) };
  }
  if (e.outcome === 'waiting') {
    return { row: 4, tone: 'waiting', icon: e.kind === 'run' ? 'activity' : 'message-circle-question', statusText: 'Waiting' };
  }
  if (e.kind === 'call') {
    if (e.detail?.reads === true) return { row: 1, tone: 'read', icon: 'terminal' };
    return { row: 2, tone: 'change', icon: 'terminal', statusText: e.detail?.reads === false ? `Changed · ${e.verb}` : e.verb };
  }
  if (e.kind === 'task' && (e.verb === 'completed' || e.outcome === 'ok')) {
    return { row: 3, tone: 'done', icon: 'circle-check', statusText: e.verb === 'completed' ? 'Task done' : `Task ${taskWord(e)}` };
  }
  if (e.kind === 'run' && e.outcome === 'info') {
    return { row: 2, tone: 'change', icon: 'activity', statusText: runVerb(e, hostName).replace(/^s/, 'S') };
  }
  if (e.kind === 'run') {
    return { row: 3, tone: 'run', icon: 'activity', statusText: `${glossary.run.label} ${e.verb}` };
  }
  return { row: 2, tone: 'change', icon: 'activity', statusText: e.kind === 'task' && e.verb !== 'created' ? taskWord(e) : e.verb };
}

type FeedItem = ReturnType<typeof classifyEntry> & { entry: Entry; idx: number };

function eventStatus(item: FeedItem): string | undefined {
  const e = item.entry;
  if (e.kind === 'call') return callStatus(e) || undefined;
  if (e.outcome === 'failed') return ['Failed', e.kind === 'run' ? runFailureReason(e) : failedReason(e)].filter(Boolean).join(' · ');
  if (e.verb === 'not placed') return ['Not placed', startWait(e)].filter(Boolean).join(' · ');
  if (e.kind === 'run' && e.outcome === 'info') return item.statusText;
  if (e.kind === 'task') return capital(e.verb === 'created' && e.detail?.held ? 'created, held' : taskWord(e));
  return capital(e.verb);
}

function FeedClock(p: {
  items: readonly FeedItem[];
  selected?: number;
  open: (seq: number) => void;
  describe: (item: FeedItem) => string;
  subject: (entry: Entry) => string;
}) {
  const [columns, setColumns] = createSignal(4);
  const [groupSeq, setGroupSeq] = createSignal<number>();
  const choicesId = createUniqueId();
  let groupButton: HTMLElement | undefined;
  const measure = (plot: HTMLDivElement) => {
    const resize = new ResizeObserver(([size]) => setColumns(Math.max(4, Math.floor(size.contentRect.width / 38))));
    resize.observe(plot);
    onCleanup(() => resize.disconnect());
  };
  const start = () => Math.floor(Math.min(...p.items.map(item => item.entry.at)) / 1000) * 1000;
  const end = () => Math.max(start() + 1000, Math.ceil(Math.max(...p.items.map(item => item.entry.at)) / 1000) * 1000);
  const groups = createMemo(() => {
    const count = columns(), from = start(), span = end() - from;
    const bins = new Map<number, FeedItem[]>();
    for (const item of p.items) {
      const lane = item.entry.kind === 'run' && item.entry.outcome === 'running' ? 2 : item.row;
      const column = Math.min(count - 1, Math.floor((item.entry.at - from) / span * count));
      const key = (lane - 1) * count + column;
      const bin = bins.get(key);
      if (bin) bin.push(item);
      else bins.set(key, [item]);
    }
    return [...bins].sort(([a], [b]) => a - b);
  });
  const opened = () => groups().map(([, bin]) => bin).find(bin => bin.length > 1 && bin.some(item => item.entry.seq === groupSeq()));
  const choiceLabel = (entry: Entry) => {
    const group = opened()!;
    const first = group[0].entry, last = group[group.length - 1].entry;
    const time = dayStart(first.at) === dayStart(last.at)
      ? `${clock(entry.at)}.${String(new Date(entry.at).getMilliseconds()).padStart(3, '0')}`
      : exact(entry.at, true);
    return `${time} · ${p.subject(entry)}`;
  };
  const closeGroup = () => setGroupSeq(undefined);
  const openEvent = (seq: number) => {
    closeGroup();
    p.open(seq);
  };
  return <div onKeyDown={event => {
    if (event.key === 'Escape' && opened()) {
      event.stopPropagation();
      closeGroup();
      groupButton?.focus({ preventScroll: true });
    }
  }}>
    <div class="feed-clock">
      <div class="feed-clock-labels"><For each={lanes}>{lane => <span>{lane}</span>}</For></div>
      <div class="feed-clock-plot" ref={measure} style={{ 'grid-template-columns': `repeat(${columns()}, minmax(0, 1fr))` }}>
        <For each={groups()} keyed={([key]) => key}>{group => {
          const key = () => group()[0];
          const lane = () => Math.floor(key() / columns());
          const bin = () => group()[1];
          const first = () => bin()[0];
          const multiple = () => bin().length > 1;
          const selected = () => bin().some(item => item.entry.seq === p.selected);
          const label = () => multiple()
            ? `${bin().length} events · ${lanes[lane()]} · ${exact(bin().at(-1)!.entry.at, true)} – ${exact(first().entry.at, true)}`
            : p.describe(first());
          return <div class="feed-clock-cell" data-tone={first().tone}
            style={{ 'grid-row': String(lane() + 1), 'grid-column': String(key() % columns() + 1) }}>
            <Button kind="quiet" cls={selected() ? "feed-clock-mark is-selected" : "feed-clock-mark"} label={label()} name={label()} tip={label()}
              pressed={multiple() ? undefined : selected()}
              expanded={multiple() ? opened() === bin() : undefined}
              controls={multiple() && opened() === bin() ? choicesId : undefined}
              onClick={event => {
                if (!multiple()) openEvent(first().entry.seq);
                else if (opened() === bin()) closeGroup();
                else {
                  groupButton = event.currentTarget as HTMLElement;
                  setGroupSeq(first().entry.seq);
                }
              }}>
              <Icon name={first().icon} />
              <Show when={multiple()}><span aria-hidden="true">{bin().length}</span></Show>
            </Button>
          </div>;
        }}</For>
      </div>
      <div class="feed-clock-axis"><time>{clock(start())}</time><strong>{durationSeconds((end() - start()) / 1000)}</strong><time>{clock(end())}</time></div>
    </div>
    <Show when={opened()}><div class="feed-clock-choices" id={choicesId} role="group" aria-label="Events in this group">
      <For each={opened()!} keyed={item => item.entry.seq}>{item =>
        <Button kind="quiet" icon={item().icon} label={choiceLabel(item().entry)} name={p.describe(item())} pressed={p.selected === item().entry.seq}
          onClick={() => openEvent(item().entry.seq)} />
      }</For>
    </div></Show>
  </div>;
}

export function LiveFeedSection(p: {
  heading: JSX.Element;
  entries: readonly Entry[];
  wall: boolean;
  relatedTaskId?: string;
}) {
  const [, go] = useLocation();
  const hostName = useHostName();
  const [chosenSeq, setChosenSeq] = createSignal<number | null>(null);
  const items = createMemo(() => p.entries.slice(0, 20).map((entry, idx) => ({
    entry, idx, ...classifyEntry(entry, hostName),
  })));
  let list: HTMLUListElement | undefined;
  const rowButton = (seq: number) => list?.querySelector<HTMLButtonElement>(`[data-live-return="history:${seq}"]`) ?? undefined;
  const anchor = useEventRowAnchor(() => {
    const seq = chosenSeq();
    return seq === null ? undefined : rowButton(seq);
  });
  const rows = createMemo((previous: FeedItem[] | undefined) => {
    const current = items();
    const seq = untrack(chosenSeq);
    if (p.wall || seq === null) return current;
    anchor.beforeUpdate();
    if (!previous || current.some(item => item.entry.seq === seq)) return current;
    const index = previous.findIndex(item => item.entry.seq === seq);
    if (index < 0) return current;
    // Keep a displaced card between the surrounding list positions. Moving it
    // to the end can clamp the scroll position and move the open card.
    return [...current.slice(0, index), previous[index], ...current.slice(index)];
  });
  // Closing a card immediately drops any event kept beyond the twenty recent entries.
  const visible = () => rows().filter(item => item.entry.seq === chosenSeq() || items().includes(item));
  const subjectOf = (entry: Entry) => historyTitle(entry, true) || historyText(entry, hostName);
  const describe = (item: FeedItem) => [
    exact(item.entry.at, true),
    subjectOf(item.entry),
    eventStatus(item) ?? (item.tone === 'read' ? 'Read' : undefined),
  ].filter(Boolean).join(' · ');
  const reveal = (seq: number) => {
    anchor.clear();
    setChosenSeq(seq);
    requestAnimationFrame(() => {
      if (chosenSeq() !== seq) return;
      const opener = rowButton(seq);
      if (opener?.closest('[inert]')) return;
      opener?.focus({ preventScroll: true });
      opener?.closest('li')?.querySelector('.history-event-card')?.scrollIntoView({ block: 'nearest' });
    });
  };
  const sectionId = createUniqueId();

  return <section aria-label="Just now" class="feedgd" data-timed={p.wall ? undefined : ''}>
    {p.heading}
    <div class="streampanel">
      <Show when={!p.wall} fallback={<div class="fstreamgrid">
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
              label={`${historyTitle(e()) || historyText(e(), hostName)} ${e().verb}`}
              name={[historyTitle(e()) || historyText(e(), hostName), item().tone === 'read' ? 'Read' : item().statusText].filter(Boolean).join(' · ')}
              onClick={() => setChosenSeq(chosen() ? null : e().seq)}>
              <span class="barink" aria-hidden="true" />
            </Button>
          </span>;
        }}</For>
      </div>}>
        <Show when={items().length}>
          <FeedClock items={items()} selected={chosenSeq() ?? undefined} open={reveal} describe={describe} subject={subjectOf} />
        </Show>
      </Show>
    </div>
    <ul class="live-list" ref={list}>
      <For each={visible()} keyed={item => item.entry.seq}>{item => {
        const e = () => item().entry;
        const failed = () => e().outcome === 'failed';
        const isRead = () => item().tone === 'read';
        const chosen = () => chosenSeq() === e().seq;
        const to = () => historyPath(e());
        const subject = () => subjectOf(e());
        const code = () => isRead() ? undefined : subject().match(/^T-[A-Z0-9]+-\d+(?= )/)?.[0];
        const title = () => code() ? subject().slice(code()!.length + 1) : subject();
        const id = `${sectionId}-${e().seq}`;
        const close = () => {
          const opener = rowButton(e().seq);
          const adjacent = opener?.parentElement?.previousElementSibling ?? opener?.parentElement?.nextElementSibling;
          const fallback = adjacent?.querySelector<HTMLButtonElement>('button.lr-in');
          const stillRecent = items().some(item => item.entry.seq === e().seq);
          setChosenSeq(null);
          anchor.clear();
          (stillRecent ? opener : fallback)?.focus({ preventScroll: true });
        };
        const open = () => p.wall ? undefined : () => {
          if (chosen()) close();
          else {
            anchor.clear();
            setChosenSeq(e().seq);
          }
        };
        const status = () => p.wall ? isRead() ? undefined : item().statusText : eventStatus(item());
        const around = (facet?: NonNullable<Entry['filters']>[number]) => {
          const { at, seq } = e();
          go(liveHistoryPath(at, facet), {
            retainSource: true, opener: rowButton(seq), state: { historyEvent: { at, seq } },
          });
        };
        return <LiveRow kind="event" layout="work"
          cls={['compact', 'vertical', isRead() ? 'read' : '', chosen() ? 'chosen' : ''].filter(Boolean).join(' ')}
          toneAttr={item().tone}
          related={!!p.relatedTaskId && e().taskId === p.relatedTaskId}
          state={LIFE[e().outcome]} stateLabel={status() ?? (isRead() ? 'Read' : e().verb)}
          code={code()} title={title()}
          workStatus={status()}
          returnKey={`history:${e().seq}`}
          onOpen={open()}
          expanded={p.wall ? undefined : chosen()} controls={!p.wall && chosen() ? id : undefined}
          onKeyDown={p.wall ? undefined : event => {
            if (event.key === 'Escape' && chosen()) {
              event.stopPropagation();
              close();
            }
          }}
          details={<Show when={!p.wall && chosen()}>
            <InspectHistoryEvent id={id} entry={e()} href={to()} opener={rowButton(e().seq)} live
              actions={{ selected: () => false, toggle: around, around: () => around() }} close={close} />
          </Show>}
          rail={<span class="evrail">
            <Show when={failed()} fallback={<>
              <span class="sig" aria-hidden="true"><Icon name={item().icon} /></span>
              <Show when={p.wall} fallback={<>
                <span aria-hidden="true"><StateDot state={LIFE[e().outcome]} bare /></span>
                <Show when={isRead() && !status()}><span class="sr-only">Read</span></Show>
              </>}>
                <StateDot state={LIFE[e().outcome]} label={e().verb} bare />
              </Show>
            </>}>
              <StatusMarker icon={item().icon} />
              <Show when={p.wall}><span class="sr-only">{e().verb}</span></Show>
            </Show>
          </span>}
          facts={<WorkFacts attempts={isRead() || e().verb === 'trials' ? 1 : e().n} by={e().signature} code={isRead() ? undefined : shownTaskCode(subject())} time={<AgeChip t={e().at} />} />} />;
      }}</For>
    </ul>
  </section>;
}
