import { matchSearch, type SpotlightItem, type SpotlightProvider } from '../../../../../src/index.ts';
import { identity, lookupConversation, scenarioPaths } from './conversation/lifecycle-fixture.ts';
import { canonical, resultPath, rows } from './results-catalogue/fixture.ts';
import { botsCatalogue } from './bot-entry/paths.ts';
import { bookOpenSearch } from './routes.ts';
import { taskPage } from './task-fixture.ts';

// Only references already owned by connected scenes. The palette does not query Fleet.
const task = taskPage.find(row => row.code === 'T-FLT-8148')!;
const conversation = lookupConversation(identity.failed)!;
const result = rows.find(row => row.code === canonical)!;

function provider(id: string, label: string, path: string, item: Omit<SpotlightItem, 'key' | 'run'>): SpotlightProvider {
  return {
    id, label,
    find: query => matchSearch(query, item.code + ' ' + item.label, { project: item.sub, state: item.state?.state })
      ? [{ ...item, key: id + ':' + item.code, run: () => bookOpenSearch(path) }]
      : [],
  };
}

export const shellSearchProviders = [
  { id: 'pages', label: 'Pages', find: (query: string) => matchSearch(query, 'Bots')
    ? [{ key: 'sub:bots', icon: 'bot', label: 'Bots', run: () => bookOpenSearch(botsCatalogue) }]
    : [] } satisfies SpotlightProvider,
  provider('task', 'Tasks', '/projects/' + task.project + '/tasks/' + task.code, {
    icon: 'list', code: task.code, label: task.title, sub: task.project,
    state: { family: 'task', state: task.state },
  }),
  provider('conversation', 'Conversations', scenarioPaths.failed, {
    icon: 'messages-square', code: conversation.code, label: conversation.title, sub: 'FLT',
    state: { family: 'session', state: conversation.state },
  }),
  provider('result', 'Results', resultPath(result), {
    icon: 'file-text', code: result.code, label: result.title, sub: result.project,
    state: { family: 'artifact', state: result.state },
  }),
];
