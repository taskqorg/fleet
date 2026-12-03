import { createMemo, createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { DetailSection, Empty, Icon, ReflowRow, ReflowTable } from '../controls.tsx';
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

export function TriggerOverviewContent(p: { rows: readonly TriggerOverviewRow[] }) {
  const [selected, setSelected] = createSignal<string>();
  const findings = createMemo(() => [
    ...p.rows.filter(row => row.state === 'runaway'),
    ...p.rows.filter(row => row.state === 'overdue'),
  ]);
  const other = createMemo(() => ['scheduled', 'unknown', 'manual', 'paused'].flatMap(
    state => p.rows.filter(row => row.state === state),
  ));

  function table(label: string, rows: () => readonly TriggerOverviewRow[], withOwner = false) {
    return (
      <ReflowTable label={label} head={['Trigger', 'State', 'Target', 'Schedule', ...(withOwner ? ['Owner'] : []), 'Last fired']}
        cols={`minmax(0, 1.3fr) minmax(7.5rem, 0.85fr) minmax(0, 1fr) minmax(0, 0.9fr) ${withOwner ? 'minmax(5rem, 0.7fr) ' : ''}minmax(6rem, 0.7fr)`}>
        <For each={rows()} keyed={row => row.key}>{row => {
          const status = () => states[row().state];
          return (
            <ReflowRow name={row().name}
              lead={<span class={`t-${status().tone}`}><Icon name={status().icon} /></span>}
              selected={selected() === row().key}
              onOpen={() => setSelected(key => key === row().key ? undefined : row().key)}
              cells={[
                { part: 'state', el: <span class={`badge t-${status().tone}`}>{status().label}</span> },
                { part: 'meta', el: row().target },
                { part: 'meta', el: row().cadence },
                ...(withOwner ? [{ part: 'meta' as const, el: <span><Icon name="bot" label="Problem owner" /> {row().owner ?? 'Unknown'}</span> }] : []),
                { part: 'time', el: <span class="mono">{row().lastFire}</span> },
              ]}
              detail={row().evidence} />
          );
        }}</For>
      </ReflowTable>
    );
  }

  return (
    <>
      <Show when={findings().length}>
        <DetailSection title="Open findings">{table('Open findings', findings, true)}</DetailSection>
      </Show>
      <Show when={other().length}>
        <DetailSection title={findings().length ? 'Other triggers' : 'Triggers in view'}>
          {table('Other triggers', other)}
        </DetailSection>
      </Show>
      <Show when={!p.rows.length}><Empty text="No triggers in view." /></Show>
    </>
  );
}
