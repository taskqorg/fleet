import { Show, createEffect, createSignal, createUniqueId } from 'solid-js';
import type { TaskPausedRunStop } from '../../../../contracts/generated/ops.ts';
import { Button, Icon } from './primitives.tsx';

export function PausedRunStop(props: {
  taskName: string;
  activeRuns?: number;
  result?: TaskPausedRunStop;
  disabledReason?: string;
  onStop?: (expectedRuns: number) => Promise<void>;
  onReturnFocus: () => void;
}) {
  const id = createUniqueId();
  const [confirm, setConfirm] = createSignal<number>();
  const [busy, setBusy] = createSignal(false);
  let opener: HTMLElement | undefined;
  let region: HTMLDivElement | undefined;
  const active = () => props.result?.activeRuns ?? props.activeRuns ?? 0;
  const unavailable = () => props.disabledReason
    ?? (props.onStop && confirm() === props.activeRuns ? undefined : 'The task or its active runs changed');
  const close = (fromDetail = false) => {
    setConfirm(undefined);
    requestAnimationFrame(() => {
      const focus = document.activeElement;
      if (!region?.isConnected || (!fromDetail && focus !== document.body && !region.contains(focus))) return;
      if (opener?.isConnected) opener.focus({ preventScroll: true });
      else props.onReturnFocus();
    });
  };
  const stop = async (count: number) => {
    if (busy() || unavailable() || !props.onStop) return;
    setBusy(true);
    try { await props.onStop(count); }
    finally { setBusy(false); close(); }
  };

  createEffect(confirm, count => {
    if (!count) return;
    const detail = region?.closest<HTMLElement>('[data-ui=detail]') ?? region;
    const dismiss = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || event.defaultPrevented || busy()) return;
      event.preventDefault();
      event.stopPropagation();
      close(true);
    };
    detail?.addEventListener('keydown', dismiss);
    return () => detail?.removeEventListener('keydown', dismiss);
  });

  return (
    <div ref={region} hidden={!active() && !props.result && !confirm()} data-ui="paused-run-stop" class="paused-run-stop">
      <Show when={active() > 0}>
        <div class="state-line">
          <span class="state-line"><Icon name="activity" /><span>{props.result?.outcome === 'unconfirmed' ? 'Last observed: ' : ''}{active()} {active() === 1 ? 'run still working' : 'runs still working'}</span></span>
          <Show when={props.onStop}>
            <Button label="Stop" icon="square" disabledReason={props.disabledReason} expanded={!!confirm()}
              controls={confirm() ? id : undefined} busy={busy()}
              onClick={event => {
                opener = event.currentTarget as HTMLElement;
                setConfirm(props.activeRuns);
              }} />
          </Show>
        </div>
      </Show>
      <div role="status">
        <Show when={props.result}>
          {result => (
            <div class={result().outcome === 'pending' ? 'muted' : 'state-line'}>
              <Show when={result().outcome !== 'pending'}><Icon name="activity" /></Show>
              {({
                pending: 'Stop requested. Waiting for the host to confirm.',
                stopped: result().runs === 1 ? 'Run stopped' : 'Runs stopped',
                ended: 'Active work ended.',
                unconfirmed: 'Stop outcome is unconfirmed.',
              })[result().outcome]}
            </div>
          )}
        </Show>
      </div>
      <Show when={confirm()} keyed>{count =>
        <section id={id} aria-labelledby={id + '-title'} class="paused-run-confirm" tabindex={-1}
          ref={panel => requestAnimationFrame(() => { if (panel.isConnected) panel.focus({ preventScroll: true }); })}>
          <h3 id={id + '-title'}>Stop active work?</h3>
          <p>This cancels <span class="mono">{props.taskName}</span> and asks the host to stop its active work. Finished changes stay.</p>
          <div class="state-line">
            <Button label="Keep paused" disabledReason={busy() ? 'Stop request in progress' : undefined} onClick={() => close()} />
            <Button label="Stop and cancel" kind="attention" busy={busy()} disabledReason={unavailable()} onClick={() => void stop(count)} />
          </div>
        </section>
      }</Show>
    </div>
  );
}
