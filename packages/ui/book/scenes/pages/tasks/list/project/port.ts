import { createMemo } from 'solid-js';
import type { Ops } from '../../../../../../src/index.ts';
import { projectFacetFixture } from './data.ts';
import { harborColor, projectId } from './model.ts';
import { archiveId, fleetId, fixtureRole } from './paths.ts';
import { readBookPath } from '../routes.ts';
import { useSearch } from './navigation.ts';

export const harbor = { id: projectId, code: 'TST', name: 'Harbor', description: 'Delivery receipts',
  color: harborColor, settings: { repos: [{ id: 'harbor', remote: 'https://provider.example.invalid/example/harbor', forge: 'github', defaultBranch: 'main' }],
    environments: [{ repo: 'harbor', hostId: 'fixture-linux' }] } };
const fixtures = [harbor];
const projectCodes = new Map([[projectId, 'TST'], [archiveId, 'ARC'], [fleetId, 'FLT']]);
export const projectSegment = (id: string) => projectCodes.get(id) ?? id;

export function toTarget(path: string) {
  const url = new URL(path, 'https://fleet-design.invalid');
  const q = url.searchParams;
  const [_, section, id, ...rest] = url.pathname.split('/');
  if (section === 'projects' && id) {
    const code = projectSegment(decodeURIComponent(id));
    const facet = q.get('facet');
    const pipeline = q.get('pipeline');
    if (facet) q.delete('facet');
    if (pipeline) q.delete('pipeline');
    url.pathname = ['/projects', code, ...(facet ? [facet] : rest), ...(pipeline ? [pipeline] : [])].join('/');
  }
  if (section === 'tasks' || section === 'results' || section === 'delivery') {
    const pid = q.get('project');
    if (pid && projectCodes.has(pid)) {
      url.pathname = '/projects/' + projectSegment(pid) + '/' + section + (id ? '/' + id : '');
      q.delete('project');
    }
  }
  const current = new URL(readBookPath(), url.origin);
  if (current.searchParams.get('role') === 'reader' && /^\/projects(?:[/?]|$)/.test(url.pathname)) {
    if (!q.has('role')) q.set('role', 'reader');
    if (/^\/projects\/TST\/(?:setup|delivery|tasks|results)(?:\/|$)/.test(url.pathname) && !q.has('case')) q.set('case', 'readonly');
  }
  return url.pathname + url.search;
}

type Name = keyof Ops;
type Request<K extends Name> = Ops[K]['request'];
const opts = (query: URLSearchParams) => ({ role: fixtureRole(query), state: query.get('fixture'), fixtures });

export function useOp<K extends Name>(name: K, request: Request<K> | (() => Request<K> | null), _options?: { quiet?: number }) {
  const search = useSearch();
  const result = createMemo(() => {
    const body = typeof request === 'function' ? request() : request;
    if (!body) return undefined;
    return projectFacetFixture(name, body as Record<string, unknown>, opts(new URLSearchParams(search())));
  });
  return {
    get data() { const r = result(); return r && (r.status ?? 200) < 400 ? r.data as Ops[K]['reply'] : undefined; },
    get status() { return result()?.status; },
    get error() { const r = result(); return r && (r.status ?? 200) >= 400 ? (r.data as { message: string }).message : undefined; },
    reload() {},
  };
}
export const useView = useOp;

export async function op<K extends Name>(name: K, request: Request<K> | Record<string, unknown>): Promise<Ops[K]['reply']> {
  const result = projectFacetFixture(name, request as Record<string, unknown>, opts(new URLSearchParams(readBookPath().split('?')[1])));
  if (!result) throw new Error('This operation is outside the Project fixture.');
  if ((result.status ?? 200) >= 400) throw new Error((result.data as { message: string }).message);
  return result.data as Ops[K]['reply'];
}

export const idOf = (p: { repo?: string | null; number: number }) => (p.repo ?? '').replaceAll('/', '~') + '~' + p.number;
export const CHIP_STAGE = { pr_open: 'pr_open', pr_ci: 'checks', mq_wait: 'merging', mq_ci: 'merging',
  pr_failed: 'checks_failed', mq_failed: 'checks_failed', releasing: 'deploying', installing: 'deploying',
  installed: 'merged', merged: 'merged' } as const;
