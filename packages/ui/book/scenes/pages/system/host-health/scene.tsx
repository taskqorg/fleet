import { Show } from 'solid-js';
import { DetailHead, DetailSection, HostHealthReadings, HostPressureDisclosure, HostPressureReadings, KvRow, StateBadge, healthRange } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { ciJob, ciPressure, execution, executionPressure, hostHealth } from './fixture.ts';

const timeZone = 'Asia/Bangkok';
const scope = { width: '100%', 'max-width': '64rem', margin: '0 auto', 'box-sizing': 'border-box' } as const;

function HostHealth(props: { available: boolean }) {
  return <article class="detail" style={scope} aria-label="Host detail" data-pressure-study>
    <DetailHead title={hostHealth.hostId} state={<StateBadge family="host" state="online" />} />
    <HostHealthReadings health={props.available ? hostHealth : null} now={hostHealth.toMs} timeZone={timeZone} />
  </article>;
}

function PressureMark(props: { window?: typeof executionPressure.pressure[number]; systemRead: boolean; open: boolean }) {
  return <Show when={props.window} keyed>{window =>
    <HostPressureDisclosure host={hostHealth.hostId} window={window} timeZone={timeZone}
      open={props.open} summaryClass="pressure-study-trigger">
      <Show when={props.systemRead}>
        <HostPressureReadings signal={window.signal} points={hostHealth.points.filter(point =>
          Date.parse(point.at) >= window.fromMs && Date.parse(point.at) <= window.toMs)} />
      </Show>
    </HostPressureDisclosure>
  }</Show>;
}

function WorkDetail(props: { surface: 'execution' | 'ci'; mark: boolean; systemRead: boolean; open: boolean }) {
  const isCI = () => props.surface === 'ci';
  const job = () => isCI() ? ciJob : execution;
  const overlap = () => props.mark ? (isCI() ? ciPressure.hostPressure.pressure[0] : executionPressure.pressure[0]) : undefined;
  return <article class="detail" style={scope} aria-label={isCI() ? 'CI job detail' : 'Execution detail'} data-pressure-study>
    <DetailHead title={job().title} aside={isCI() ? ciJob.workflow : undefined} state={<StateBadge family="execution" state={job().state} />} />
    <DetailSection title={isCI() ? 'Failure' : 'Failure classification'}>
      <KvRow label="Reason" value={job().reason} />
      <PressureMark window={overlap()} systemRead={props.systemRead} open={props.open} />
    </DetailSection>
    <DetailSection title="Timing">
      <KvRow label={isCI() ? 'Job time' : 'Run time'} value={<span class="num">{healthRange(job().startedAt, job().endedAt, timeZone)}</span>} />
    </DetailSection>
  </article>;
}

export default function Scene(props: SceneProps) {
  const state = () => props.path.split('/').at(-1);
  return <Show when={state()?.startsWith('host')} fallback={<WorkDetail
    surface={state()?.startsWith('ci') ? 'ci' : 'execution'}
    open={state()?.endsWith('-open') ?? false} mark={state() !== 'execution-clear'} systemRead={state() !== 'ci-restricted'} />}>
    <HostHealth available={state() === 'host'} />
  </Show>;
}
