import { BalanceLine, LiveIndices, StatusPill } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { attention, observed } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const wall = () => props.path.endsWith('-wall');
  return <div class="live" data-ui="live" data-wall={wall() ? '' : undefined}>
    <header class="live-bar">
      {wall() && <b class="brand">Fleet live</b>}
      <StatusPill state="working" text="All systems working" />
    </header>
    <BalanceLine data={attention} passive={wall()} />
    <div class="live-cols"><div class="live-main">
      <LiveIndices data={observed} timezone="UTC" wall={wall()} />
    </div></div>
  </div>;
}
