// Retained panes keep DOM state in memory. History also keeps a locator and scroll offsets
// so a source rebuilt after reload or Forward can return to the same visible row.
const paneSelector = '.work-route:not([inert])';
const scrollerSelector = '.vl, .split-list, .detail, .work-idle, .side-body, .limits, .runners';
const scrollers = (pane: HTMLElement) => [pane, ...pane.querySelectorAll<HTMLElement>(scrollerSelector)];

export type PaneSnapshot = {
  panes: { index: number; top: number; kind: string }[];
  focus?: string;
  focusFallback?: string[];
  selected?: string;
  menu?: string;
  spotlight?: boolean;
};

export function capturePane(opener?: HTMLElement, selected?: string): PaneSnapshot | undefined {
  const pane = document.querySelector<HTMLElement>(paneSelector);
  if (!pane) return;
  const panes = scrollers(pane).map((el, index) => ({ index, top: el.scrollTop, kind: el.className }));
  const row = opener?.closest<HTMLElement>('[data-key]'), label = opener?.getAttribute('aria-label');
  const key = row?.dataset.key;
  const rowSelector = key ? `[data-key="${CSS.escape(key)}"]` : '';
  const returnKey = opener?.dataset.returnKey;
  const treeKey = opener?.dataset.treeKey;
  const menu = opener?.closest<HTMLElement>('.tab-menu [data-workspace]')?.dataset.workspace;
  let focus: string | undefined;
  if (rowSelector && opener?.classList.contains('row-link')) focus = rowSelector + ' .row-link';
  else if (rowSelector && opener?.classList.contains('row-spend')) focus = rowSelector + ' .row-spend';
  else if (returnKey) focus = `${rowSelector ? rowSelector + ' ' : ''}[data-return-key="${CSS.escape(returnKey)}"]`;
  else if (treeKey) focus = `[data-tree-key="${CSS.escape(treeKey)}"]`;
  else if (label && opener) focus = `${rowSelector ? rowSelector + " " : ""}${opener.tagName.toLowerCase()}[aria-label="${CSS.escape(label)}"]`;
  else if (opener instanceof HTMLAnchorElement && opener.getAttribute('href'))
    focus = `${rowSelector ? rowSelector + ' ' : ''}a[href="${CSS.escape(opener.getAttribute('href')!)}"]`;
  if (menu) focus = `[data-workspace="${CSS.escape(menu)}"]`;
  const spotlight = !!opener?.closest('.spotlight');
  const focusFallback = opener?.closest('[data-daily-summary]')
    ? ['[data-daily-summary] .daily-summary-actions a', '[data-daily-summary] .daily-summary-more', '[data-daily-summary] h2']
    : undefined;
  return { panes, focus: spotlight ? undefined : focus, focusFallback: spotlight ? undefined : focusFallback, menu, spotlight, selected: selected ?? (rowSelector && opener?.classList.contains('row-link') ? key : undefined) };
}

export function restorePane(pane: HTMLElement, snapshot: PaneSnapshot, opener?: HTMLElement): () => void {
  let left = [...snapshot.panes], focus = snapshot.focus, focusFallback = snapshot.focusFallback, original = snapshot.menu || snapshot.spotlight ? undefined : opener;
  if (snapshot.spotlight) document.querySelector<HTMLButtonElement>('.shell-search')?.click();
  const bottom = snapshot.menu ? document.querySelector<HTMLElement>('.bottom-bar') : undefined;
  const more = bottom?.querySelector<HTMLButtonElement>('.tab-more');
  const stop = () => {
    observer.disconnect();
    for (const event of ['pointerdown', 'keydown', 'wheel']) removeEventListener(event, stop, true);
  };
  const apply = () => {
    const all = scrollers(pane);
    left = left.filter(({ index, top, kind }) => {
      const el = all[index];
      if (!el || el.className !== kind || el.scrollHeight - el.clientHeight < top) return true;
      el.scrollTop = top;
      return false;
    });
    if (focus || original) {
      if (more?.getClientRects().length && more.getAttribute('aria-expanded') === 'false') more.click();
      let target = original?.isConnected && original !== document.body && original.getClientRects().length ? original : undefined;
      if (!target && focus) {
        target = pane.querySelector<HTMLElement>(focus) ?? document.querySelector<HTMLElement>('.shell-h ' + focus)
          ?? [...document.querySelectorAll<HTMLElement>('.rail ' + focus + ', .bottom-bar ' + focus)].find(el => el.getClientRects().length > 0)
          ?? undefined;
        if (!target && snapshot.menu && !more?.getClientRects().length)
          target = document.querySelector<HTMLElement>(`.rail [data-id="${CSS.escape(snapshot.menu)}"] a, .rail a[href="#/${CSS.escape(snapshot.menu)}"]`) ?? undefined;
        if (!target && focusFallback) {
          for (const sel of focusFallback) {
            const el = pane.querySelector<HTMLElement>(sel);
            if (el?.getClientRects().length) { target = el; break; }
          }
        }
      }
      if (target?.getClientRects().length) {
        target.focus({ preventScroll: true });
        if (document.activeElement === target) { focus = undefined; focusFallback = undefined; original = undefined; }
      }
      if (!original?.isConnected) original = undefined;
    }
    if (!left.length && !focus && !original) stop();
  };
  const observer = new MutationObserver(apply);
  observer.observe(pane, { childList: true, subtree: true });
  if (bottom) observer.observe(bottom, { childList: true, subtree: true });
  for (const event of ['pointerdown', 'keydown', 'wheel']) addEventListener(event, stop, { capture: true, passive: true });
  apply();
  return stop;
}
