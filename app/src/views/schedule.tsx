// Schedule (docs/design-system/pages/schedule.md): everything set to happen at a time or repeatedly, in one list.
// schedule_view gives the rows Fleet holds; schedule_outside reads the rest from where it runs, on its own, so the page
// never waits for it.
import { createMemo, createSignal, For, Show } from 'solid-js';
import { Button, duration, Empty, ErrorBanner, exact, GroupHeader, Icon, LiveRow, money, PickMenu, Skeleton, timeOf } from '../../../packages/ui/src/index.ts';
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

type Usage = NonNullable<Ops['trigger_overview']['reply']['rows'][number]['usage']>;
// What a trigger used in one period. The cost is what its runs would cost by a subscription's measure, not money paid.
const used = (label: string, u: Usage | undefined) => !u ? `${label}: unknown` : `${label}: ${u.runs} ${u.runs === 1 ? 'run' : 'runs'}, `
  + `${u.noAction} without action${u.unknownVerdicts ? ` (${u.unknownVerdicts} more have no recorded verdict)` : u.runs ? ` (${Math.round(100 * u.noAction / u.runs)}%)` : ''}, `
  + `subscription-equivalent cost ${u.subscriptionUsd == null ? 'unknown' : money(u.subscriptionUsd).text}, `
  + `model time ${u.modelMs == null ? 'unknown' : duration(u.modelMs / 1000).text}`;
// Every run touches the use; it is reread at most once a minute.
const USE_QUIET = { quiet: 60_000 };
const utcDay = (daysAgo: number) => new Date(Date.now() - daysAgo * 86400000).toISOString().slice(0, 10);

/** The whole schedule, or one project's as that project's Schedule tab (`project` given: no project choice). */
export function Schedule(props: { project?: string }) {
  const [, go] = useLocation();
  const search = useSearch();
  const project = createMemo(() => props.project ?? new URLSearchParams(search()).get('project') ?? '');
  const read = useView('schedule_view', () => ({}));
  const outside = useOp('schedule_outside', () => ({}));
  const [closed, setClosed] = createSignal<Record<string, boolean>>({ system: true, paused: true });
  // One trigger row is open at a time and shows its acts; `asked` is the row whose Delete waits for the second press.
  const [openRow, setOpenRow] = createSignal(''), [busy, setBusy] = createSignal(''), [asked, setAsked] = createSignal(''), [failure, setFailure] = createSignal('');
  // What the triggers used: the last 7 days with the page, on its own (it also names paused bots with requests
  // waiting); today and yesterday when a row is opened.
  const week = useView('trigger_overview', () => ({ period: '7d' }), { quiet: 300_000 }); // the costly one (about 3 s): once in 5 minutes
  const today = useView('trigger_overview', () => openRow() ? { period: utcDay(0) } : null, USE_QUIET);
  const yesterday = useView('trigger_overview', () => openRow() ? { period: utcDay(1) } : null, USE_QUIET);
  const usage = (read: typeof week, id: string) => read.data?.rows.find(t => t.id === id)?.usage;
  let root: HTMLElement | undefined;
  const act = (r: Row, name: string, call: () => Promise<unknown>) => {
    setBusy(r.id + name); setFailure('');
    // After the reread the open row can stand in another group (a paused one moves to the end): it comes into view.
    call().catch(e => setFailure(e instanceof Error ? e.message : String(e))).finally(() => {
      setBusy(''); setAsked('');
      void read.refresh().catch(() => {}).then(() => requestAnimationFrame(() => root?.querySelector('.lr-in[aria-expanded=true]')?.closest('li')?.scrollIntoView({ block: 'nearest' })));
    });
  };
  // A trigger opens in its row: what it used, where it leads, and its acts for a reader who may change it; its time
  // is changed where it is set, behind Open. Any other row opens what it is about, a late one its open Problem.
  const mine = (r: Row) => !!r.triggerId;
  const acts = (r: Row) => {
    const id = r.triggerId!, base = { id, baseRevision: r.revision! };
    const line = (label: string, from: typeof week) => <p class="muted">{from.data ? used(label, usage(from, id)) : `${label}: ${from.error ? 'could not be read' : 'reading'}`}</p>;
    return <div class="stack-pad">
      {line('Today', today)}{line('Yesterday', yesterday)}{line('Last 7 days', week)}
      <p class="muted">A run is without action when it ends well, changes nothing and sends no message to a person.</p>
      <div class="mth-actions">
      <Show when={r.open}><Button label="Open" onClick={() => go(r.open!)} /></Show>
      <Show when={r.problemCode}>{code => <Button label={`Open ${code()}`} onClick={() => go('/problems/' + encodeURIComponent(code()))} />}</Show>
      <Show when={r.canChange}>
      <Button label={r.enabled ? 'Pause' : 'Resume'} busy={busy() === r.id + 'switch'}
        onClick={() => {
          // A paused row moves to the Paused group, which opens so that the row and its Resume stay in view.
          if (r.enabled) setClosed(old => ({ ...old, paused: false }));
          act(r, 'switch', () => op('trigger_save', { ...base, settings: { enabled: !r.enabled } }));
        }} />
      <Show when={r.enabled}><Button label="Run now" busy={busy() === r.id + 'run'} onClick={() => act(r, 'run', () => op('trigger_run', { id }).then(reply => {
        if (!reply.sent) throw new Error('Nothing was sent.');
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
      </Show>
      </div>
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
    const due = (r: Row) => r.nextAt ? Date.parse(r.nextAt) : Number.MAX_SAFE_INTEGER; // Next reads by time: the soonest first
    return GROUPS.map(g => ({ ...g, rows: shown.filter(r => place(r) === g.id).sort((a, b) => g.id === 'next' ? due(a) - due(b) : 0) }));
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
    <div class="live" data-ui="schedule" ref={el => { root = el; }}>
      <Show when={props.project === undefined}><div class="fbar">
        <div class="fbar-line">
          <PickMenu label="Project" icon="folder-open" value={project()} options={projects()}
            onChange={v => go('/schedule' + (v ? '?project=' + encodeURIComponent(v) : ''), { replace: true })} />
        </div>
      </div></Show>
      <section class="panel">
        <Show when={!read.error || read.data} fallback={<ErrorBanner text="The schedule is unavailable." onRetry={read.reload} />}>
          <Show when={read.data} fallback={<Skeleton rows={5} />}>
            {/* A paused bot keeps what it is asked; the requests wait and are named here until it is resumed. */}
            <Show when={!project() && week.data?.waitingBots?.length}><ul class="live-list">
              <For each={week.data!.waitingBots}>{bot =>
                <LiveRow kind="event" layout="work" state="waiting" stateLabel="Paused" title={`${bot.botName} is paused`}
                  workStatus={`${bot.requests.length} ${bot.requests.length === 1 ? 'request waits' : 'requests wait'}`}
                  facts={<span class="row-facts"><Icon name={openRow() === 'bot:' + bot.botCode ? 'chevron-down' : 'chevron-right'} /></span>}
                  expanded={openRow() === 'bot:' + bot.botCode} onOpen={() => setOpenRow(openRow() === 'bot:' + bot.botCode ? '' : 'bot:' + bot.botCode)}
                  details={openRow() === 'bot:' + bot.botCode ? <div class="stack-pad">
                    {/* A request can be a long message: each is its own paragraph. */}
                    <For each={bot.requests}>{request => <p class="muted">{request}</p>}</For>
                    <div class="mth-actions"><Button label="Open" onClick={() => go('/library/bots/' + encodeURIComponent(bot.botCode))} /></div>
                  </div> : undefined} />}</For>
            </ul></Show>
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
            <Show when={props.project === undefined && (read.data?.passes ?? 0) > 0}>
              <Empty text={`Fleet's ${read.data!.passes} internal passes are not listed.`} />
            </Show>
          </Show>
        </Show>
      </section>
    </div>
  );
}
