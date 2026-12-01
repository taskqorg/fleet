import type { EntityCardData, EntityCardRead, EntityCardSource, EntityRef } from '../../../../../src/index.ts';
import { codingTaskExecutor, codingWorkerPath, codingWorkerReadError, definitionFor, libraryPath } from './library/fixture.ts';
import { question, routes } from './context-fixture.ts';
import { offeredQuestionPath, offeredQuestionReadReason, offeredQuestionResult, offeredQuestionTaskFocus } from './results-catalogue/fixture.ts';
import { bookOpenContext, contextPath, entityCardFocusPrefix, taskAccessDenied, taskReadContext } from './routes.ts';

const taskCode = 'T-FLT-8137';
const taskCard: EntityCardData = {
  id: 'pilot-research', kind: 'task', code: taskCode,
  title: question.title.replace('Accept the result of: ', ''),
  projectId: 'FLT', state: 'waiting', facts: [],
};
const questionCard: EntityCardData = {
  id: 'pilot-question', kind: 'question', code: question.code, title: question.title,
  projectId: 'FLT', state: 'open', facts: [{ label: 'Task', type: 'code', value: taskCode }],
};

export function linkedEntityCard(ref: EntityRef, path: string): EntityCardRead | undefined {
  const current = new URL(path, 'https://fleet.invalid');
  const { pathname, searchParams } = current;
  if (ref.kind === 'agent' && pathname === libraryPath('pipelines', codingTaskExecutor.pipeline)
    && (ref.code || ref.id) && (!ref.code || ref.code === codingTaskExecutor.agent)
    && (!ref.id || ref.id === codingTaskExecutor.agent)) {
    const error = codingWorkerReadError(searchParams);
    if (error) return { data: null, error };
    const definition = definitionFor('agent', codingTaskExecutor.agent);
    if (!definition) return { data: null, error: 'This agent definition could not be resolved in this fixture.' };
    return { error: null, data: {
      kind: 'agent', id: definition.id, code: definition.id, title: definition.detail,
      path: '#' + codingWorkerPath, facts: [],
    } };
  }
  const queue = pathname === '/questions/' + question.code && !searchParams.has('case');
  const taskQuestion = pathname === routes.questionTask
    && searchParams.get('pilot') === 'context' && searchParams.get('question') === question.code;
  const offer = offeredQuestionResult;
  if (taskQuestion && ref.kind === 'result' && (ref.code || ref.id)
      && (!ref.code || ref.code === offer.code) && (!ref.id || ref.id === offer.id)) {
    const error = offeredQuestionReadReason(searchParams);
    if (error) return { data: null, error };
    return { error: null, data: {
      kind: 'result', id: offer.id, code: offer.code, title: offer.title, projectId: offer.project, state: offer.state,
      path: '#' + offeredQuestionPath,
      facts: [{ label: 'Owning task', type: 'code', value: offer.owner }],
    } };
  }
  const card = ref.kind === 'task' && (queue || pathname === routes.tasks) ? taskCard
    : ref.kind === 'question' && (queue || taskQuestion) ? questionCard : undefined;
  if (!card || (!ref.code && !ref.id) || (ref.code && ref.code !== card.code) || (ref.id && ref.id !== card.id)) return;
  if (taskAccessDenied(searchParams) || searchParams.get('cardAccess') === 'denied')
    return { data: null, error: 'This linked reference is not visible in this fixture.' };
  if (searchParams.get('role') === 'unavailable' || searchParams.get('cardAccess') === 'unavailable')
    return { data: null, error: 'This linked reference is unavailable in this fixture.' };

  const destination = new URL(contextPath(card.kind === 'task' ? routes.questionTask : routes.question), current);
  for (const [key, value] of new URLSearchParams(taskReadContext(searchParams))) {
    destination.searchParams.set(key, value);
  }
  const pathToOpen = destination.pathname + destination.search;
  current.searchParams.sort();
  destination.searchParams.sort();
  if (current.pathname === destination.pathname && current.search === destination.search)
    return { data: { ...card, alreadyOpen: true }, error: null };
  return { data: { ...card, path: '#' + pathToOpen }, error: null };
}

type CardLaunch = Parameters<NonNullable<EntityCardSource['open']>>[1];

export function openLinkedEntityCard(to: string, launch: CardLaunch, from: string, retainOfferReturn?: () => void) {
  const refName = launch?.anchor.getAttribute('aria-label');
  if (!launch || !refName || linkedEntityCard(launch.ref, from)?.data?.path !== to) return false;
  if (to === '#' + offeredQuestionPath) {
    retainOfferReturn?.();
    bookOpenContext(offeredQuestionPath, offeredQuestionTaskFocus, ['[data-contextual-pilot] [data-pilot-scroll]'],
      { resultsLaunch: { route: from } });
  } else if (launch.ref.kind === 'agent') {
    bookOpenContext(to.slice(1), entityCardFocusPrefix + refName,
      ['[data-library-scroll]', '.split-list', '.cat-tree .vl'], { agentDefinitionFromStep: true });
  } else {
    bookOpenContext(to.slice(1), entityCardFocusPrefix + refName,
      ['.draft-vl .vl', '[data-task-scroll]', '.split-list', '.split-view > .detail']);
  }
  return true;
}
