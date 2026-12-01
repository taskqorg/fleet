import type { EntityCardData, EntityRef } from '../../../../../../src/index.ts';
import type { Conversation } from '../conversation/lifecycle-fixture.ts';
import type { RowModel } from '../task-fixture.ts';

export const problemRoot = '/system/problems';
export const runProblem = problemRoot + '/P-9001';
const discussionProblem = problemRoot + '/sample-discussion';

export const problemTask = {
  code: 'T-SIM-9101', title: 'Check the sample runner timeout', project: 'SIM',
  state: 'completed', access: 'read',
} satisfies RowModel;

export const problemDiscussion = {
  code: 'C-SIM-9101', title: 'Sample problem discussion', state: 'idle', origin: 'bot', project: null,
  activity: 0, created: 0, summary: 'Synthetic note from the sample duty bot. The environment report is ready to review.',
  synthetic: true,
} satisfies Conversation;

const taskPath = '/projects/SIM/tasks/' + problemTask.code;
const discussionPath = '/conversations/' + problemDiscussion.code;
export const problemTaskRoute = (path: string) => path.split('?')[0] === taskPath;

type WorkRef<K extends 'task' | 'conversation'> = EntityRef & { kind: K; id: string; code: string };
type Relationship = { status: 'visible'; ref: WorkRef<'task'> } | { status: 'restricted' | 'unavailable' };
type ProblemFixture = {
  path: string;
  title: string;
  phase: 'Open' | 'Closed';
  originatingRecord?: { label: string; path: string };
  linkedWork?: Relationship;
  discussion?: WorkRef<'conversation'>;
};

const taskRef = { kind: 'task', id: problemTask.code, code: problemTask.code } satisfies WorkRef<'task'>;
const discussionRef = { kind: 'conversation', id: problemDiscussion.code, code: problemDiscussion.code } satisfies WorkRef<'conversation'>;
export const problemFixtures: ProblemFixture[] = [
  {
    path: runProblem, title: 'Runner check delayed', phase: 'Open',
    originatingRecord: { label: 'Sample runtime finding', path: '/system/agents/sample-runtime-finding' },
    linkedWork: { status: 'visible', ref: taskRef },
  },
  { path: discussionProblem, title: 'Environment report ready', phase: 'Open', discussion: discussionRef },
  { path: problemRoot + '/sample-closed', title: 'Capacity reading recovered', phase: 'Closed' },
  { path: problemRoot + '/sample-restricted', title: 'Runner report restricted', phase: 'Open', linkedWork: { status: 'restricted' } },
  { path: problemRoot + '/sample-unavailable', title: 'Runner report unavailable', phase: 'Open', linkedWork: { status: 'unavailable' } },
];

export const problemWorkCards: EntityCardData[] = [
  { ...taskRef, title: problemTask.title, state: problemTask.state, path: taskPath,
    facts: [{ label: 'Relationship', type: 'text', value: 'Linked work for P-9001' }] },
  { ...discussionRef, title: problemDiscussion.title, state: problemDiscussion.state, path: discussionPath,
    facts: [{ label: 'Owner', type: 'text', value: 'Sample duty bot · synthetic' }] },
];

export const problemTaskReturn = runProblem + '?tab=task';
export const problemDiscussionReturn = discussionProblem + '?tab=conversation';
