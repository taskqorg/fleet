// Schedule (docs/design-system/pages/schedule.md): everything set to happen at a time or repeatedly, in one list.
// schedule_view gives the rows Fleet holds; schedule_outside reads the rest from where it runs, on its own, so the page
// never waits for it.
import { createMemo, createSignal, For, Show } from 'solid-js';
import { Button, Empty, ErrorBanner, exact, GroupHeader, Icon, LiveRow, PickMenu, Skeleton, timeOf } from '../../../packages/ui/src/index.ts';
import type { IconName, Life } from '../../../packages/ui/src/index.ts';
import { op, type Ops } from '../api.ts';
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
  // One trigger row is open at a time and shows its acts; `asked` is the row whose Delete waits for the second press.
  const [openRow, setOpenRow] = createSignal(''), [busy, setBusy] = createSignal(''), [asked, setAsked] = createSignal(''), [failure, setFailure] = createSignal('');
  const act = (r: Row, name: string, call: () => Promise<unknown>) => {
    setBusy(r.id + name); setFailure('');
    call().catch(e => setFailure(e instanceof Error ? e.message : String(e))).finally(() => { setBusy(''); setAsked(''); read.reload(); });
  };
  // A trigger the reader may change opens its acts; its time is changed where it is set, behind Open. A late entry
  // with an open Problem opens the Problem; any other row what it is about.
  const mine = (r: Row) => !!r.triggerId && r.canChange;
  const acts = (r: Row) => {
    const id = r.triggerId!, base = { id, baseRevision: r.revision! };
    return <div class="mth-actions stack-pad">
      <Show when={r.open}><Button label="Open" onClick={() => go(r.open!)} /></Show>
      <Show when={r.problemCode}>{code => <Button label={`Open ${code()}`} onClick={() => go('/problems/' + encodeURIComponent(code()))} />}</Show>
      <Button label={r.enabled ? 'Pause' : 'Resume'} busy={busy() === r.id + 'switch'}
        onClick={() => {
          // A paused row moves to the Paused group, which opens so that the row and its Resume stay in view.
          if (r.enabled) setClosed(old => ({ ...old, paused: false }));
          act(r, 'switch', () => op('trigger_save', { ...base, settings: { enabled: !r.enabled } }));
        }} />
      <Show when={r.enabled}><Button label="Run now" busy={busy() === r.id + 'run'} onClick={() => act(r, 'run', () => op('trigger_run', { id }).then(reply => {
        if (!reply.sent) throw new Error('Nothing was sent: the target did not take the run.');
      }))} /></Show>
      <Show when={asked() === r.id} fallback={<Button label="Delete" kind="danger" onClick={() => {
        // The confirmation ends by itself after 6 s (controls/button.md), unless the delete already runs.
        setAsked(r.id);
        setTimeout(() => { if (asked() === r.id && !busy()) setAsked(''); }, 6000);
      }} />}>
        {/* Keep stands where Delete stood, so a double click never deletes. */}
        <Button label="Keep" onClick={() => setAsked('')} />
        <Button label="Delete for good" kind="danger" busy={busy() === r.id + 'delete'} onClick={() => act(r, 'delete', () => op('trigger_delete', base))} />
      </Show>
      <Show when={failure()}><ErrorBanner text={failure()} /></Show>
    </div>;
  };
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
    <Show when={mine(r)}><Icon name={openRow() === r.id ? 'chevron-down' : 'chevron-right'} /></Show>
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
                        facts={facts(r)} workStatus={said(r)}
                        expanded={mine(r) ? openRow() === r.id : undefined} details={mine(r) && openRow() === r.id ? acts(r) : undefined}
                        onOpen={mine(r) ? () => { setOpenRow(openRow() === r.id ? '' : r.id); setAsked(''); setFailure(''); }
                          : r.problemCode ? () => go('/problems/' + encodeURIComponent(r.problemCode!)) : r.open ? () => go(r.open!) : undefined} />}</For>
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
