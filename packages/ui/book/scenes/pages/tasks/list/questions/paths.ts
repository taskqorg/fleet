export const questionsQueue = '/questions?case=24';
export const retryRecoveryPath = '/questions/Q-FLT-8191?case=24&state=recovery';
export const questionsHome = '/home?pilot=questions';
export const globalQuickPath = '/conversations/new?case=24&entry=global';
export const questionReview = [
  { path: questionsQueue, label: 'Questions · 24 synthetic cases' },
  { path: '/questions?case=24&project=ARC&sort=asked', label: 'Questions · ARC oldest first' },
  { path: questionsHome, label: 'Home · Questions and Talk to' },
  { path: '/home?pilot=questions&role=denied', label: 'Home · denied' },
  { path: '/home?pilot=questions&role=unavailable', label: 'Home · unavailable' },
  { path: '/questions/Q-FLT-8191?case=24', label: 'Q-FLT-8191 · typed answer' },
  { path: '/questions/Q-FLT-8135?case=24', label: 'Q-FLT-8135 · acceptance' },
  { path: '/questions/Q-FLT-8135?project=FLT&offer=unavailable', label: 'Offered result · unavailable' },
  { path: '/questions/Q-FLT-8135?project=FLT&role=denied', label: 'Offered result · denied' },
  { path: '/questions/Q-FLT-8135?case=24&role=unknown', label: 'Q-FLT-8135 · addressed role unknown' },
  { path: '/questions/Q-FLT-8191?case=24&state=retry', label: 'Q-FLT-8191 · repeat failure' },
  { path: retryRecoveryPath, label: 'Q-FLT-8191 · simulated retry recovery' },
  { path: '/questions/Q-FLT-8182?case=24', label: 'Answered · synthetic receipt' },
  { path: '/questions/Q-FLT-8183?case=24', label: 'Withdrawn · synthetic receipt' },
] as const;

const context = new Set(['/conversations/C-FLT-8192','/projects/FLT/tasks/T-FLT-8185','/projects/FLT/tasks/T-FLT-8137']);
export function ownsQuestionPath(path: string) {
  const url = new URL(path, 'https://fleet.invalid');
  if (/^\/questions(?:\/Q-[A-Z]+-\d+)?$/.test(url.pathname)) {
    const scenario = url.searchParams.get('case');
    return scenario === null || ['1','4','24'].includes(scenario);
  }
  return context.has(url.pathname) && url.searchParams.get('pilot') === 'questions' && url.searchParams.has('question');
}
