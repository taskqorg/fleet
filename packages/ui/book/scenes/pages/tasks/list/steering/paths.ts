import { caseNames, type Case } from './model.ts';
export const sourceCode = 'C-FLT-8228';
export const targetCode = 'C-FLT-8229';
export const linkedTask = 'T-FLT-8230';
export const relatedTask = 'T-FLT-8231';
export const sourceTitle = 'Review conversation handoff';
export const targetTitle = 'Review transferred intent';
export const relatedTitle = 'Compare the mobile layout';
const base = (code: string) => '/conversations/' + code;
const queryOf = (path: string) => new URLSearchParams(path.split('?')[1]);
const known = (value: string | null): Case | undefined => caseNames.find(x => x === value);
export type Layout = 'full' | 'compact';

export function addressFor(name: Case, layout: Layout = 'full', target = false, origin?: Case) {
  const q = new URLSearchParams();
  if (name !== 'stack') q.set('preview', name);
  if (layout === 'compact') q.set('layout', layout);
  if (target && origin) q.set('origin', origin);
  return base(target ? targetCode : sourceCode) + (q.size ? '?' + q : '');
}
export function scopeFor(path: string) {
  const [page] = path.split('?');
  if (page !== base(sourceCode) && page !== base(targetCode)) return;
  const q = queryOf(path);
  const copy = page === base(targetCode);
  return { code: copy ? targetCode : sourceCode, copy, name: (copy ? 'handoff' : known(q.get('preview')) ?? 'stack') as Case,
    origin: known(q.get('origin')) ?? 'handoff', layout: q.get('layout') === 'compact' ? 'compact' as const : 'full' as const };
}
export function taskAddress(code: string, name: Case = 'stack', layout: Layout = 'full') {
  const q = new URLSearchParams({ tab: 'history' });
  if (name !== 'stack') q.set('preview', name);
  if (layout === 'compact') q.set('layout', layout);
  return '/projects/FLT/tasks/' + code + '?' + q;
}
export function taskScopeFor(path: string) {
  const code = path.split('?')[0].split('/').at(-1);
  if ((code !== linkedTask && code !== relatedTask) || path.split('?')[0] !== '/projects/FLT/tasks/' + code) return;
  const q = queryOf(path);
  return { code, related: code === relatedTask, name: known(q.get('preview')) ?? 'stack' as Case,
    layout: q.get('layout') === 'compact' ? 'compact' as const : 'full' as const,
    tab: q.get('tab') ?? 'history' };
}
export const steeringEntries = [
  { label: 'Work controls · full stack', path: addressFor('stack') },
  { label: 'Work controls · compact review', path: addressFor('stack', 'compact') },
  { label: 'Work controls · linked Task', path: taskAddress(linkedTask) },
  { label: 'Work controls · related Task', path: taskAddress(relatedTask) },
];
