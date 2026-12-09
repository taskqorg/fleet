import { createMemo, createSignal, For, Show } from 'solid-js';
import { Switch, SwitchThumb } from '@ui-sdk/solid/switch';
import type { JSX } from '@solidjs/web';
import { Choice, DetailSection, Empty, Icon, ReflowRow, ReflowTable } from '../controls.tsx';
import { duration, money } from '../format.ts';
import type { IconName, Tone } from '../registry.ts';

const states = {
  runaway: { label: 'Firing too often', icon: 'activity', tone: 'danger' },
  overdue: { label: 'Overdue', icon: 'clock', tone: 'attention' },
  scheduled: { label: 'Scheduled', icon: 'clock', tone: 'neutral' },
  unknown: { label: 'Unknown', icon: 'circle-question-mark', tone: 'neutral' },
  manual: { label: 'Manual', icon: 'play', tone: 'neutral' },
  paused: { label: 'Paused', icon: 'pause', tone: 'neutral' },
} satisfies Record<string, { label: string; icon: IconName; tone: Tone }>;

export type TriggerOverviewRow = {
  key: string;
  name: string;
  target: string;
  cadence: string;
  state: keyof typeof states;
  lastFire: JSX.Element;
  evidence: JSX.Element;
  owner?: string;
};

export type AutomationUsage = {
  runs: number;
  noAction: number;
  unknownVerdicts: number;
  modelMs?: number | null;
  subscriptionUsd?: number | null;
};

export type AutomationOverviewRow = TriggerOverviewRow & {
  usage: AutomationUsage | null;
  enabled: boolean;
  setBy: string;
  canEnable: boolean;
  inFindings: boolean;
  saving?: boolean;
  saveError?: string;
};

const columns = ['Trigger', 'State', 'Runs', 'No action', 'Cost', 'Model time', 'Enable'];

function UsageFact(p: { label: string; value: string }) {
  return <span class="automation-fact"><span class="automation-fact-label">{p.label}</span><span class="mono">{p.value}</span></span>;
}

export function AutomationOverviewContent(p: {
  rows: readonly AutomationOverviewRow[];
  periods: { id: string; label: string }[];
  period: string;
  onPeriod: (id: string) => void;
  onEnable: (key: string, enabled: boolean) => void;
  fallback?: JSX.Element;
}) {
  const [selected, setSelected] = createSignal<string>();
  const findings = createMemo(() => p.rows.filter(row => row.inFindings));
  const others = createMemo(() => p.rows.filter(row => !row.inFindings));

  function table(label: string, rows: () => readonly AutomationOverviewRow[]) {
    return <ReflowTable label={label} head={columns}
      cols="minmax(7rem, 1.8fr) minmax(5.75rem, 1fr) minmax(2.3rem, .4fr) minmax(4.5rem, .8fr) minmax(3.4rem, .65fr) minmax(4.6rem, .8fr) minmax(4.25rem, .75fr)">
      <For each={rows()} keyed={row => row.key}>{row => {
        const status = () => states[row().state];
        const usage = () => row().usage;
        const quiet = () => {
          const u = usage();
          if (!u) return 'Unknown';
          if (u.unknownVerdicts) return `${u.noAction} · —`;
          return u.runs ? `${u.noAction} · ${Math.round(100 * u.noAction / u.runs)}%` : '0 · —';
        };
        return <ReflowRow name={row().name} subtitle={row().target + " · " + row().cadence}
          lead={<span class={`t-${status().tone}`}><Icon name={status().icon} /></span>}
          selected={selected() === row().key}
          onOpen={() => setSelected(key => key === row().key ? undefined : row().key)}
          cells={[
            { part: 'state', el: <span class="automation-state">
              <span class={`badge t-${status().tone}`}>{status().label}</span>
              <Show when={row().owner}><span class="automation-setter">Problem owner {row().owner}</span></Show>
            </span> },
            { part: 'meta', el: <UsageFact label="Runs" value={usage()?.runs.toLocaleString('en-US') ?? 'Unknown'} /> },
            { part: 'meta', el: <UsageFact label="No action" value={quiet()} /> },
            { part: 'meta', el: <UsageFact label="Cost" value={usage()?.subscriptionUsd == null ? 'Unknown' : money(usage()!.subscriptionUsd!).text} /> },
            { part: 'time', el: <span class="automation-fact">
              <UsageFact label="Model time" value={usage()?.modelMs == null ? 'Unknown' : duration(usage()!.modelMs! / 1000).text} />
              <span class="automation-setter" data-tip="Last fired"><Icon name="clock" label="Last fired" /> {row().lastFire}</span>
            </span> },
            { part: 'state', el: <span class="automation-enable" onClick={e => e.stopPropagation()}>
              <Switch class="automation-switch" data-trigger-enable={row().key} checked={row().enabled}
                aria-label={`Enable ${row().name} for ${row().target}`}
                aria-busy={row().saving ? 'true' : undefined} disabled={!row().canEnable}
                onCheckedChange={next => { if (!row().saving) p.onEnable(row().key, next); }}>
                <SwitchThumb class="automation-thumb" />
                <span>{row().saving ? 'Saving' : row().enabled ? 'On' : 'Off'}</span>
              </Switch>
              <span class="automation-setter">{row().setBy === 'Unknown' ? 'Setter unknown' : 'By ' + row().setBy}</span>
              <Show when={row().saveError}><span role="alert" class="t-danger">{row().saveError}</span></Show>
            </span> },
          ]}
          detail={<>
            {row().evidence}
            <Show when={usage()?.unknownVerdicts}><p>{usage()?.unknownVerdicts} runs have no recorded verdict. The count includes confirmed no-action runs only.</p></Show>
            <p>A run ends with no action when it completes successfully without changing state or sending a message to a person.</p>
          </>} />;
      }}</For>
    </ReflowTable>;
  }

  return <div class="automation-overview">
    <div class="automation-period">
      <Choice label="Reporting period" options={p.periods} value={p.period} onChange={p.onPeriod} />
      <span class="muted">Subscription-equivalent USD</span>
    </div>
    <Show when={findings().length}><DetailSection title="Open findings">{table('Open findings', findings)}</DetailSection></Show>
    <Show when={others().length}><DetailSection title={findings().length ? 'Other triggers' : 'Triggers in view'}>{table('Other triggers', others)}</DetailSection></Show>
    <Show when={!p.rows.length}>{p.fallback ?? <Empty text="No triggers in view." />}</Show>
  </div>;
}
