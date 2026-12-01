// Detail head: the top of the work area for an opened item (patterns/list-detail.md#board).
import { Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Button } from './primitives.tsx';

export function DetailHead(p: {
  /** `project · code` in mono (the project may be a link back to it), or a definition's path and revision; omit where
   * it would only repeat the title. */
  crumb?: JSX.Element;
  title: JSX.Element;
  /** Before the title: the item's own mark, such as a project's tile. */
  lead?: JSX.Element;
  /** Muted text after the title on its line, such as a project's `description · domain`; omit when there is none. */
  aside?: JSX.Element;
  /** The state line under the title: state, progress, age (OR-39). */
  state?: JSX.Element;
  /** The primary action (a split button in the built head) and Share, on the right. */
  actions?: JSX.Element;
  /** Close icon (OR-15); omit where the item is the whole page. */
  onClose?: () => void;
  closeLabel?: string;
}) {
  return (
    <header class="dhead" data-ui="detail-head">
      <div class="detail-h">
        <Show when={p.onClose} keyed>{close => <Button label={p.closeLabel ?? 'Close'} icon="x" iconOnly kind="quiet" onClick={close} />}</Show>
        <Show when={p.crumb}><span class="muted mono">{p.crumb}</span></Show>
        <span class="grow" />
        {p.actions}
      </div>
      <div class={['dh-title-row', { lead: !!p.lead }]}>
        {p.lead}
        <Show when={p.aside} fallback={<h2 class="detail-title">{p.title}</h2>}>
          <div class="dh-title">
            <h2 class="detail-title">{p.title}</h2>
            <span class="dh-aside">{p.aside}</span>
          </div>
        </Show>
      </div>
      <Show when={p.state} keyed>{s => <div class="dh-state">{s}</div>}</Show>
    </header>
  );
}
