// Schedule (docs/design-system/pages/schedule.md): everything set to happen at a time or repeatedly, in one list.
// schedule_view gives the rows Fleet holds; schedule_outside reads the rest from where it runs, on its own, so the page
// never waits for it.
import { createMemo, createSignal, For, Show } from 'solid-js';
import { Ago, Empty, ErrorBanner, exact, GroupHeader, LiveRow, PickMenu, Skeleton, timeOf } from '../../../packages/ui/src/index.ts';
import type { IconName, Life } from '../../../packages/ui/src/index.ts';
import type { Ops } from '../api.ts';
import { useLocation, useSearch } from '../router.ts';
import { useOp, useView } from '../store.ts';

type Row = Ops['schedule_view']['reply']['rows'][number];
const GROUPS: readonly { id: string; label: string; icon: IconName }[] = [
  { id: 'look', label: 'Needs a look', icon: 'circle-alert' }, { id: 'next', label: 'Next', icon: 'clock' },
  { id: 'repeating', label: 'Repeating', icon: 'repeat' }, { id: 'change', label: 'On change', icon: 'activity' },
  { id: 'notify', label: 'Notifications to you', icon: 'messages-square' }, { id: 'outside', label: 'Outside Fleet', icon: 'panels-top-left' },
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
  const [closed, setClosed] = createSignal<Record<string, boolean>>({});
  const all = createMemo<Row[]>(() => [...(read.data?.rows ?? []), ...(outside.data?.rows ?? [])]);
  const projects = createMemo(() => [['', 'All projects'] as const,
    ...[...new Set(all().flatMap(r => r.projectId ? [r.projectId] : []))].toSorted().map(id => [id, id] as const)]);
  const groups = createMemo(() => {
    const shown = all().filter(r => !project() || r.projectId === project());
    const look = (r: Row) => r.state === 'failed' || r.state === 'late';
    return GROUPS.map(g => ({ ...g, rows: shown.filter(r => g.id === 'look' ? look(r) : r.group === g.id && !look(r)) }));
  });
  // The facts never wrap, so they stay short: the state in words, the project, the age of the last run.
  const facts = (r: Row) => {
    const last = timeOf(r.lastAt);
    return <span class="row-facts">
      <span class="lr-fact">{WORD[r.state]}</span>
      <Show when={r.projectId}><span class="lr-fact">{r.projectId}</span></Show>
      <Show when={last != null}><Ago t={last!} /></Show>
    </span>;
  };
  // The sentence wraps: the next time and who set it first, then what happens and when. A link in the evidence (a
  // workflow's run) is not part of the sentence.
  const said = (r: Row) => {
    const next = timeOf(r.nextAt);
    return [next != null ? `Next ${exact(next)}` : '', r.setBy, r.does, r.when, r.evidence && !/^https?:/.test(r.evidence) ? r.evidence : ''].filter(Boolean).join(' · ');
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
                  <ul class="live-list">
                    <For each={g.rows}>{r =>
                      <LiveRow kind="event" layout="work" state={LIFE[r.state]} stateLabel={WORD[r.state]} title={r.name}
                        facts={facts(r)} workStatus={said(r)} />}</For>
                  </ul>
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
