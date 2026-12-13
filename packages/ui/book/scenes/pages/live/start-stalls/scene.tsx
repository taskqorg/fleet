import { createSignal, For, Show } from 'solid-js';
import { BalanceLine, Button, HostBand, LiveIndices, LiveRow, LiveStartStalls, LiveStallCount, StatusPill } from '../../../../../src/index.ts';
import type { LiveIndicesSelection } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { indices, quota, stalls } from './fixture.ts';

type Stall = typeof stalls[number];

export default function Scene(props: SceneProps) {
  const wall = () => props.path.endsWith('-wall');
  const home = () => props.path.endsWith('-home');
  const clear = () => props.path.endsWith('-clear');
  const [detail, setDetail] = createSignal<Stall | 'balance'>();
  const [selection, setSelection] = createSignal<LiveIndicesSelection>();
  let detailTitle: HTMLHeadingElement | undefined;
  let opener: HTMLElement | undefined;
  let scrollTop = 0;
  const pane = () => opener?.closest('.shell-main');
  const show = (value: Stall | 'balance', element: HTMLElement) => {
    opener = element;
    scrollTop = pane()?.scrollTop ?? 0;
    history.pushState({ designPreview: true }, '', '#/demo/' + (value === 'balance' ? 'balancing' : value.code));
    setDetail(value);
    requestAnimationFrame(() => {
      const scroller = pane();
      if (scroller) scroller.scrollTop = 0;
      detailTitle?.focus({ preventScroll: true });
    });
  };
  const goBack = () => {
    history.back();
    setDetail(undefined);
    requestAnimationFrame(() => {
      const scroller = pane();
      if (scroller) scroller.scrollTop = scrollTop;
      opener?.focus({ preventScroll: true });
    });
  };
  return <div class="live" data-start-stall-preview data-wall={wall() ? '' : undefined}>
    <div hidden={Boolean(detail())} class="start-stall-demo">
      <header class="live-bar">
        <Show when={wall()}><b class="brand">Fleet live</b></Show>
        <Show when={!home() && !clear()}><LiveStallCount count={stalls.length} /></Show>
        <Show when={clear()}><StatusPill state="working" /></Show>
      </header>
      <BalanceLine passive={wall()} data={{ now: clear() ? 'Next new task goes to available host.' : quota, running: [], out: [], needsOwner: [] }}
        onOpen={event => {
          event.preventDefault();
          show('balance', event.currentTarget as HTMLElement);
        }} />
      <Show when={!home()}>
        <Show when={!clear()}>
          <LiveStartStalls rows={stalls} passive={wall()} onOpen={(key, opener) => {
            const stall = stalls.find(row => row.code === key);
            if (stall) show(stall, opener);
          }} />
        </Show>
        <div class="live-cols">
          <div class="live-main">
            <LiveIndices data={indices} timezone="UTC" wall={wall()} initial={selection()} onSelection={setSelection} />
            <section class="live-hosts" aria-label="Hosts">
              <h2 class="live-h">Hosts · worker slots · 24h runs</h2>
              <HostBand name="pds18-native" facts="linux" state="normal" />
              <HostBand name="windows" facts="win32" state="normal" />
            </section>
          </div>
          <aside class="live-side" aria-label="Now">
            <section aria-label="Projects now">
              <h2 class="live-h">Projects · now</h2>
              <ul class="live-list">
                <LiveRow kind="project" name="Fleet preview" running={0} open={16} queued={4} done={7}
                  trend={[0, 1, 0, 1, 2, 1, 3]} trendLabel="Tasks closed in the last 24 hours" />
              </ul>
            </section>
          </aside>
        </div>
      </Show>
    </div>
    <Show when={detail()} keyed>{value =>
      <section class="live-starting">
        <div><Button label={home() ? 'Return to Home' : 'Return to Live'} icon="arrow-left" onClick={goBack} /></div>
        <h2 ref={detailTitle} tabindex={-1}>{value === 'balance' ? 'Balancing' : value.title}</h2>
        <Show when={value === 'balance'} fallback={value !== 'balance' && <p>{value.code} · {value.reason}</p>}>
          <p>{quota}</p>
          <p>Codex · Main · Switch at 80%</p>
          <p>Codex · Team · Switch at 90%</p>
        </Show>
      </section>
    }</Show>
  </div>;
}
