import { createSignal, Show } from 'solid-js';
import { Button, CostFigures, DetailHead, DetailSection, Empty, KvRow, ROW2, VirtualList } from '../../../../../../src/index.ts';
import { bookCloseContext, bookOpenContext, isLiveEntry } from '../routes.ts';
import { WorkAnalysisSource, analysisParent, analysisSelectionFocus } from '../lab/work-analysis.tsx';
import { profiles, resourcePages, type ResourceCategory, type ResourceScope } from './project-evidence.ts';

const listRegion = '[data-setup-resource-list] .vl';
const setupRegion = '[data-setup-reader]';
const categoryTitle = { tools: 'Tools', costs: 'Costs' };
const toolFocus = (scope: ResourceScope, key: string) => 'setup-tool:' + scope + ':' + key;

export function viewPath(path: string, category?: ResourceCategory, tool?: string) {
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  if (category) params.set('resources', category); else params.delete('resources');
  if (tool) params.set('tool', tool); else params.delete('tool');
  return base + (params.size ? '?' + params.toString() : '');
}

export function ProjectResourcesLauncher(p: { path: string; scope: ResourceScope }) {
  const open = (category: ResourceCategory) => bookOpenContext(viewPath(p.path, category),
    'setup-resources:' + p.scope + ':' + category, [setupRegion]);
  return <DetailSection title="Project resources">
    <div class="answers">
      <span data-book-focus={'setup-resources:' + p.scope + ':tools'}>
        <Button label={'Tools · ' + profiles[p.scope].availableTools} icon="terminal" onClick={() => open('tools')} />
      </span>
      <span data-book-focus={'setup-resources:' + p.scope + ':costs'}>
        <Button label="Costs" icon="chart-no-axes-column" onClick={() => open('costs')} />
      </span>
    </div>
  </DetailSection>;
}

export function ProjectResourcePane(p: { path: string; scope: ResourceScope; category: ResourceCategory; tool: string | null }) {
  const pages = resourcePages(p.scope);
  const base = viewPath(p.path, p.category);
  const saved = history.state?.configureResources;
  const [continued, setContinued] = createSignal(isLiveEntry() && saved?.path === base && saved.version === pages[0].version);
  const rows = () => continued() ? pages.flatMap(page => page.rows) : pages[0].rows;
  const current = () => p.tool ? pages.flatMap(page => page.rows).find(item => item.key === p.tool) : undefined;
  const analysis = () => !p.tool && p.scope === 'ARC' && p.category === 'costs';
  const close = () => {
    const parent = analysis() ? analysisParent(p.path) : undefined;
    if (parent) return bookCloseContext(parent, analysisSelectionFocus);
    bookCloseContext(p.tool ? base : viewPath(p.path));
  };
  const next = () => {
    if (continued() || pages[0].nextCursor !== pages[1].previousCursor || pages[0].version !== pages[1].version) return;
    setContinued(true);
    history.replaceState({ ...(isLiveEntry() ? history.state : {}), bookInstance: performance.timeOrigin,
      configureResources: { path: base, version: pages[0].version } }, '');
  };
  return <article class="detail" data-scene="DB-PROJECT-RESOURCE-DRILLDOWN" data-resource-scope={p.scope} data-resource-category={p.category}
    data-work-analysis-resources={analysis() ? '' : undefined}>
    <DetailHead title={p.tool ? current()?.name ?? 'Tool unavailable' : categoryTitle[p.category]}
      crumb={profiles[p.scope].project} closeLabel="Close resources" onClose={close} />
    <Show when={p.tool} fallback={
      <Show when={p.category === 'tools'} fallback={<>
        <DetailSection title="Cost basis">
          <KvRow label="Subscription estimate"
            value={<CostFigures cost={[{ value: 12.5, currency: 'USD', basis: 'subscription' }]} />}
            meta={'Sample amount · ' + profiles[p.scope].observedPrices + ' price observations in readback'} />
          <KvRow label="Amount unavailable" value="Unknown" meta="No observed price for this basis" />
        </DetailSection>
        <Show when={analysis()}><WorkAnalysisSource path={p.path} /></Show>
      </>}>
        <DetailSection title="Tool usage">
          <p class="muted">{rows().length} sample rows · {profiles[p.scope].availableTools} in the {profiles[p.scope].witness} source read</p>
          <div data-setup-resource-list data-resource-version={pages[0].version} data-loaded-pages={continued() ? 2 : 1}
            data-next-cursor={continued() ? '' : pages[0].nextCursor} data-loaded-cursor={continued() ? pages[1].previousCursor : ''}>
            <VirtualList items={rows()} getKey={item => item.key} rowHeight={ROW2} follow="top" label="Project tools"
              columns="minmax(0,1fr) auto" onEnd={continued() ? undefined : next} render={item => <>
                <span data-book-focus={toolFocus(p.scope, item.key)}>
                  <Button label={item.name} rowLink kind="quiet"
                    onClick={() => bookOpenContext(viewPath(base, 'tools', item.key), toolFocus(p.scope, item.key), [listRegion])} />
                </span>
                <span class="num">{item.calls} · {item.errors} failed</span>
              </>} />
          </div>
        </DetailSection>
      </Show>
    }>
      <Show when={current()} fallback={<Empty text="No aggregate row in this scope." />}>
        {item => <DetailSection title="Tool aggregate">
          <KvRow label="Connection" value={item().connection ?? 'No connection recorded'} />
          <KvRow label="Calls" value={item().calls} />
          <KvRow label="Errors" value={item().errors} />
          <KvRow label="Source execution" value="Unavailable in the aggregate" />
        </DetailSection>}
      </Show>
    </Show>
  </article>;
}
