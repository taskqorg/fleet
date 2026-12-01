import { bookGo, bookOpenContext } from '../routes.ts';

export function ConfigureLink(p: { to: string; label: string; focus?: string; contextual?: boolean; onFollow?: () => void }) {
  const focus = () => p.focus ?? 'configure:' + p.to;
  return <a href={'#' + p.to} data-book-focus={focus()} onClick={event => {
    if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    if (p.onFollow) p.onFollow();
    else if (p.contextual) bookOpenContext(p.to, focus(), ['[data-configure]']);
    else bookGo(p.to, focus());
  }}>{p.label}</a>;
}
