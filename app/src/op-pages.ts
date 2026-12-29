// Cursor pages of one operation (OR-65): the first page is an ordinary live read (useOp rereads it on change rows, so new
// rows arrive at the top); older pages are read once each through createPages, one in flight, aborted on unmount.
import { op, OpError, readAccessLost, type Ops } from './api.ts';
import { useOp, canonical, denyGitlabJobList, readResyncEpoch, type OpOptions, type OpRead } from './store.ts';
import { createPages, type Page, type Pages } from '../../packages/ui/src/index.ts';
import type { OpName } from './api.ts';

type Req<K extends OpName> = Ops[K]['request'];
type Rep<K extends OpName> = Ops[K]['reply'];

export function useOpPages<K extends OpName, R, C>(name: K, request: () => Req<K> | null, o: {
  page: (reply: Rep<K>) => Page<R, C>;
  /** The request fields that ask for the page after a cursor. */
  after: (cursor: C, first: Rep<K> | null) => Partial<Req<K>>;
  key: (row: R) => string;
  /** createPages: the entry numbers a row covers, for a list that only grows at the top. */
  range?: (row: R) => readonly [newest: number, oldest: number];
  tail?: (page: Page<R, C>, kept: R[]) => R[] | null;
  opts?: OpOptions;
}): { pages: Pages<R>; first: OpRead<Rep<K>> } {
  const first = useOp(name, request, o.opts);
  const pages = createPages<R, C>({
    first: () => (first.data ? o.page(first.data) : null),
    fetch: async (cursor, signal) => {
      const scope = request()!;
      try {
        return o.page(await op(name, { ...scope, ...o.after(cursor, first.data) } as Req<K>, { signal }));
      } catch (error) {
        if (name === 'gitlab_ci_jobs' && !signal.aborted && error instanceof OpError && readAccessLost(error.status)) {
          denyGitlabJobList(scope as Req<'gitlab_ci_jobs'>, error.status);
        }
        throw error;
      }
    },
    key: o.key,
    range: o.range,
    tail: o.tail,
    canFetch: name === 'bot_runs' ? () => !first.stale && !first.error && first.state === 'current' : undefined,
    reset: () => {
      const r = request();
      if (r === null || name === 'gitlab_ci_jobs' && !first.data) return null;
      const key = canonical(r);
      return name === 'bot_runs' ? key + ':' + readResyncEpoch.value : key;
    },
  });
  return { pages, first };
}
