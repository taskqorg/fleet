export type Harness = 'Codex' | 'Claude Code' | 'ACP' | 'Antigravity';
export const harnesses: Harness[] = ['Codex', 'Claude Code', 'ACP', 'Antigravity'];
export type GoalState = 'Draft' | 'Active' | 'Paused' | 'Ready to accept' | 'Accepted' | 'Dismissed';
export type SteerState = 'Draft' | 'Pending' | 'Next turn' | 'Sending' | 'Delivered' | 'Unknown' | 'Rejected' | 'Denied' | 'Dismissed';
type Base = { id: string; text: string; revision: number };
type Goal = Base & { kind: 'Goal'; state: GoalState; scope: 'Conversation' | 'Linked task'; handoff?: boolean };
type Steer = Base & { kind: 'Steering'; state: SteerState; destination?: string; receipt?: string; attachment?: boolean; outcome?: 'Delivered' | 'Unknown' | 'Rejected' };
export type Block = Goal | Steer;
export type Event = { action: string; id: string; revision: number; text: string; destination?: string; receipt?: string };
export type Draft = { text: string; scope: Goal['scope']; attachment: boolean };
export type RecordState = { blocks: Block[]; history: Event[]; drafts: Record<string, Draft>; sequence: number };

const goal = (id: string, text: string, scope: Goal['scope'] = 'Conversation', state: GoalState = 'Active'): Goal =>
  ({ id, text, scope, kind: 'Goal', state, revision: 1 });
const steer = (id: string, text: string, state: SteerState, extra: Partial<Steer> = {}): Steer =>
  ({ id, text, kind: 'Steering', state, revision: 1, ...extra });

export const caseNames = ['stack', 'empty', 'lifecycle', 'delivery', 'denied', 'claude', 'acp', 'antigravity', 'no-steer', 'attachments', 'handoff'] as const;
export type Case = typeof caseNames[number];

export function initial(name: Case): RecordState {
  const active = [
    goal('primary', 'Verify the handoff against the source'),
    goal('parallel', 'Retain the review notes', 'Linked task'),
  ];
  const draft = steer('draft-next', 'Check the phone layout first', 'Draft');
  const unknown = steer('unknown', 'Keep the existing task boundary', 'Unknown', {
    destination: 'Codex · current turn',
  });
  const sent = steer('receipt', 'Keep the draft separate', 'Delivered', {
    destination: 'Codex · earlier turn', receipt: 'Codex accepted the update',
  });
  let blocks: Block[];
  switch (name) {
    case 'empty': blocks = []; break;
    case 'lifecycle': blocks = [
      ...active,
      goal('paused', 'Compare the alternate route', 'Conversation', 'Paused'),
      goal('ready', 'Verify the exact retained source', 'Linked task', 'Ready to accept'),
    ]; break;
    case 'delivery': blocks = [
      steer('pending', 'Open the evidence links first', 'Pending', { destination: 'Codex · current turn' }),
      steer('sending', 'Record the observed release', 'Sending', { destination: 'Codex · current turn', outcome: 'Delivered' }),
      sent, unknown,
      steer('rejected', 'Check the adjacent task', 'Rejected', { destination: 'Codex · earlier turn', receipt: 'Target changed before dispatch. No successor is queued.' }),
    ]; break;
    case 'denied': blocks = [goal('ready', 'Accept the review evidence', 'Linked task', 'Ready to accept'),
      steer('denied', 'Continue in the related task', 'Denied', { destination: 'Related task · outside this grant' })]; break;
    case 'attachments': blocks = [...active, { ...draft, attachment: true }]; break;
    case 'claude': case 'acp': case 'antigravity': case 'no-steer': blocks = [active[0], draft]; break;
    case 'handoff': blocks = [...active, unknown, sent]; break;
    default: blocks = [...active, { ...draft, state: 'Next turn', destination: 'This conversation · next eligible turn' }, unknown]; break;
  }
  return { blocks, drafts: {}, sequence: 1, history: name === 'empty' ? [] : [
    { action: 'Delivered', id: sent.id, revision: sent.revision, text: sent.text, destination: sent.destination, receipt: sent.receipt },
  ] };
}

export const perCaseHarness = (name: Case): Harness => ({ claude: 'Claude Code', acp: 'ACP', antigravity: 'Antigravity' } as const)[name as 'claude' | 'acp' | 'antigravity'] ?? 'Codex';
export const authorized = (name: Case) => name !== 'denied';
export const steerDestination = (harness: Harness, b: Steer, live: boolean) =>
  live && harness === 'Codex' && !b.attachment ? 'Codex · current turn' : 'This conversation · next eligible turn';
