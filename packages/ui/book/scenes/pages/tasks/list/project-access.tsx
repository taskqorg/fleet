import { Show } from 'solid-js';
import { AgeChip, DetailSection, Empty, KvRow, ReflowRow, ReflowTable, StateBadge, exact } from '../../../../../src/index.ts';
import { NOW } from '../../../../clock.ts';
import { bookCloseContext, bookOpenContext } from './routes.ts';

const setup = '/projects/ARC/setup';
const sample = {
  key: 'fixture-file-read',
  name: 'Sample ARC file grant',
  kind: 'Files',
  pathCount: 1,
  level: 'Read',
  owner: 'ARC project',
  server: 'Sample file server',
  serverOwner: 'Sample infrastructure team',
  state: 'ready',
  probe: { result: 'Read ok, write refused', at: NOW - 79 * 60 * 60_000 },
} as const;
const grantPath = setup + '?grant=' + sample.key;
const rowFocus = (surface: 'system' | 'setup') => 'project-grant-' + surface;

function read(path: string) {
  const params = new URL(path, 'https://fleet.invalid').searchParams;
  const states = ['grantAccess', 'case', 'fixture'].flatMap(key => params.getAll(key));
  if (states.includes('denied')) return { message: 'Project grants are denied in this fixture.' };
  if (states.includes('unavailable')) return { message: 'The project grant record is unavailable in this fixture.' };
  if (states.includes('empty')) return { message: 'Nothing granted yet.' };
  if (params.has('grant') && params.get('grant') !== sample.key) return { message: 'The project grant record is unavailable in this fixture.' };
  return { record: sample };
}

export function closeProjectGrant(path: string) {
  const params = new URL(path, 'https://fleet.invalid').searchParams;
  params.delete('grant');
  bookCloseContext(setup + (params.size ? '?' + params : ''), read(path).record ? rowFocus('setup') : undefined);
}

export function ProjectAccess(p: { path: string; surface: 'system' | 'setup' }) {
  const result = () => read(p.path);
  const region = () => p.surface === 'system' ? '[data-system-pane]' : '[data-setup-reader]';
  return <div class="stack" data-ui="project-access">
    <Show when={result().record} fallback={<Empty text={result().message!} />}>{grant =>
      <div data-book-focus={rowFocus(p.surface)}>
        <ReflowTable label="Project grants" head={['Resource', 'Configured level', 'Grant state', 'Historical probe', 'When']}
          cols="minmax(12rem, 1fr) auto auto minmax(8rem, 1fr) auto">
          <ReflowRow name={grant().name} onOpen={() => bookOpenContext(grantPath, rowFocus(p.surface), [region()])}
            cells={[
              { part: 'meta', el: grant().level },
              { part: 'state', el: <StateBadge family="accessGrant" state={grant().state} reason="Recorded" /> },
              { part: 'meta', el: grant().probe.result },
              { part: 'time', el: <AgeChip t={grant().probe.at} /> },
            ]} />
        </ReflowTable>
      </div>
    }</Show>
  </div>;
}

export function ProjectGrantDetail(p: { path: string }) {
  const result = () => read(p.path);
  return <article class="detail" aria-label="Project grant detail" data-project-grant-detail>
    <Show when={result().record} fallback={<DetailSection title="Project grant"><Empty text={result().message!} /></DetailSection>}>{grant =>
      <>
        <DetailSection title={grant().name}>
          <p class="muted">Synthetic record · Read-only preview</p>
          <KvRow label="Grant owner" value={grant().owner} />
          <KvRow label="Hosting server" value={grant().server} />
          <KvRow label="Server owner" value={grant().serverOwner} />
          <KvRow label="Configured scope" value={grant().kind + ' · ' + grant().pathCount + ' sample path · ' + grant().level} />
          <KvRow label="Recorded state" value={<StateBadge family="accessGrant" state={grant().state} />} />
        </DetailSection>
        <DetailSection title="Access evidence">
          <KvRow label="Current effective access" value="Unknown" meta="No current probe" />
          <KvRow label="Historical probe" value={grant().probe.result} />
          <KvRow label="Observed at" value={<time datetime={new Date(grant().probe.at).toISOString()}>{exact(grant().probe.at)}</time>} />
        </DetailSection>
      </>
    }</Show>
  </article>;
}
