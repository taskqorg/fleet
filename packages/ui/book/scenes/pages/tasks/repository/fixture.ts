import type { TaskRepository } from './repository.tsx';

export const listPath = '/tasks/repository-list';
export const title = 'Import DAM assets';
export const cases = {
  '/tasks/repository-named': { code: 'T-REPO-1', repository: { id: 'main', slug: 'example/lbg', defaulted: false } },
  '/tasks/repository-default': { code: 'T-REPO-2', repository: { id: 'kvs', slug: 'example/lbg-kvs', defaulted: true } },
  '/tasks/repository-baseline': { code: 'T-REPO-1', repository: undefined },
} satisfies Record<string, { code: string; repository?: TaskRepository }>;

export const sourceRows: { title: string; path?: string }[] = [
  ...Array.from({ length: 17 }, (_, index) => ({
    title: ['Review source records', 'Check scheduled imports', 'Reconcile imported asset metadata'][index % 3],
  })),
  { title, path: '/tasks/repository-named' },
  { title: 'Review imported assets', path: '/tasks/repository-default' },
  { title: 'Confirm the next import window' },
];
