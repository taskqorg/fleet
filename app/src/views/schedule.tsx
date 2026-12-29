// Schedule (docs/design-system/pages/schedule.md): everything set to happen at a time or repeatedly, in one list.
// schedule_view gives the rows Fleet holds; schedule_outside reads the rest from where it runs, on its own, so the page
// never waits for it.
import { createMemo, createSignal, For, Show } from 'solid-js';
import { Empty, ErrorBanner, exact, GroupHeader, LiveRow, PickMenu, Skeleton, timeOf } from '../../../packages/ui/src/index.ts';
import type { IconName, Life } from '../../../packages/ui/src/index.ts';
import type { Ops } from '../api.ts';
import { useLocation, useSearch } from '../router.ts';
import { useOp, useView } from '../store.ts';

type Row = Ops['schedule_view']['reply']['rows'][number];
const GROUPS: readonly { id: string; label: string; icon: IconName }[] = [
  { id: 'look', label: 'Needs a look', icon: 'circle-alert' }, { id: 'next', label: 'Next', icon: 'clock' },
  { id: 'repeating', label: 'Repeating', icon: 'repeat' }, { id: 'change', label: 'On change', icon: 'activity' },
  { id: 'notify', label: 'Notifications to you', icon: 'messages-square' }, { id: 'outside', label: 'Outside Fleet', icon: 'panels-top-left' },
  // Closed until asked for: the operating system's own timers, and entries that are switched off.
  { id: 'system', label: 'Timers of the operating system', icon: 'panels-top-left' }, { id: 'paused', label: 'Paused', icon: 'repeat' },
];
// The dot's tone comes from the one state vocabulary (OR-55); the word beside it is the schedule's own.
const LIFE: Record<Row['state'], Life> = { ok: 'done', late: 'waiting', failed: 'failed', paused: 'stopped', unknown: 'asleep' };
const WORD: Record<Row['state'], string> = { ok: 'On time', late: 'Late', failed: 'Failed', paused: 'Paused', unknown: 'Unknown' };

export function Schedule() {
  const [, go] = useLocation();
  const search = useSearch();
  const project = createMemo(() => new URLSearchParams(search()).get('project') ?? '');
  const read = useView('schedule_view', () => ({}));
  const outside = useOp('schedule_outside', () => ({}));
  const [closed, setClosed] = createSignal<Record<string, boolean>>({ system: true, paused: true });
  const all = createMemo<Row[]>(() => [...(read.data?.rows ?? []), ...(outside.data?.rows ?? [])]);
  const projects = createMemo(() => [['', 'All projects'] as const,
    ...[...new Set(all().flatMap(r => r.projectId ? [r.projectId] : []))].toSorted().map(id => [id, id] as const)]);
  const groups = createMemo(() => {
    const shown = all().filter(r => !project() || r.projectId === project());
    const look = (r: Row) => r.state === 'failed' || r.state === 'late';
    // One place per row: what needs a look first, then the two closed groups, then the row's own group.
    const place = (r: Row) => look(r) ? 'look' : r.system ? 'system' : r.state === 'paused' ? 'paused' : r.group;
    return GROUPS.map(g => ({ ...g, rows: shown.filter(r => place(r) === g.id) }));
  });
  // The facts never wrap, so they stay short: the state in words and the project.
  const facts = (r: Row) => <span class="row-facts">
    <span class="lr-fact">{WORD[r.state]}</span>
    <Show when={r.projectId}><span class="lr-fact">{r.projectId}</span></Show>
  </span>;
  // The age of the last run in words; older than two days, its date.
  const lastRun = (t: number) => {
    const min = Math.max(0, Math.round((Date.now() - t) / 60000)), words = (n: number, unit: string) => `${n} ${unit}${n === 1 ? '' : 's'} ago`;
    return 'Last run ' + (min < 60 ? words(min, 'minute') : min < 2880 ? words(Math.round(min / 60), 'hour') : exact(t));
  };
  // The sentence wraps: the last run, the next time and who set it first, then what happens and when. A link in the
  // evidence (a workflow's run) is not part of the sentence.
  const said = (r: Row) => {
    const next = timeOf(r.nextAt), last = timeOf(r.lastAt);
    return [last != null ? lastRun(last) : '', next != null ? `Next ${exact(next)}` : '', r.setBy, r.does, r.when,
      r.evidence && !/^https?:/.test(r.evidence) ? r.evidence : ''].filter(Boolean).join(' · ');
  };
  return (
    <div class="live" data-ui="schedule">
      <div class="fbar">
        <div class="fbar-line">
          <PickMenu label="Project" icon="folder-open" value={project()} options={projects()}
            onChange={v => go('/schedule' + (v ? '?project=' + encodeURIComponent(v) : ''), { replace: true })} />
        </div>
      </div>
      <section class="panel">
        <Show when={!read.error || read.data} fallback={<ErrorBanner text="The schedule is unavailable." onRetry={read.reload} />}>
          <Show when={read.data} fallback={<Skeleton rows={5} />}>
            <For each={groups()}>{g =>
              <Show when={g.rows.length > 0 || g.id === 'outside'}>
                {/* The header fills its parent's height (controls.css), so each group has its own box, as on Problems. */}
                <div class="stack">
                <GroupHeader icon={g.icon} label={g.label} count={g.rows.length} open={!closed()[g.id]} tone={g.id === 'look' ? 'danger' : undefined}
                  onToggle={() => setClosed(old => ({ ...old, [g.id]: !old[g.id] }))} />
                <Show when={!closed()[g.id]}>
                  <Show when={g.rows.length > 0}><ul class="live-list">
                    <For each={g.rows}>{r =>
                      <LiveRow kind="event" layout="work" state={LIFE[r.state]} stateLabel={WORD[r.state]} title={r.name}
                        facts={facts(r)} workStatus={said(r)} onOpen={r.open ? () => go(r.open!) : undefined} />}</For>
                  </ul></Show>
                  <Show when={g.id === 'outside'}>
                    <Show when={outside.error}><ErrorBanner text="The entries outside Fleet could not be read." onRetry={outside.reload} /></Show>
                    <Show when={!outside.data && !outside.error}><Skeleton rows={2} /></Show>
                    <Show when={outside.data?.note}>{note => <Empty text={note()} />}</Show>
                  </Show>
                </Show>
                </div>
              </Show>}</For>
            <Show when={(read.data?.passes ?? 0) > 0}>
              <Empty text={`Fleet's ${read.data!.passes} internal passes are not listed.`} />
            </Show>
          </Show>
        </Show>
      </section>
    </div>
  );
}
