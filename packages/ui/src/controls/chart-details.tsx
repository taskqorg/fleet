import { onSettled, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Button, popoverAttr, type PopoverElement } from './primitives.tsx';

export function ChartDetails(p: {
  anchor: HTMLElement;
  returnTo?: HTMLElement;
  label: string;
  close: () => void;
  move?: (by: number) => void;
  before?: boolean;
  after?: boolean;
  children: JSX.Element;
}) {
  let card!: HTMLDivElement;
  const dismiss = () => {
    p.close();
    const target = p.returnTo?.isConnected ? p.returnTo : p.anchor;
    if (target.isConnected) target.focus({ preventScroll: true });
  };
  onSettled(() => {
    const element = card as PopoverElement;
    const place = () => {
      const anchor = p.anchor.getBoundingClientRect(), bounds = element.getBoundingClientRect();
      const left = anchor.left + (anchor.width - bounds.width) / 2;
      const top = anchor.bottom + bounds.height + 8 <= innerHeight ? anchor.bottom + 8 : anchor.top - bounds.height - 8;
      element.style.setProperty('--cx', Math.max(8, Math.min(innerWidth - bounds.width - 8, left)) + 'px');
      element.style.setProperty('--cy', Math.max(8, Math.min(innerHeight - bounds.height - 8, top)) + 'px');
    };
    const toggle = () => { if (!element.matches(':popover-open')) p.close(); };
    element.addEventListener('toggle', toggle);
    element.showPopover({ source: p.returnTo ?? p.anchor });
    place();
    element.querySelector<HTMLButtonElement>('.cd-close')?.focus({ preventScroll: true });
    const size = new ResizeObserver(place);
    size.observe(element);
    window.addEventListener('resize', place);
    return () => {
      size.disconnect();
      window.removeEventListener('resize', place);
      element.removeEventListener('toggle', toggle);
      if (element.matches(':popover-open')) element.hidePopover();
    };
  });
  return <div ref={card} {...popoverAttr('auto')} class="chart-details" role="dialog" aria-label={p.label}
    onKeyDown={event => {
      if (event.key === 'Escape') {
        event.preventDefault();
        event.stopPropagation();
        dismiss();
      }
      if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
        event.preventDefault();
        p.move?.(event.key === 'ArrowLeft' ? -1 : 1);
      }
    }}>
    <div class="cd-head"><strong>{p.label}</strong>
      <Show when={p.move}>
        <Button label="Previous" icon="arrow-left" iconOnly kind="quiet" disabledReason={p.before ? undefined : 'First'} onClick={() => p.move?.(-1)} />
        <Button label="Next" icon="arrow-right" iconOnly kind="quiet" disabledReason={p.after ? undefined : 'Last'} onClick={() => p.move?.(1)} />
      </Show>
      <Button cls="cd-close" label="Close" icon="x" iconOnly kind="quiet" onClick={dismiss} />
    </div>
    {p.children}
  </div>;
}
