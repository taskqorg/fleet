import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Button, Choice, ErrorBanner, PickMenu, RowCheck, TextField, utcExact, wallTime } from '../../../packages/ui/src/index.ts';
import { writeOnce, type Ops } from '../api.ts';
import { useOp } from '../store.ts';
import type { ScheduleRow } from './schedule.tsx';

type Timing = NonNullable<ScheduleRow['timing']>;
type Unit = 'ms' | 'sec' | 'min' | 'h';
type Target = { id: string; label: string; kind: 'bot' | 'conversation' };
type Value = { name: string; target?: Target; when: Timing['when']; interval: string; unit: Unit; local: string; zone: string;
  occurrence: 'first' | 'second'; kinds: string[]; message?: string; enabled: boolean };
export type ScheduleDraft = { id: string; scope: string; rowId?: string; triggerId?: string; revision: number; base: Value; value: Value; ask?: string; reference?: string };
const scale: Record<Unit, number> = { ms: 1, sec: 1000, min: 60000, h: 3600000 };
const kinds = ['task', 'question', 'execution', 'problem', 'host', 'limits'];
const timingChoices = [
  { id: 'every', label: 'Every' }, { id: 'daily', label: 'Daily' }, { id: 'at', label: 'Once' }, { id: 'manual', label: 'Manual' },
];
const units = [['min', 'Minutes'], ['sec', 'Seconds'], ['h', 'Hours'], ['ms', 'Milliseconds']] as const;
const cap = (s: string) => s[0].toUpperCase() + s.slice(1);
const interval = (x: Value) => Number(x.interval) * scale[x.unit];
const wholeInterval = (x: Value) => /^\d+$/.test(x.interval.trim()) && Number.isSafeInteger(interval(x)) && interval(x) > 0;

export function initialSchedule(scope: string, row?: ScheduleRow): ScheduleDraft {
  const t = row?.timing, n = t?.everyMs || 120000;
  const unit = (['h', 'min', 'sec', 'ms'] as const).find(u => n % scale[u] === 0)!;
  const base: Value = {
    name: row?.name ?? '', when: t?.when ?? 'daily', interval: String(n / scale[unit]), unit,
    local: t?.at ? t.at.slice(0, 19) : t?.dailyTime ?? '09:00', zone: t?.dailyZone ?? 'UTC', occurrence: 'first',
    kinds: t?.ifChanged ?? [], enabled: row?.enabled ?? true,
  };
  return { id: crypto.randomUUID(), scope, rowId: row?.id, triggerId: row?.triggerId, revision: row?.revision ?? 0, base, value: base };
}

export function scheduleTiming(x: Value) {
  if (x.when === 'every') return 'Every ' + x.interval + ' ' + x.unit;
  if (x.when === 'manual') return 'On demand';
  return (x.when === 'daily' ? 'Daily ' : '') + x.local.replace('T', ' ') + ' ' + x.zone;
}

// A local time can map to zero, one or two instants. Find offsets on both sides
// of a clock change and keep only the instants that round-trip to the typed time.
function localInstants(local: string, zone: string): number[] {
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2})?$/.test(local)) return [];
  const stamp = Date.parse(local + 'Z');
  if (!Number.isFinite(stamp)) return [];
  const canonical = local.length === 16 ? local + ':00' : local;
  if (new Date(stamp).toISOString().slice(0, 19) !== canonical) return [];
  const wall = (time: number) => wallTime(time, zone);
  const offsets = [-86400000, 0, 86400000].map(delta => {
    const sample = stamp + delta;
    return Date.parse(wall(sample) + 'Z') - sample;
  });
  return [...new Set(offsets)].map(offset => stamp - offset).filter(value => wall(value) === canonical).sort((a, b) => a - b);
}

function EditorField(p: { label: string; children: JSX.Element }) {
  return <div class="schedule-field"><span>{p.label}</span><div>{p.children}</div></div>;
}

export function ScheduleEditor(p: { draft: ScheduleDraft; current: () => ScheduleRow | undefined; canCreate: boolean;
  cancel: () => void; save: (draft: ScheduleDraft) => void; applied: (id: string, title: string) => Promise<void> }) {
  const d = p.draft, edit = !!d.rowId;
  const [value, setValue] = createSignal(d.value);
  const [ask, setAsk] = createSignal(d.ask ?? '');
  const [agent, setAgent] = createSignal(!!d.ask);
  const [search, setSearch] = createSignal('');
  const [confirm, setConfirm] = createSignal<'discard' | 'apply'>();
  const [busy, setBusy] = createSignal(false);
  const [feedback, setFeedback] = createSignal('');
  let lastField: HTMLElement | undefined, keep!: HTMLDivElement, applyArea!: HTMLDivElement;
  const canEdit = () => edit ? !!p.current()?.canChange : p.canCreate;
  const event = () => p.current()?.source === 'YouTrack';
  const operation = () => !!p.current()?.readOnlyTarget;
  const bots = useOp('bot_list', () => edit ? null : { projectId: d.scope || undefined });
  const conversations = useOp('sessions_list', () => edit ? null : {
    filter: { search: search().trim() || undefined, projectId: d.scope ? [d.scope] : undefined, state: ['idle', 'active', 'waiting'] },
    group: 'none',
  });
  const selectedSession = useOp('session_view', () => !edit && value().target?.kind === 'conversation'
    ? { sessionId: value().target!.id } : null);
  const targets = createMemo(() => {
    const q = search().toLowerCase().trim();
    const found: Target[] = [
      ...(bots.data?.bots ?? []).filter(b => b.id === value().target?.id || !q || b.name.toLowerCase().includes(q)).map(b => ({ id: b.id, label: b.name, kind: 'bot' as const })),
      ...(conversations.data?.sessions ?? []).filter(s => !s.archivedAt)
        .map(s => ({ id: s.id, label: [s.code, s.title].filter(Boolean).join(' · '), kind: 'conversation' as const })),
    ];
    const chosen = value().target;
    const head = selectedSession.data?.head;
    if (chosen?.kind === 'conversation' && head?.id === chosen.id && !head.archivedAt &&
      (!d.scope || head.projectId === d.scope) && !found.some(t => t.kind === chosen.kind && t.id === chosen.id)) {
      found.unshift({ id: head.id, label: [head.code, head.title].filter(Boolean).join(' · '), kind: 'conversation' });
    }
    return found;
  });
  const update = (patch: Partial<Value>) => { setValue(v => ({ ...v, ...patch })); setFeedback(''); };
  const timingChanged = () => {
    const x = value(), b = d.base;
    return x.when !== b.when || (x.when === 'every' && interval(x) !== interval(b))
      || ((x.when === 'daily' || x.when === 'at') && (x.local !== b.local || x.zone !== b.zone || x.occurrence !== b.occurrence));
  };
  const zone = () => value().zone.trim();
  const validZone = createMemo(() => {
    try { wallTime(0, zone()); return true; } catch { return false; }
  });
  const instants = createMemo(() => value().when === 'at' && validZone() ? localInstants(value().local, zone()) : []);
  const at = () => instants()[value().occurrence === 'second' && instants().length > 1 ? 1 : 0];
  const difference = () => {
    const x = value(), b = d.base;
    return [
      ['Name', b.name, x.name], ['Timing', scheduleTiming(b), scheduleTiming(x)],
      ['On change', b.kinds.join(', '), x.kinds.join(', ')],
      ['Message', 'Current message', x.message === undefined ? 'Current message' : 'Replacement'],
      ['State', b.enabled ? 'Enabled' : 'Paused', x.enabled ? 'Enabled' : 'Paused'],
    ].filter(([, before, after]) => before !== after);
  };
  const selectedTarget = () => targets().find(t => t.id === value().target?.id && t.kind === value().target?.kind);
  const invalid = () => {
    const x = value();
    if (!canEdit()) return 'This target is read only.';
    if (!edit && !selectedTarget()) return 'Choose a visible target.';
    if (!x.name.trim()) return 'Enter a name.';
    if (x.when === 'every' && !wholeInterval(x)) return 'Enter a positive whole interval.';
    if ((x.when === 'daily' || x.when === 'at') && !validZone()) return 'Enter an IANA time zone.';
    if (x.when === 'daily' && !/^(?:[01]\d|2[0-3]):[0-5]\d$/.test(x.local)) return 'Enter a time in HH:MM.';
    if (x.when === 'at' && (!edit || timingChanged()) && (!at() || at() <= Date.now())) return 'Choose a future local time that exists in this zone.';
    if (!operation() && !event() && (!edit || x.message !== undefined) && !x.message?.trim()) return 'Enter a message.';
    if (edit && !difference().length && !timingChanged()) return 'Change a setting first.';
    return '';
  };
  const request = (): Ops['trigger_save']['request'] => {
    const x = value();
    const settings: NonNullable<Ops['trigger_save']['request']['settings']> = {};
    if (!edit || x.name !== d.base.name) settings.name = x.name.trim();
    if (!edit || x.enabled !== d.base.enabled) settings.enabled = x.enabled;
    if (!edit || x.message !== undefined) settings.text = x.message;
    if (!event() && !operation() && (!edit || x.when === 'manual' || x.kinds.join() !== d.base.kinds.join())) {
      settings.ifChanged = x.when === 'manual' ? [] : x.kinds;
    }
    if (!edit || timingChanged()) {
      settings.when = x.when;
      if (x.when === 'every') settings.everyMs = interval(x);
      if (x.when === 'daily') { settings.dailyTime = x.local; settings.dailyZone = zone(); }
      if (x.when === 'at') settings.at = new Date(at()).toISOString();
    }
    return {
      id: d.triggerId ?? d.id, baseRevision: d.revision, settings,
      botId: !edit && x.target?.kind === 'bot' ? x.target.id : undefined,
      sessionId: !edit && x.target?.kind === 'conversation' ? x.target.id : undefined,
    };
  };
  const conflict = () => edit && p.current()?.revision !== d.revision;
  const applyDisabled = () => invalid() || (conflict() ? 'Revision changed' : undefined);
  const apply = async () => {
    if (confirm() !== 'apply' || busy() || applyDisabled()) return;
    const submitted = request(), title = value().name.trim();
    setConfirm(undefined); setBusy(true); setFeedback('Applying rule…');
    try {
      await writeOnce('trigger_save', submitted, () => setFeedback('Confirming the save…'));
      await p.applied(d.id, title);
    } catch (e) { setFeedback(e instanceof Error ? e.message : 'Save could not be confirmed.'); }
    finally { setBusy(false); }
  };
  const cancel = () => {
    if (busy()) return;
    if (JSON.stringify(value()) === JSON.stringify(d.value) && ask() === (d.ask ?? '')) p.cancel();
    else { setConfirm('discard'); requestAnimationFrame(() => keep?.querySelector('button')?.focus()); }
  };
  const keepEditing = () => {
    const applying = confirm() === 'apply';
    setConfirm(undefined);
    requestAnimationFrame(() => (applying ? applyArea?.querySelector('button') : lastField)?.focus({ preventScroll: true }));
  };
  const originalRate = () => 86400000 / interval(d.base);
  const rate = () => 86400000 / interval(value());
  const count = (value: number) => value.toLocaleString('en', { maximumFractionDigits: 2 });
  const effect = () => value().when === 'every' && value().enabled && wholeInterval(value());
  const compareRate = () => edit && d.base.when === 'every' && d.base.enabled && d.base.kinds.length && value().kinds.length && interval(d.base) !== interval(value());
  const proposal = () => {
    const m = /^(?:(?:check|проверяй) )?(?:every|каждые) (\d+) (min(?:ute)?s?|мин(?:ут[уы]?)?|sec(?:ond)?s?|сек(?:унд[уы]?)?|hours?|h|час(?:а|ов)?)\.?$/iu.exec(ask().trim());
    if (!m) return;
    const unit = /^(h|ч)/iu.test(m[2]) ? 'h' : /^(s|с)/iu.test(m[2]) ? 'sec' : 'min';
    return { interval: m[1], unit } as const;
  };
  const copy = async () => {
    const brief = ['Fleet Schedule · ' + (value().name || 'New rule'), d.triggerId && 'Rule ' + d.triggerId + ' · revision ' + d.revision,
      d.scope, d.reference && 'Reference run · ' + d.reference, p.current()?.target || selectedTarget()?.label, scheduleTiming(value()), ask().trim(),
      ...difference().map(([field, before, after]) => field + ' · ' + before + ' → ' + after),
      value().message, 'Verify the target, access and current revision before acting.'].filter(Boolean).join('\n');
    try { await navigator.clipboard.writeText(brief); setFeedback('Request copied'); }
    catch { setFeedback('Clipboard unavailable'); }
  };
  return <section class="schedule-editor" onFocusIn={e => {
    if ((e.target as HTMLElement).matches('input, textarea, .seg, [role=combobox]')) lastField = e.target as HTMLElement;
  }} onKeyDown={e => {
    if (e.key !== 'Escape' || e.defaultPrevented || (e.target as HTMLElement).matches('select, [role=combobox][aria-expanded=true], input[type=datetime-local]')) return;
    e.stopPropagation(); if (confirm()) keepEditing(); else cancel();
  }}>
    <header class="schedule-bar"><div class="schedule-actions">
      <Button label="Return to Schedule" icon="arrow-left" iconOnly kind="quiet" onClick={cancel} />
      <h2>{edit ? d.base.name : 'New rule'}</h2><span class="muted">Draft</span>
    </div><Button label="Ask agent" icon="messages-square" pressed={agent()} kind="quiet" disabledReason={busy() ? 'Applying rule…' : undefined} onClick={() => setAgent(!agent())} /></header>
    <div class="schedule-editor-grid">
      <div class="schedule-fields" inert={busy() || confirm() === 'apply'}>
        <Show when={agent()}>
          <TextField label="Request to agent" value={ask()} onChange={setAsk} multiline />
          <div class="schedule-actions">
            <Show when={proposal() && !event()}><Button label="Preview interval" kind="quiet" onClick={() => update({ when: 'every', ...proposal() })} /></Show>
            <Button label="Copy request" icon="copy" kind="quiet" onClick={() => void copy()} />
          </div>
        </Show>
        <TextField label="Name" value={value().name} onChange={name => update({ name })} />
        <EditorField label="Target"><Show when={!edit} fallback={<strong>{p.current()?.target ?? 'Unavailable'}</strong>}>
          <TextField label="Find a bot or conversation" value={search()} onChange={setSearch} />
          <PickMenu label="Target" icon="messages-square" value={selectedTarget() ? selectedTarget()!.kind + ':' + selectedTarget()!.id : ''}
            options={[[ '', 'Choose a target' ], ...targets().map(t => [t.kind + ':' + t.id, t.label] as const)]}
            onChange={key => update({ target: targets().find(t => t.kind + ':' + t.id === key) })} />
          <Show when={bots.error || conversations.error}><p>Some targets could not be read.</p></Show>
        </Show></EditorField>
        <EditorField label="When"><Show when={!event()} fallback={<span>Verified YouTrack activity</span>}>
          <Choice label="When" options={timingChoices} wrapLabels value={value().when}
            onChange={when => update({ when: when as Value['when'], ...(when === 'daily' && !/^\d\d:\d\d$/.test(value().local) ? { local: '09:00' } : {}) })} />
          <Show when={value().when === 'every'}>
            <div class="schedule-actions schedule-interval-field"><TextField label="Interval" type="number" value={value().interval} onChange={interval => update({ interval })} />
              <PickMenu label="Interval unit" icon="clock" value={value().unit} options={units} onChange={unit => update({ unit: unit as Unit })} /></div>
          </Show>
          <Show when={value().when === 'daily' || value().when === 'at'}>
            <div class="schedule-actions">
              <TextField label={value().when === 'at' ? 'Date and time' : 'Time (HH:MM)'} type={value().when === 'at' ? 'datetime-local' : 'text'}
                value={value().local} onChange={local => update({ local, occurrence: 'first' })} />
              <TextField label="Time zone" value={value().zone} help="Use an IANA time zone, such as Europe/Paris."
                onChange={zone => update({ zone, occurrence: 'first' })} />
            </div>
            <Show when={instants().length > 1}><Choice label="Clock change" wrapLabels value={value().occurrence}
              options={instants().map((t, i) => ({ id: i ? 'second' : 'first', label: utcExact(t) }))}
              onChange={v => update({ occurrence: v as Value['occurrence'] })} /></Show>
          </Show>
        </Show></EditorField>
        <Show when={!event()}>
          <Show when={value().when !== 'manual' && !operation()}>
            <EditorField label="On change"><fieldset class="schedule-conditions">
              <legend class="sr-only">On change</legend>
              <For each={[...new Set([...kinds.filter(k => k !== 'problem' || edit || value().target?.kind === 'bot'), ...d.base.kinds])]}>{k =>
                <label><RowCheck checked={value().kinds.includes(k)} label={cap(k)}
                  onToggle={() => update({ kinds: value().kinds.includes(k) ? value().kinds.filter(v => v !== k) : [...value().kinds, k] })} />{cap(k)}</label>
              }</For>
            </fieldset></EditorField>
          </Show>
          <Show when={!operation()}><EditorField label="Message">
            <Show when={!edit || value().message !== undefined} fallback={<div class="schedule-actions">
              <span>Keep current message</span><Button label="Replace" kind="quiet" onClick={() => update({ message: '' })} />
            </div>}>
              <TextField label="Message" multiline value={value().message ?? ''} onChange={message => update({ message })} />
              <Show when={edit}><Button label="Keep current message" kind="quiet" onClick={() => update({ message: undefined })} /></Show>
            </Show>
          </EditorField></Show>
        </Show>
        <EditorField label="State"><Choice label="State" value={value().enabled ? 'enabled' : 'paused'} options={[{ id: 'enabled', label: 'Enabled' }, { id: 'paused', label: 'Paused' }]}
          onChange={v => update({ enabled: v === 'enabled' })} /></EditorField>
      </div>
      <aside class="schedule-effect">
        <Show when={edit}><div class="schedule-changes"><p class="muted">Revision {d.revision}</p>
          <div class="schedule-delta-columns muted" aria-hidden="true"><span>Setting</span><span>Live</span><span>Draft</span></div>
          <dl><For each={difference()}>{([name, before, after]) => <div class="schedule-delta-columns">
            <dt>{name}</dt><dd>{before || '—'}</dd><dd><strong>{after || '—'}</strong></dd>
          </div>}</For></dl></div>
        </Show>
        <div aria-live="polite">
          <Show when={effect()} fallback={<p>{!value().enabled ? 'Paused' : value().when === 'manual' ? 'Only on request'
            : value().when === 'at' ? at() ? utcExact(at()) : 'Choose a local time' : scheduleTiming(value())}</p>}>
            <Show when={compareRate()} fallback={<p>{count(rate())} {value().kinds.length ? 'checks / day' : 'scheduled wakes / day'}</p>}>
              <div class="schedule-interval-effect">
                <p class="schedule-bar">Checks / day <strong>{count((rate() / originalRate() - 1) * 100)}%</strong></p>
                <For each={[{ label: 'Live', count: originalRate() }, { label: 'Draft', count: rate() }]}>{row =>
                  <div><span>{row.label}</span><span aria-hidden="true"><i style={{ width: 100 * row.count / Math.max(rate(), originalRate()) + '%' }} /></span>
                    <strong>{count(row.count)}</strong></div>
                }</For>
              </div>
            </Show>
            <Show when={value().kinds.length}><small>Wake only on changes to {value().kinds.join(', ')}.</small></Show>
          </Show>
        </div>
        <Show when={conflict()}><ErrorBanner text="The rule changed after this draft was opened. Your draft is preserved." /></Show>
        <Show when={feedback()}><p role="status">{feedback()}</p></Show>
        <footer class="schedule-bar">
          <Show when={confirm() === 'discard'} fallback={<>
            <small role="status">{invalid() || 'Local draft'}</small>
            <div class="schedule-actions" inert={confirm() === 'apply'}>
              <Button label="Cancel" kind="quiet" onClick={cancel} />
              <Button label="Save draft" kind="primary" disabledReason={busy() ? 'Applying rule…' : invalid()} onClick={() => p.save({ ...d, value: value(), ask: ask() })} />
            </div>
          </>}>
            <span>Discard unsaved changes?</span>
            <div class="schedule-actions" ref={keep}>
              <Button label="Keep editing" kind="quiet" onClick={keepEditing} />
              <Button label="Discard changes" kind="danger" onClick={p.cancel} />
            </div>
          </Show>
        </footer>
        <Show when={confirm() !== 'discard'}>
          <div class="schedule-apply" ref={applyArea}>
            <Show when={confirm() === 'apply'} fallback={
              <Button label="Apply rule" kind="quiet" busy={busy()} disabledReason={applyDisabled()} onClick={() => {
                setConfirm('apply');
                requestAnimationFrame(() => applyArea?.querySelector('button')?.focus());
              }} />
            }>
              <p>This applies the displayed changes to the Fleet rule.</p>
              <div class="schedule-actions">
                <Button label="Keep editing" kind="quiet" onClick={keepEditing} />
                <Button label="Confirm apply" kind="primary" disabledReason={applyDisabled()} onClick={() => void apply()} />
              </div>
            </Show>
          </div>
        </Show>
      </aside>
    </div>
  </section>;
}

export function ScheduleQuickInterval(p: { draft: ScheduleDraft; edit: (d: ScheduleDraft) => void; save: (d: ScheduleDraft) => void }) {
  const [minutes, setMinutes] = createSignal<string>();
  const base = () => p.draft.value;
  const eligible = () => base().when === 'every' && interval(base()) % scale.min === 0;
  const value = () => ({ ...base(), unit: 'min' as const, interval: minutes() ?? String(interval(base()) / scale.min) });
  const valid = () => wholeInterval(value());
  const changed = () => eligible() && valid() && interval(base()) !== interval(value());
  const draft = () => ({ ...p.draft, value: eligible() ? value() : base() });
  return <div class="schedule-quick">
    <div class="schedule-actions">
      <Show when={eligible()} fallback={<span>{scheduleTiming(base())}</span>}>
        <TextField label="Check interval in minutes" value={value().interval} onChange={setMinutes}
          error={valid() ? undefined : 'Enter positive whole minutes.'} />
      </Show>
      <Button label="Full editor" kind="quiet" onClick={() => p.edit(draft())} />
    </div>
    <Show when={eligible() && valid()}>
      <p>{(86400000 / interval(value())).toLocaleString('en', { maximumFractionDigits: 2 })}
        {value().kinds.length ? ' checks / day' : ' scheduled wakes / day'}</p>
    </Show>
    <Show when={changed()}><Button label="Save draft" kind="primary" onClick={() => { p.save(draft()); setMinutes(undefined); }} /></Show>
  </div>;
}
