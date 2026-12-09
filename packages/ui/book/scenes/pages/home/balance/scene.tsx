import type { SceneProps } from '../../../../scene-shell.tsx';
import { BalanceLine, Composer, GroupHeader, PulseLine, SessionCard } from '../../../../../src/index.ts';
import { attention, states } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const data = () => props.path === '/home/balance' ? attention : states[props.path.replace('/home/balance-', '')];
  return <article class="detail home" data-ui="home" aria-label="Home">
    <header class="home-head">
      <h2 class="home-hello">Good afternoon, Alex</h2>
      <PulseLine working={3} queued={1} done={12} countHref={() => '/conversations'} liveHref="/live" />
      <BalanceLine data={data()} />
    </header>
    <Composer placeholder="Talk to anyone…" onSend={() => {}} />
    <section class="home-group" aria-label="Working">
      <GroupHeader icon="activity" tone="running" label="Working" count={3} open onToggle={() => {}} />
      <div class="home-cards">
        <SessionCard name="PM · Fleet" project="fleet" avatar={{ letter: 'P' }} state="working"
          now="Review release notes." onOpen={() => {}} />
        <SessionCard name="Delivery" avatar={{ letter: 'D' }} state="working"
          now="Check the delivery report." onOpen={() => {}} />
        <SessionCard name="Setup" avatar={{ letter: 'S' }} state="working"
          now="Document worker setup." onOpen={() => {}} />
      </div>
    </section>
  </article>;
}
