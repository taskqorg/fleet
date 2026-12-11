import { createEffect, useContext } from 'solid-js';
import { pathname, RouteFrameContext } from './router.ts';
import type { OpRead } from './store.ts';

// Mark the visible inbox surface after its data has had a frame to render.
export function markContent(path: string, read: Pick<OpRead<unknown>, 'data' | 'restored'>, ready = () => true) {
  const route = useContext(RouteFrameContext);
  createEffect(
    () => ({
      active: (route ? route.active() && route.frame.url.value.split('?')[0] === path : pathname() === path) && ready(),
      data: read.data,
      restored: read.restored,
    }),
    ({ active, data, restored }) => {
      if (!active || data == null) return;
      let next = 0;
      const frame = requestAnimationFrame(() => {
        next = requestAnimationFrame(() => {
          performance.clearMarks('fleet:content');
          performance.mark('fleet:content', { detail: { path: location.pathname, source: restored ? 'mirror' : 'read' } });
        });
      });
      return () => { cancelAnimationFrame(frame); cancelAnimationFrame(next); };
    },
  );
}
