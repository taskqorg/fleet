import { For, Match, Show, Switch, createMemo, createSignal, untrack } from 'solid-js';
import {
  Ago, Button, Choice, ConfigurationFacts, ConfigurationSource, DetailSection, Empty, ErrorBanner, KvRow, PolicyObservation, Skeleton, StateBadge, TextField, duration, zonedTime,
} from '../../../packages/ui/src/index.ts';
import { OpError, useAlive, writeOnce, type Ops } from '../api.ts';
import { useOp } from '../store.ts';
import { reapplyConfigurationEdits, useConfigurationDraft } from '../configuration-draft.ts';
import { useLocation } from '../router.ts';
import { projectFacetPath } from './project-overview.tsx';
import { onClear } from '../offline.ts';

// A bot's automations are its triggers (docs/designs/fleet-triggers.md): trigger_list {botId}, trigger_save.
type Automation = Ops['trigger_list']['reply']['triggers'][number];
type TriggerPatch = NonNullable<Ops['trigger_save']['request']['settings']>;
/** The form's view of a trigger: manual, a daily schedule, or Needs you (a change check each pass). */
type Settings = { name: string; instructions: string; kind: 'manual' | 'schedule' | 'needs_you'; scheduleTime: string; scheduleZone: string; event: 'none' | 'all' | 'question' | 'execution'; enabled: boolean };

function settingsOf(t: Automation): Settings {
  const s = t.settings, kinds = s.ifChanged.toSorted().join(',');
  const kind = s.when === 'daily' ? 'schedule' : s.when === 'manual' ? 'manual' : 'needs_you';
  return {
    name: s.name, instructions: s.text, kind, scheduleTime: s.dailyTime ?? '', scheduleZone: s.dailyZone ?? '', enabled: s.enabled,
    event: kind !== 'needs_you' ? 'none' : kinds === 'question' ? 'question' : kinds === 'execution' ? 'execution' : 'all',
  };
}

/** A trigger whose schedule the simple editor can represent: daily, manual, or a check each pass (every passMs, the server's pass, or less) on
 *  questions or execution problems (others are changed through the API, trigger_save). */
const canEditSchedule = (t: Automation, passMs: number) => t.settings.when !== 'at' && (t.settings.when !== 'every' || ((t.settings.everyMs ?? 0) <= passMs &&
  t.settings.ifChanged.length > 0 && t.settings.ifChanged.every(k => k === 'question' || k === 'execution')));

/** The trigger settings of the form; Needs you checks every pass (passMs, from trigger_list). */
function triggerOf(s: Settings, passMs: number): TriggerPatch {
  const base = { name: s.name, text: s.instructions, enabled: s.enabled };
  if (s.kind === 'schedule') return { ...base, when: 'daily', dailyTime: s.scheduleTime, dailyZone: s.scheduleZone, ifChanged: [] };
  if (s.kind === 'manual') return { ...base, when: 'manual', ifChanged: [] };
  return { ...base, when: 'every', everyMs: passMs, ifChanged: s.event === 'all' ? ['question', 'execution'] : [s.event] };
}

/** Keep settings the editor does not present, including daily change filters, on an in-place edit. */
function triggerPatch(s: Settings, base: Settings, passMs: number): TriggerPatch {
  const next = triggerOf(s, passMs);
  if (s.kind !== base.kind) return next;
  return {
    ...(s.name !== base.name ? { name: next.name } : {}),
    ...(s.instructions !== base.instructions ? { text: next.text } : {}),
    ...(s.enabled !== base.enabled ? { enabled: next.enabled } : {}),
    ...(s.scheduleTime !== base.scheduleTime ? { dailyTime: next.dailyTime } : {}),
    ...(s.scheduleZone !== base.scheduleZone ? { dailyZone: next.dailyZone } : {}),
    ...(s.event !== base.event ? { ifChanged: next.ifChanged } : {}),
  };
}

const [lastReadback, setLastReadback] = createSignal<{ botId: string; id: string; revision: number }>();
onClear.add(() => setLastReadback(undefined));
const automationReadback = (botId: string) => lastReadback()?.botId === botId ? lastReadback() : undefined;

const sameSettings = (a: Settings, b: Settings) => JSON.stringify(a) === JSON.stringify(b);
const triggerFields = ({ kind, scheduleTime, scheduleZone, event }: Settings) => ({ kind, scheduleTime, scheduleZone, event });

const triggerOptions = [
  { id: 'manual', label: 'Manual' },
  { id: 'schedule', label: 'Daily schedule' },
  { id: 'needs_you', label: 'Needs you' },
];
const eventOptions = [
  { id: 'all', label: 'Questions and problems' },
  { id: 'question', label: 'Questions' },
  { id: 'execution', label: 'Execution problems' },
];

export function BotAutomations(props: {
  bot: Ops['bot_get']['reply']['bot'];
  projectName: string;
  edit: string | null;
  source: string | null;
  onEdit: (id: string | null, opener?: HTMLElement) => void;
  onSource: (id: string | null, opener?: HTMLElement) => void;
  onHistory: (id: string, opener: HTMLElement) => void;
  onRun: () => void;
}) {
  const read = useOp('trigger_list', () => ({ botId: props.bot.id }), { every: 30_000 });
  const signal = useAlive();
  const [busy, setBusy] = createSignal<string | null>(null);
  const [error, setError] = createSignal('');
  const [note, setNote] = createSignal('');
  const selected = createMemo(() => read.data?.triggers.find(a => a.id === props.edit));
  const [, go] = useLocation();
  const presets = useOp('session_presets', () => props.source ? { projectId: props.bot.projectId } : null);
  const profile = () => presets.data?.presets.find(preset => preset.profileId === props.bot.settings.profileId)?.name;
  const profilePath = () => '/library/agents/' + encodeURIComponent(props.bot.settings.profileId);
  const projectSetup = () => projectFacetPath(props.bot.projectId, 'setup');
  const source = createMemo(() => read.data?.triggers.find(a => a.id === props.source));
  const current = () => read.state === 'current' && !read.stale && !read.error;
  // The opener must survive source readback while its Setup pane is active.
  const sourceRows = [
    { label: 'Source', value: <>{source()?.settings.name ?? 'Automation unavailable'}</> },
    { label: 'Scope', value: <>{props.bot.settings.name + ' within ' + props.projectName}</> },
    { label: 'Revision', value: <>{String(source()?.revision ?? 'Unknown')}{current() ? '' : ' · Last observed'}</> },
    { label: 'Inherited profile', value: <Show when={props.bot.settings.profileId} fallback="No profile selected">
      <a href={profilePath()} onClick={event => {
        if (event.button || event.altKey || event.metaKey || event.ctrlKey || event.shiftKey) return;
        event.preventDefault();
        go(profilePath(), { retainSource: true, opener: event.currentTarget });
      }}>{profile() ?? 'Saved Fleet profile'}</a>
    </Show> },
    { label: 'Tools and access', value: <Button label="Project Setup" icon="folder-open" returnKey="automation-project"
      onClick={e => go(projectSetup(), { retainSource: true, opener: e.currentTarget as HTMLElement })} /> },
  ];

  const act = async (automation: Automation, action: 'enable' | 'pause' | 'run') => {
    if (busy() || !current() || !read.data?.canManage) return;
    setBusy(automation.id);
    setError('');
    setNote('');
    try {
      const pending = () => setNote('Confirming automation action…');
      if (action === 'run') {
        const result = await writeOnce('bot_run', {
          botId: props.bot.id, automationId: automation.id, requestId: crypto.randomUUID(),
        }, pending, { signal });
        setNote(!result.admitted ? 'Already run.' : result.run ? 'Run queued.' : 'Message queued for the next turn.');
        props.onRun();
      } else {
        await writeOnce('trigger_save', {
          id: automation.id, baseRevision: automation.revision, settings: { enabled: action === 'enable' },
        }, pending, { signal });
        setNote(action === 'enable' ? 'Automation enabled.' : 'Automation paused.');
      }
      read.reload();
    } catch (err) {
      if (!signal.aborted) {
        setError(err instanceof Error ? err.message : String(err));
        setNote('');
        read.reload();
      }
    } finally {
      if (!signal.aborted) setBusy(null);
    }
  };

  return (
    <div class="stack">
      <Show when={read.error}>{err => <ErrorBanner text={err()} onRetry={read.reload} />}</Show>
      <Show when={error()}>{err => <ErrorBanner text={err()} />}</Show>
      <Show when={note()}>{msg => <p role="status" class="muted">{msg()}</p>}</Show>
      <Show when={!read.data && !read.error}><Skeleton rows={4} /></Show>
      <Show when={read.data}>
        <Switch>
          <Match when={props.source}>
            <ConfigurationSource onClose={() => props.onSource(null)} rows={sourceRows} />
          </Match>
          <Match when={props.edit}>
            <Show when={props.edit} keyed>{edit => (
              <Show when={edit === 'new' || selected()} fallback={
                <div class="stack">
                  <Empty text="Automation unavailable." />
                  <Button label="Automations" icon="arrow-left" iconOnly onClick={() => props.onEdit(null)} />
                </div>
              }>
                <AutomationEditor bot={props.bot} projectName={props.projectName} passMs={read.data!.passMs}
                  item={edit === 'new' ? undefined : selected()} canManage={!!read.data?.canManage && current()} readBack={read.refresh}
                  onClose={() => props.onEdit(null)}
                  onSaved={item => {
                    // Both retained frames read the same automation list and revision.
                    setLastReadback({ botId: props.bot.id, id: item.id, revision: item.revision });
                    read.reload();
                    props.onEdit(null);
                  }} />
              </Show>
            )}</Show>
          </Match>
          <Match when={true}>
            <Show when={!current()}>
              <p class="muted" role="status">Showing the last observed automations. Current schedules and outcomes are unknown.</p>
            </Show>
            <Show when={!props.edit && !read.data?.canManage}><p class="muted" role="status">Read-only automations</p></Show>
            <Show when={read.data?.canManage}>
              <div class="row">
                <Button label="New automation" icon="plus" kind="primary" disabledReason={current() ? undefined : 'Automation observation is stale'} returnKey="new-automation" onClick={e => props.onEdit('new', e.currentTarget as HTMLElement)} />
              </div>
            </Show>
            <Show when={read.data?.triggers.length}
              fallback={<Empty text={current() ? 'No automations yet.' : 'Current automation list unavailable.'} />}>
              <For each={read.data?.triggers} keyed={automation => automation.id}>{item => {
                const runs = useOp('bot_runs', () => ({ botId: props.bot.id, automationId: item().id, limit: 50 }));
                const set = createMemo(() => settingsOf(item()));
                const nextAt = () => item().nextAt;
                const everyMs = () => item().settings.everyMs ?? 0;
                return <DetailSection title={set().name} action={
                  <Show when={read.data?.canManage}>
                    <Button label="Run now" name={'Run ' + set().name + ' now'} icon="play" busy={busy() === item().id}
                      disabledReason={!current() ? 'Automation observation is stale' : busy() ? 'An automation action is pending' : undefined}
                      onClick={() => void act(item(), 'run').then(() => runs.reload())} />
                  </Show>
                }>
                  <Show when={current() && automationReadback(props.bot.id)?.id === item().id && automationReadback(props.bot.id)?.revision === item().revision}>
                    <p role="status" class="t-success">Confirmed readback. Saved value and revision match.</p>
                  </Show>
                  <ConfigurationFacts rows={[
                    ...(set().kind === 'schedule' ? [
                      { label: 'Daily time', value: `${set().scheduleTime} · ${set().scheduleZone}` },
                      ...(nextAt() ? [{
                        label: 'Calculated next wake',
                        value: <Show when={current()} fallback="Current next wake unknown">
                          <Show when={nextAt()}>{at => <time datetime={at()}>{zonedTime(Date.parse(at()), set().scheduleZone)}</time>}</Show>
                        </Show>,
                      }] : []),
                    ] : []),
                    { label: 'Scope', value: props.bot.settings.name + ' within ' + props.projectName },
                    { label: current() ? 'Revision' : 'Last observed revision', value: String(item().revision) },
                    { label: 'Trigger', value: item().settings.when === 'at' ? 'Once'
                      : item().settings.when === 'every' && everyMs() ? `Every ${duration(everyMs() / 1000).text}`
                      : triggerOptions.find(t => t.id === set().kind)?.label },
                    ...(item().settings.ifChanged.length ? [{
                      label: 'Events', value: item().settings.ifChanged.join(', '),
                    }] : []),
                    { label: 'Status', value: !current() ? 'Current status unknown' : !set().enabled ? 'Paused' : props.bot.paused ? 'Bot paused' : 'Enabled' },
                    { label: 'Recorded runs', value: runs.data && runs.state === 'current' && !runs.stale && !runs.error
                      ? runs.data.runs.length + (runs.data.hasMore ? '+' : '') : 'Unknown' },
                  ]} />
                  <KvRow icon="clock" label="Last outcome" value={
                    <Show when={current()} fallback={<span class="muted">Current outcome unknown · observation is stale</span>}>
                    <Show when={item().lastRun} keyed fallback={<span class="muted">No outcome observed</span>}>{run => {
                      const state = run.state;
                      return (
                        <span class="row" style={{ 'flex-wrap': 'wrap', gap: 'var(--space-2)' }}>
                          {run.observation === 'unconfirmed' || state === 'unknown'
                            ? <span class="badge t-attention">Unknown outcome</span>
                            : <StateBadge family="botRun" state={state} reason={run.reason} />}
                          <Ago t={Date.parse(run.at)} />
                        </span>
                      );
                    }}</Show>
                    </Show>
                  } />
                  <div class="row" style={{ 'flex-wrap': 'wrap', gap: 'var(--space-2)' }}>
                    <Button label="Automation definition" icon="file-text" returnKey={'automation-source-' + item().id}
                      onClick={e => props.onSource(item().id, e.currentTarget as HTMLElement)} />
                    <Button label="Run history" icon="history" kind="quiet" returnKey={'automation-history-' + item().id}
                      onClick={e => props.onHistory(item().id, e.currentTarget as HTMLElement)} />
                    <Show when={read.data?.canManage}>
                      <Button label={item().settings.enabled ? 'Pause automation' : 'Enable automation'}
                        tip={item().settings.enabled ? 'Pause future automatic wakes' : 'Enable future automatic wakes'}
                        busy={busy() === item().id} disabledReason={!current() ? 'Automation observation is stale' : busy() ? 'An automation action is pending' : undefined}
                        onClick={() => void act(item(), item().settings.enabled ? 'pause' : 'enable')} />
                      <Button label={'Edit ' + set().name} icon="pencil" iconOnly disabledReason={current() ? undefined : 'Automation observation is stale'} returnKey={'automation-edit-' + item().id}
                        onClick={e => props.onEdit(item().id, e.currentTarget as HTMLElement)} />
                    </Show>
                  </div>
                  <PolicyObservation onRefresh={current() ? undefined : read.reload}>
                    <Show when={current()} fallback={<p class="muted">Scheduler observation is stale.</p>}>
                      <Show when={set().kind === 'schedule' && set().enabled && !props.bot.paused} fallback={
                        <p class="muted">{!set().enabled || props.bot.paused ? 'Wakes are paused.' : 'No daily schedule for this trigger.'}</p>
                      }>
                        <Show when={item().observedScheduleDay} fallback={<p class="muted">Saved · schedule application unconfirmed.</p>}>
                          {day => <KvRow label="Last scheduled day processed" value={<time datetime={day()}>{day()}</time>} />}
                        </Show>
                      </Show>
                    </Show>
                  </PolicyObservation>
                </DetailSection>;
              }}</For>
            </Show>
          </Match>
        </Switch>
      </Show>
    </div>
  );
}

function AutomationEditor(props: {
  passMs: number;
  bot: Ops['bot_get']['reply']['bot'];
  projectName: string;
  item?: Automation;
  onClose: () => void;
  onSaved: (item: Automation) => void;
  canManage: boolean;
  readBack: () => Promise<Ops['trigger_list']['reply']>;
}) {
  const initial = untrack(() => props.item);
  const initialSettings: Settings = initial ? settingsOf(initial) : {
    name: '', instructions: '', kind: 'manual', scheduleTime: '', scheduleZone: '', event: 'none', enabled: true,
  };
  const draft = useConfigurationDraft('automation:' + props.bot.id + ':' + (initial?.id ?? 'new'),
    { settings: initialSettings, id: initial?.id ?? crypto.randomUUID() }, initial?.revision ?? 0);
  const settings = () => draft.draft().value.settings;
  const editableSchedule = () => !props.item || canEditSchedule(props.item, props.passMs);
  const [conflict, setConflict] = createSignal<Automation>();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const [nameError, setNameError] = createSignal('');
  const [timeError, setTimeError] = createSignal('');
  const [zoneError, setZoneError] = createSignal('');
  const [note, setNote] = createSignal('');
  const signal = useAlive();
  const patch = (values: Partial<Settings>) => draft.write({ ...draft.draft().value, settings: { ...settings(), ...values } });
  const rebasePlan = (current: Automation) => {
    const { acknowledged, base, value } = draft.draft();
    const submitted = (acknowledged ?? base).settings;
    const saved = settingsOf(current);
    const local = value.settings;
    const before = JSON.stringify(triggerFields(submitted));
    const chooseTrigger = local.kind !== saved.kind && JSON.stringify(triggerFields(saved)) !== before
      && JSON.stringify(triggerFields(local)) !== before;
    const merged = reapplyConfigurationEdits(submitted, local, saved);
    return { saved, local, merged, chooseTrigger };
  };
  const rebase = (current: Automation, useDraftTrigger?: boolean) => {
    const plan = rebasePlan(current);
    const saved = { id: current.id, settings: plan.saved };
    const settings = plan.chooseTrigger
      ? { ...plan.merged, ...triggerFields(useDraftTrigger ? plan.local : plan.saved) } : plan.merged;
    draft.rebase(saved, current.revision, { id: current.id, settings });
    setConflict(undefined);
    setError('');
  };
  const showConflict = async () => {
    try {
      const { triggers } = await props.readBack();
      if (!signal.aborted) {
        const current = triggers.find(item => item.id === draft.draft().value.id);
        if (current) setConflict(current);
        else setError('The current automation is unavailable. Your draft is still here.');
      }
    } catch {
      if (!signal.aborted) setError('Revision changed. The current value is unavailable. Your draft is still here.');
    }
  };
  const changeKind = (kind: Settings['kind']) => {
    setTimeError('');
    setZoneError('');
    patch({ kind, scheduleTime: '', scheduleZone: kind === 'schedule' ? 'Etc/UTC' : '', event: kind === 'needs_you' ? 'all' : 'none' });
  };

  const save = async () => {
    if (busy() || !props.canManage || conflict()) return;
    const submitted = draft.draft();
    if (submitted.acknowledged !== undefined) {
      setBusy(true); setError(''); setNote('');
      try { await showConflict(); }
      finally { if (!signal.aborted) setBusy(false); }
      return;
    }
    const { id, settings: s } = submitted.value;
    // A new automation retains its identity across reload and an uncertain write.
    draft.write(submitted.value);
    const name = s.name.trim();
    const scheduleTime = s.scheduleTime.trim();
    const scheduleZone = s.scheduleZone.trim();
    setError('');
    setNameError(name ? '' : 'Enter an automation name.');
    setTimeError(s.kind === 'schedule' && !/^([01]\d|2[0-3]):[0-5]\d$/.test(scheduleTime) ? 'Enter a time in HH:MM.' : '');
    setZoneError(s.kind === 'schedule' && !scheduleZone ? 'Enter an IANA time zone.' : '');
    if (nameError() || editableSchedule() && (timeError() || zoneError())) return;

    setBusy(true);
    try {
      const input = { ...s, name, scheduleTime, scheduleZone };
      const changes = !editableSchedule() ? { name: input.name, text: input.instructions }
        : submitted.revision === 0 ? triggerOf(input, props.passMs)
          : triggerPatch(input, submitted.base.settings, props.passMs);
      const { trigger } = await writeOnce('trigger_save', {
        id, baseRevision: submitted.revision, botId: props.bot.id,
        settings: changes,
      }, () => setNote('Confirming save…'), { signal });
      draft.acknowledge(submitted.value);
      setNote('Checking the saved revision…');
      const { triggers } = await props.readBack();
      const observed = triggers.find(item => item.id === id);
      if (signal.aborted) return;
      if (observed?.revision === trigger.revision && sameSettings(settingsOf(observed), settingsOf(trigger))) {
        if (!sameSettings(settings(), s)) {
          const saved = { id, settings: settingsOf(observed) };
          draft.rebase(saved, observed.revision, { id, settings: reapplyConfigurationEdits(s, settings(), saved.settings) });
          setNote('Your newer edits are still here.');
        } else {
          draft.clear();
          props.onSaved(observed);
        }
      } else {
        setConflict(observed);
        setError('Saved revision could not be confirmed. Your draft is still here.');
        setNote('');
      }
    } catch (err) {
      if (!signal.aborted) {
        setError(err instanceof OpError && err.status === 409 ? 'Revision changed. Your draft is still here.'
          : err instanceof OpError && err.status === 403 ? 'Access denied. Your draft is still here.'
            : err instanceof Error ? err.message : String(err));
        setNote('');
        if (err instanceof OpError && err.status === 409) await showConflict();
      }
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  };

  return (
    <DetailSection title={initial ? `Edit ${initial.settings.name}` : 'New automation'}>
      <Show when={!props.canManage}><p role="status" class="muted">Editing authority is unavailable. Your draft stays here.</p></Show>
      <Show when={error()}>{err => <ErrorBanner text={err()} />}</Show>
      <Show when={conflict()} keyed>{current =>
        <DetailSection title="Current saved automation">
          <ConfigurationFacts rows={[
            { label: 'Name', value: current.settings.name },
            { label: 'Instructions', value: current.settings.text },
            { label: 'Trigger', value: triggerOptions.find(option => option.id === settingsOf(current).kind)?.label },
            { label: 'Events', value: current.settings.ifChanged.length
              ? current.settings.ifChanged.map(kind => kind.charAt(0).toUpperCase() + kind.slice(1).replace(/[-_]/g, ' ')).join(', ')
              : 'No event filter' },
            { label: 'Status', value: current.settings.enabled ? 'Enabled' : 'Paused' },
            { label: 'Daily time', value: [current.settings.dailyTime, current.settings.dailyZone].filter(Boolean).join(' · ') || 'No daily schedule' },
            { label: 'Revision', value: String(current.revision) },
          ]} />
          <Show when={rebasePlan(current).chooseTrigger} fallback={<Button label="Keep draft and use this revision" onClick={() => rebase(current)} />}>
            <p>The saved trigger type and your draft schedule differ. Choose the trigger settings to keep before saving.</p>
            <div class="row">
              <Button label="Keep saved trigger settings" onClick={() => rebase(current, false)} />
              <Button label="Use draft trigger settings" onClick={() => rebase(current, true)} />
            </div>
          </Show>
        </DetailSection>
      }</Show>
      <KvRow icon="folder-open" label="Project" value={props.projectName} />
      <KvRow icon="bot" label="Profile and tools" value="Inherited from the bot" />
      <TextField label="Name" value={settings().name} error={nameError()}
        onChange={name => { patch({ name }); setNameError(''); }} />
      <TextField label="Instructions" multiline value={settings().instructions} onChange={instructions => patch({ instructions })} />
      <Show when={editableSchedule()}>
        <Choice label="Trigger type" value={settings().kind} options={triggerOptions}
          onChange={kind => changeKind(kind as Settings['kind'])} />
        <Show when={settings().kind === 'schedule'}>
          <TextField label="Daily wake time" value={settings().scheduleTime} error={timeError()} help="Local time in HH:MM."
            onChange={scheduleTime => { patch({ scheduleTime }); setTimeError(''); }} />
          <TextField label="Time zone" value={settings().scheduleZone} error={zoneError()} help="Use an IANA time zone, such as Europe/Paris."
            onChange={scheduleZone => { patch({ scheduleZone }); setZoneError(''); }} />
          <p class="muted">After downtime, Fleet catches up today’s eligible wake. A clock change can skip the chosen time.</p>
        </Show>
        <Show when={settings().kind === 'needs_you'}>
          <Choice label="Event filter" value={settings().event} options={eventOptions}
            onChange={event => patch({ event: event as Settings['event'] })} />
        </Show>
      </Show>
      <div class="row" style={{ gap: 'var(--space-2)' }}>
        <Button label={draft.draft().acknowledged !== undefined ? 'Review saved automation' : initial ? 'Save changes' : 'Create automation'}
          kind="primary" busy={busy()} disabledReason={!props.canManage ? 'Editing authority unavailable' : conflict() ? 'Review the current saved revision' : undefined}
          onClick={() => void save()} />
        <Button label="Cancel" disabledReason={busy() ? 'Save pending' : undefined} onClick={props.onClose} />
      </div>
      <Show when={note()}>{msg => <p role="status" class="muted">{msg()}</p>}</Show>
    </DetailSection>
  );
}
