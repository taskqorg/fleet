// Cursor pages behind a live first page (OR-65). Spec: patterns/infinite-list.md.
import { createEffect, createMemo, createSignal, onCleanup, untrack } from 'solid-js';

/** One page of rows and the cursor of the page after it (null: the last page). */
export type Page<R, C> = { rows: R[]; next: C | null };

/** What a list end needs: whether a page is loading, the last error, whether the list is complete, and the two actions. */
export type Pager = {
  /** Rows loaded so far. A change re-checks whether the list end can load another page. */
  readonly size: number;
  readonly loading: boolean;
  readonly error: string | null;
  readonly done: boolean;
  more: () => void;
  retry: () => void;
};

export type Pages<R> = Pager & { readonly rows: R[] };

/**
 * Cursor pages behind a live first page. `first` is the first page as the view already reads it (useOp rereads it on
 * change rows, so new rows arrive at the top); `fetch` reads the page after a cursor. Loaded pages are never read again:
 * a first page reread after older pages loaded merges by key at the top, the first page's version of a row winning.
 * With `range` nothing is lost either when the first page moves on after older pages loaded: its rows are kept as they go,
 * and when so much arrived that it no longer reaches them, the list starts again from the first page.
 * Only one page is in flight; changing `reset` (the filter) or unmounting aborts it and drops the older pages.
 */
export function createPages<R, C>(o: {
  first: () => Page<R, C> | null;
  fetch: (cursor: C, signal: AbortSignal) => Promise<Page<R, C>>;
  key: (row: R) => string;
  reset?: () => unknown;
  canFetch?: () => boolean;
  /**
   * For a list that only grows at the top and is read by number, where the cursor is the number of the last entry a page
   * read: the numbers of the newest and the oldest entry of a row.
   */
  range?: (row: R) => readonly [newest: number, oldest: number];
  /** Rows beyond the first page when its cursor uses an order other than its numeric value. */
  tail?: (first: Page<R, C>, kept: R[]) => R[] | null;
}): Pages<R> {
  // Rows kept since older pages started loading: earlier first pages, then every older page, in order.
  const [kept, setKept] = createSignal<R[]>([], { ownedWrite: true });
  const [next, setNext] = createSignal<C | null | undefined>(undefined, { ownedWrite: true });
  const [loading, setLoading] = createSignal(false, { ownedWrite: true });
  const [error, setError] = createSignal<string | null>(null, { ownedWrite: true });
  const loadedCursors = new Set<C>();
  const preserve = !!(o.range || o.tail);
  // The rows held with `range`, readable before the signal's change is flushed.
  let held: R[] = [];
  const hold = (rows: R[]) => { held = rows; setKept(rows); };
  let flight: AbortController | null = null;
  const stop = () => { flight?.abort(); flight = null; };
  onCleanup(stop);
  // A live refresh can recompute the same key; the memo lets only a changed key clear the pages.
  const filter = createMemo(() => o.reset?.());
  const restart = () => {
    stop();
    loadedCursors.clear();
    hold([]);
    setNext(undefined);
    setLoading(false);
    setError(null);
  };
  createEffect(filter, restart);
  const dedupe = (rows: R[], seen = new Set<string>()) => rows.filter(row => {
    const key = o.key(row);
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
  // The first page over the rows held; null: entries between them were never read.
  const merged = (f: Page<R, C>, k: R[]): R[] | null => {
    if (!preserve) return dedupe([...f.rows, ...k]);
    if (f.next === null) return f.rows;
    if (o.tail) {
      const tail = o.tail(f, k);
      return tail === null ? null : dedupe([...f.rows, ...tail]);
    }
    const from = Number(f.next); // the page read every entry from this number on, so what it covers it also shows
    return o.range!(k[0])[0] < from ? null : dedupe([...f.rows, ...k.filter(row => o.range!(row)[1] < from)]);
  };
  // A reread first page wins by key; a row it no longer holds stays from the pages read before (it may only have moved
  // down when new rows arrived), so nothing the person saw jumps away while they scroll.
  const rows = createMemo(() => {
    const f = o.first();
    if (!f) return [];
    const k = kept();
    return k.length ? merged(f, k) ?? f.rows : f.rows;
  });
  createEffect(o.first, f => {
    if (!preserve || !f || !held.length) return;
    const rows = merged(f, held);
    if (rows) hold(rows); else restart();
  });
  // Until an older page loads, the cursor is the live first page's.
  const cursor = createMemo(() => next() !== undefined ? next()! : o.first()?.next ?? null);
  const more = () => {
    if (flight || untrack(error) || !untrack(o.first) || (o.canFetch && !untrack(o.canFetch))) return;
    const c = untrack(cursor);
    if (c === null) return;
    const ctl = new AbortController();
    flight = ctl;
    if (preserve && !held.length) { hold(untrack(rows)); setNext(() => c); } // the first page may move on while the older one is read
    setLoading(true);
    o.fetch(c, ctl.signal).then(
      page => {
        if (flight !== ctl) return;
        flight = null;
        const seen = new Set<string>();
        const previous = dedupe(preserve ? held : [...untrack(rows), ...untrack(kept)], seen);
        const added = dedupe(page.rows, seen);
        loadedCursors.add(c);
        const stalled = added.length === 0 || (page.next !== null && loadedCursors.has(page.next));
        hold([...previous, ...added]);
        setNext(() => stalled ? null : page.next);
        setLoading(false);
      },
      (e: unknown) => {
        if (flight !== ctl) return;
        flight = null;
        setLoading(false);
        if (!ctl.signal.aborted) setError(e instanceof Error ? e.message : String(e));
      },
    );
  };
  return {
    get rows() { return rows(); },
    get size() { return rows().length; },
    get loading() { return loading(); },
    get error() { return error(); },
    get done() { return !!o.first() && cursor() === null; },
    more,
    retry: () => { setError(null); more(); },
  };
}
