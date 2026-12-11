import { createSignal, For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type {
  SpendConfigurationComparison, SpendConfigurationSplit,
} from '../../../../contracts/generated/ops.ts';
import { numMeasured, percent } from '../format.ts';
import { Choice, ProjectPick, type PickProject } from '../controls/forms.tsx';
import { DetailSection, Empty, ErrorBanner, Num, Skeleton } from '../controls/primitives.tsx';
import { DataTable, Disclosure } from '../controls/tables.tsx';

const splits = [
  { id: 'none', label: 'None' }, { id: 'harness', label: 'Harness' },
  { id: 'host', label: 'Host' }, { id: 'both', label: 'Both' },
] as const;
const costBases = [
  { id: 'subscription', label: 'Subscription estimate' }, { id: 'billed', label: 'Billed USD' },
] as const;
const columns = ['Tasks', 'Cost / task', 'Runs / task', 'Recovery or retry', 'Model time / task', 'Elapsed / task'];

export function ConfigurationComparison(props: {
  projects: PickProject[];
  project: string | null;
  onProject: (id: string | null) => void;
  periods?: readonly { id: string; label: string }[];
  period?: string;
  onPeriod?: (id: string) => void;
  dates: string;
  split: SpendConfigurationSplit;
  onSplit: (split: SpendConfigurationSplit) => void;
  data: SpendConfigurationComparison | null;
  labLink: JSX.Element;
  onToggle?: (open: boolean) => void;
  chooseProject?: boolean;
  error?: string | null;
  onRetry?: () => void;
}) {
  const [basis, setBasis] = createSignal<'subscription' | 'billed'>('subscription');

  const content = () => <>
      <p>Observational. Tasks differ, so use these figures to see what happened. {props.labLink}</p>
      <div class="comparison-controls">
        <ProjectPick label="Project" projects={props.projects} value={props.project} onChange={props.onProject} />
        <div class="row">
          <Show when={props.periods}>{periods => <Choice label="Period" value={props.period ?? ''} options={[...periods()]} onChange={id => props.onPeriod?.(id)} />}</Show>
          <span class="muted">{props.dates}</span>
        </div>
        <div class="row"><span>Split by</span><Choice label="Split by" value={props.split} options={[...splits]} onChange={id => props.onSplit(id as SpendConfigurationSplit)} /></div>
        <Choice label="Cost basis" value={basis()} options={[...costBases]} onChange={id => setBasis(id === 'billed' ? 'billed' : 'subscription')} />
      </div>
      <Show when={props.data?.rows.some(row => row.tasks < props.data!.minimumTasks)}>
        <p class="muted">Fewer than {props.data?.minimumTasks} completed tasks · too few tasks to compare</p>
      </Show>
      <Show when={props.error} fallback={
        <Show when={props.data} fallback={props.chooseProject
          ? <Empty text="Choose a project to compare agent configurations." /> : <Skeleton rows={3} />}>{data =>
          <Show when={data().rows.length > 0} fallback={<Empty text="No accepted or verified delivered results in this period." />}>
            <DataTable label="Agent configurations per completed task" head={<tr>
              <th scope="col">Configuration</th>
              <For each={columns}>{label => <th scope="col" class="num">{label}</th>}</For>
            </tr>}>
              <For each={data().rows}>{row => {
                const low = () => row.tasks < data().minimumTasks;
                const splitLabel = () => [row.harness, row.host].filter(Boolean).join(' · ');
                return <tr class={{ 'comparison-low': low() }}>
                  <th scope="row">
                    <strong>{row.model}</strong>
                    <div class="muted">{row.profile} · rev {row.revision}</div>
                    <Show when={splitLabel()}><div class="muted">{splitLabel()}</div></Show>
                    <Show when={low()}><div class="muted">Too few tasks</div></Show>
                  </th>
                  <td data-label={columns[0]} class="num"><span class={{ muted: low() }}>{row.tasks}</span></td>
                  <td data-label={columns[1]} class="num"><Num kind="money" m={{ ...row[basis()], currency: 'USD' }} /></td>
                  <td data-label={columns[2]} class="num"><span class={{ muted: low() }}>{(row.runs / row.tasks).toFixed(2)}</span></td>
                  <td data-label={columns[3]} class="num"><span class={{ muted: low() }}>{percent(row.recovered, row.tasks).text}</span></td>
                  <td data-label={columns[4]} class="num"><Num kind="duration" m={numMeasured(row.modelTimeMs, 0.001)} /></td>
                  <td data-label={columns[5]} class="num"><Num kind="duration" m={numMeasured(row.elapsedMs, 0.001)} /></td>
                </tr>;
              }}</For>
            </DataTable>
          </Show>
        }</Show>
      }>{error => <ErrorBanner text={error()} onRetry={props.onRetry} />}</Show>
      <Disclosure summary="How tasks and time are counted">
        <p>Each task counts once when its result is accepted or required delivery is verified. Its result-producing run supplies the configuration. Runs, cost and model API time include earlier attempts. Calendar time begins at the first task run. Recovery or retry counts only recorded interventions.</p>
      </Disclosure>
  </>;
  return <div class="configuration-comparison">
    {props.onToggle
      ? <Disclosure summary="Agent configurations" onToggle={props.onToggle}>{content()}</Disclosure>
      : <DetailSection title="Agent configurations">{content()}</DetailSection>}
  </div>;
}
