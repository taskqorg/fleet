import { createEffect, createSignal, untrack } from 'solid-js';
import type { Pager } from './infinite.tsx';

const automaticLimit = 2;

export function createListEnd(pages: () => Pager) {
  const [near, setNear] = createSignal(false, { ownedWrite: true });
  const [automatic, setAutomatic] = createSignal(0, { ownedWrite: true });
  const [manual, setManual] = createSignal(false, { ownedWrite: true });
  const capped = () => automatic() >= automaticLimit;
  const ready = () => !pages().loading && !pages().error && !pages().done;

  createEffect(() => [near(), pages().size, ready()] as const, ([intersecting, , canLoad]) => {
    if (!intersecting || !canLoad || untrack(capped)) return;
    setAutomatic(count => count + 1);
    pages().more();
  });

  return {
    intersect(intersecting: boolean) {
      if (!intersecting) {
        setAutomatic(0);
        setManual(false);
      }
      setNear(intersecting);
    },
    showMore: () => !pages().error && !pages().done && (manual() || (capped() && !pages().loading)),
    loadMore() {
      if (!ready()) return;
      // Keep the button mounted during the renewed burst so keyboard focus can stay on it.
      setManual(true);
      setAutomatic(0);
      pages().more();
    },
  };
}
