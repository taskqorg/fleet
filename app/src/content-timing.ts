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
      const frame = requestAnimationFrame(() => {
        const renderedPath = location.pathname;
        const startTime = performance.now();
        // The frame has started rendering this data. A new read can replace it before
        // the next callback, but the first frame still counts.
        requestAnimationFrame(() => {
          performance.clearMarks('fleet:content');
          performance.mark('fleet:content', { startTime, detail: { path: renderedPath, source: restored ? 'mirror' : 'read' } });
        });
      });
      return () => cancelAnimationFrame(frame);
    },
  );
}
