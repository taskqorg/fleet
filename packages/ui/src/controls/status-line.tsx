import type { JSX } from '@solidjs/web';
import type { IconName } from '../registry.ts';
import { Icon } from './primitives.tsx';

/**
 * The one marker of a status line (controls/status-states.md#status-line): one icon that never shrinks, centred on the
 * first text line. `label` names the marker when nothing else in the row says the state.
 */
export function StatusMarker(p: { icon: IconName; label?: string }) {
  return (
    <span class="status-marker" role={p.label ? 'img' : undefined} aria-label={p.label} aria-hidden={p.label ? undefined : 'true'} data-tip={p.label}>
      <Icon name={p.icon} />
    </span>
  );
}

export function MarkedStatus(p: { icon: IconName; children: JSX.Element; cls?: string }) {
  return <span class={['status-line', p.cls]}><StatusMarker icon={p.icon} /><span>{p.children}</span></span>;
}
