import { Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { DetailHead, ProjectTile, TabBar } from '../../../../../src/index.ts';
import { bookGo } from './routes.ts';

export const facets = [
  { id: 'overview', label: 'Overview' },
  { id: 'tasks', label: 'Tasks' },
  { id: 'pipelines', label: 'Pipelines' },
  { id: 'results', label: 'Results' },
  { id: 'delivery', label: 'Delivery' },
  { id: 'setup', label: 'Setup' },
  { id: 'history', label: 'History' },
] as const;

export type ProjectFacet = typeof facets[number]['id'];

export function ProjectFrame(p: {
  name: string; code: string; color?: string; aside?: string; facet: ProjectFacet;
  actions?: JSX.Element; state?: JSX.Element; focus?: string; contained?: boolean;
  path: (facet: ProjectFacet) => string; onChange?: (path: string) => void; onClose: () => void; children: JSX.Element;
}) {
  const tabs = () => <TabBar cls={p.contained ? 'detail-tabs pw-tabs' : 'detail-tabs'} label="Project facets" tabs={facets} value={p.facet}
        onChange={id => {
          if (id === p.facet) return;
          const target = p.path(id as ProjectFacet);
          if (p.onChange) p.onChange(target);
          else bookGo(target, p.focus);
        }} />;
  return <section class={p.contained ? 'pwork' : undefined} data-ui="project-work" aria-label={p.name}>
    <DetailHead title={p.name} aside={p.aside} onClose={p.onClose} actions={p.actions} state={p.state}
      lead={<ProjectTile code={p.code} color={p.color} size="lg" label={p.code} />} />
    <Show when={p.focus} fallback={tabs()}>
      <div data-book-focus={p.focus}>{tabs()}</div>
    </Show>
    <div class={p.contained ? 'pw-facet' : undefined} role="tabpanel"
      aria-label={facets.find(item => item.id === p.facet)?.label}>{p.children}</div>
  </section>;
}
