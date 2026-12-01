import { Icon, type IconName } from '../../../../../src/index.ts';
import { bookGo, bookOpenContext } from './routes.ts';

export function BookLink(p: { to: string; label: string; icon?: IconName; focus?: string; external?: boolean; contextual?: boolean; shellShortcut?: boolean }) {
  return <a class={["btn quiet", { "connected-book-shortcut": !!p.shellShortcut }]}
    aria-label={p.shellShortcut ? p.label : undefined} data-tip={p.shellShortcut ? p.label : undefined} href={p.external ? p.to : '#' + p.to} data-book-focus={p.focus}
    onClick={e => {
      if (p.external || e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      if (p.contextual && p.focus) bookOpenContext(p.to, p.focus);
      else bookGo(p.to, p.focus);
    }}>
    {p.icon && <Icon name={p.icon} />}
    {p.shellShortcut ? <span>{p.label}</span> : p.label}
  </a>;
}
