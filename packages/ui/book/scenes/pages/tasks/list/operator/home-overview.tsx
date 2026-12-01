import { createSignal, For } from 'solid-js';
import { BotTile, Button, Composer, DetailSection, PulseLine, SessionCard, TargetPicker, type Target } from '../../../../../../src/index.ts';
import { conversations } from '../conversation/lifecycle-fixture.ts';
import { bookGo } from '../routes.ts';
import { openGlobalTalk } from '../quick.tsx';

const targets: Target[] = [
  { id: 'fleet', kind: 'pm', name: 'PM · Fleet', about: 'Discuss Fleet work', project: 'Fleet', avatar: { letter: 'P', tone: 'neutral' }, state: 'working' },
  { id: 'hal0', kind: 'bot', name: 'HAL0', about: 'Coordinates Fleet work', project: 'Fleet', avatar: { letter: 'H', tone: 'success' }, state: 'asleep' },
];
const working = conversations.filter(row => row.state === 'running');
const queued = conversations.filter(row => row.state === 'preparing');
const open = (code: string) => bookGo('/conversations/' + code);

export function HomeOverview(p: { openQuestion: () => void }) {
  const [target, setTarget] = createSignal('fleet');
  return <article class="detail home" aria-label="Home overview" data-home-overview>
    <header class="home-head">
      <h2 class="home-hello">Good afternoon</h2>
      <PulseLine working={working.length} queued={queued.length} done={83}
        countHref={state => state === 'done' ? '#/history' : '#/conversations?state=' + (state === 'queued' ? 'preparing' : 'running')}
        liveHref="#/live" />
    </header>
    <Composer placeholder="Message a project PM or bot" draftKey={'home-overview:' + target()}
      target={<TargetPicker targets={targets} value={target()} onPick={setTarget} onNew={() => openGlobalTalk('/home')} />}
      onSend={() => Promise.reject(new Error('Preview keeps this as a draft.'))} />
    <DetailSection title="Waiting for you" count={1}>
      <div class="home-cards">
        <SessionCard name="Navigation research" project="Fleet" avatar={{ letter: 'F', tone: 'neutral' }} state="waiting"
          now="The navigation research result is ready for your decision." onOpen={p.openQuestion}
          question={<span id="operator-launch-home-question" data-book-focus="operator-launch-home-question" onClick={e => e.stopPropagation()}>
            <Button label="Review result" icon="file-text" onClick={p.openQuestion} />
          </span>} />
      </div>
    </DetailSection>
    <DetailSection title="Working" count={working.length}>
      <div class="home-cards"><For each={working}>{row =>
        <SessionCard name={row.title} project="Fleet" avatar={{ letter: 'F', tone: 'neutral' }} state="working"
          now={row.code === 'C-FLT-8174' ? 'Checking the latest delivery.' : 'Reading the retained evidence.'} onOpen={() => open(row.code)} />
      }</For></div>
    </DetailSection>
    <DetailSection title="Queued" count={queued.length}>
      <div class="home-cards"><For each={queued}>{row =>
        <SessionCard name={row.title} project="Fleet" avatar={{ letter: 'F', tone: 'neutral' }} state="queued"
          now="Waiting for a host." onOpen={() => open(row.code)} />
      }</For></div>
    </DetailSection>
    <DetailSection title="Asleep">
      <div class="home-cards"><BotTile name="HAL0" avatar={{ letter: 'H', tone: 'success' }}
        about="Coordinates Fleet work" onOpen={() => open('C-FLT-8145')} onWake={() => open('C-FLT-8145')} /></div>
    </DetailSection>
  </article>;
}
