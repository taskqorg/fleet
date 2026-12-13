import { createSignal, For, Show } from 'solid-js';
import {
  BalanceLine, Button, FigureTile, HostBand, LiveIndices, LiveRow, LiveStallAge,
  LiveStallCount, LiveStallReason, WorkFacts,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { balance, clock, indices, stalls } from './fixture.ts';

export default function FlowIdleScene(props: SceneProps) {
  const wall = () => props.path.endsWith('-wall');
  const unknown = () => props.path.endsWith('-unknown');
  const clear = () => props.path.endsWith('-clear');
  const visible = () => clear() || unknown() ? [] : stalls;
  const summary = () => unknown() ? undefined : clear()
    ? { ...balance.line, now: 'Codex can start on an eligible host.', waitingForQuota: false } : balance.line;
  const [detail, setDetail] = createSignal<(typeof stalls)[number] | 'balance'>();
  let opener: HTMLElement | undefined;
  let scroller: HTMLElement | null | undefined;
  let scrollTop = 0;
  let heading!: HTMLHeadingElement;
  const open = (next: (typeof stalls)[number] | 'balance', from: HTMLElement) => {
    opener = from;
    scroller = from.closest('.shell-main');
    scrollTop = scroller?.scrollTop ?? 0;
    setDetail(next);
    requestAnimationFrame(() => { heading?.focus(); if (scroller) scroller.scrollTop = 0; });
  };
  const back = () => {
    setDetail(undefined);
    requestAnimationFrame(() => {
      opener?.focus({ preventScroll: true });
      if (scroller) scroller.scrollTop = scrollTop;
    });
  };

  return <div class="live" data-flow-idle-preview data-wall={wall() ? '' : undefined}>
    <div hidden={!!detail()}>
      <header class="live-bar">
        <Show when={wall()}><b class="brand">Fleet live</b></Show>
        <LiveStallCount count={visible().length} />
      </header>
      <BalanceLine data={summary()} passive={wall()} onOpen={event => {
        event.preventDefault();
        open('balance', event.currentTarget as HTMLElement);
      }} />
      <div class="live-cols">
        <div class="live-main">
          <LiveIndices data={indices} timezone="Asia/Bangkok" wall={wall()} />
          <section class="live-figures" aria-label="Figures">
            <FigureTile label="Agents working" value={{ value: 0, basis: 'measured' }} of={8} sub="of 8 slots" trend={[]} trendLabel="Agents working" />
            <FigureTile label="Tasks done today" value={{ value: 3, basis: 'measured' }} sub="local day" trend={[]} trendLabel="Tasks done" />
          </section>
          <section class="live-hosts" aria-label="Hosts">
            <h2 class="live-h">Hosts · worker slots · 24h runs</h2>
            <HostBand name="linux" state="normal" facts="Linux" slots={[{ slot: 1, state: 'idle', free: 6 }]} />
            <HostBand name="windows" state="normal" facts="Windows" slots={[{ slot: 1, state: 'idle', free: 2 }]} />
          </section>
        </div>
        <aside class="live-side" aria-label="Now">
          <Show when={unknown()}><p>Current task stalls could not be confirmed.</p></Show>
          <Show when={visible().length}>
            <section aria-label="In work">
              <h2 class="live-h">In work <span class="mono">{visible().length}</span></h2>
              <ul class="live-list">
                <For each={visible()}>{stall =>
                  <LiveRow kind="task" state="queued" code={stall.code} title={stall.title}
                    onOpen={wall() ? undefined : from => open(stall, from)}
                    facts={<WorkFacts before={<LiveStallReason reason={stall.reason} wrap
                      tone={stall.kind === 'dispatch_quota' ? 'attention' : 'danger'} />}
                      time={<LiveStallAge since={stall.since} preparing />} />} />
                }</For>
              </ul>
            </section>
          </Show>
        </aside>
      </div>
    </div>
    <Show when={detail()} keyed>{item =>
      <section aria-label={item === 'balance' ? 'Balancing preview' : 'Task preview'}>
        <Button label="Return to Live" icon="arrow-left" iconOnly onClick={back} />
        <h2 ref={heading} tabindex={-1}>{item === 'balance' ? 'Balancing' : item.title}</h2>
        <p>{item === 'balance' ? balance.line.now : item.reason}</p>
      </section>
    }</Show>
  </div>;
}
