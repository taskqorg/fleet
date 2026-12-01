import { createContext, Show, useContext, type Accessor } from 'solid-js';
import { Portal, type JSX } from '@solidjs/web';

export const BookToolsTarget = createContext<Accessor<HTMLElement | undefined>>(() => undefined);

/** Fixture controls mount in the book's accessory shelf, alongside the product shell. */
export function BookOnly(p: { children: JSX.Element }) {
  const target = useContext(BookToolsTarget);
  return <Show when={target()} keyed>{mount => <Portal mount={mount}>{p.children}</Portal>}</Show>;
}
