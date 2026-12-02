import { createSignal, For, Show } from 'solid-js';
import { Button, LiveRow, LiveStallAge, LiveStallCount, LiveStallReason, WorkFacts, exact } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { tasks } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const wall = () => props.path.endsWith('-wall');
  const clear = () => props.path.endsWith('-clear');
  const stalled = () => clear() ? 0 : tasks.filter(task => task.stall).length;
  const [selected, select] = createSignal<(typeof tasks)[number]>();
  let heading: HTMLHeadingElement | undefined;
  let returnTo: HTMLElement | undefined;
  let returnScroll = 0;
  const open = (task: (typeof tasks)[number]) => {
    returnTo = document.activeElement instanceof HTMLElement ? document.activeElement : undefined;
    const scroll = returnTo?.closest('main');
    returnScroll = scroll?.scrollTop ?? 0;
    select(task);
    requestAnimationFrame(() => heading?.focus());
  };
  const back = () => {
    select(undefined);
    returnTo?.focus({ preventScroll: true });
    const scroll = returnTo?.closest('main');
    if (scroll) scroll.scrollTop = returnScroll;
  };

  return <div class="live" data-stalled-work-preview data-wall={wall() ? '' : undefined}>
    <div class="live-bar">
      <Show when={wall()}><b class="brand">Fleet live</b></Show>
      <LiveStallCount count={stalled()} />
    </div>
    <div class="live-side stall-preview">
      <section aria-labelledby="preview-work">
        <h2 id="preview-work" class="live-h">In work <span class="mono">{tasks.length}</span></h2>
        <ul class="live-list">
          <For each={tasks}>{task => {
            const stall = () => clear() ? undefined : task.stall;
            return <LiveRow kind="task" code={task.code} title={task.title} state={task.state}
              onOpen={wall() ? undefined : () => open(task)}
              facts={<WorkFacts attempts={task.attempts} agent={task.agent} workAt={task.started}
                before={<Show when={stall()} keyed>{item =>
                  <LiveStallReason reason={item.reason} tone={item.tone} />
                }</Show>}
                time={stall() ? <LiveStallAge since={stall()!.since} /> : undefined}
              />}
            />;
          }}</For>
        </ul>
      </section>
      <Show when={selected()} keyed>{task =>
        <section class="stall-detail" aria-labelledby="preview-task">
          <h2 id="preview-task" ref={heading} tabindex={-1}>{task.title}</h2>
          <span class="mono">{task.code}</span>
          <Show when={!clear() && task.stall ? task.stall : undefined} keyed>{stall =>
            <p>{stall.reason} · Stalled since <time>{exact(stall.since)}</time></p>
          }</Show>
          <div><Button icon="arrow-left" label="Return to Live" iconOnly onClick={back} /></div>
        </section>
      }</Show>
    </div>
  </div>;
}
