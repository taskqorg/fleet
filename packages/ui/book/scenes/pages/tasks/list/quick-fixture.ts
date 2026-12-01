import type { ComposerPersistence, Target } from '../../../../../src/index.ts';
import { botTalk } from './bot-entry/paths.ts';
import { projectFacetFixture } from './project/data.ts';
import { archiveId } from './project/paths.ts';
import { NOW } from '../../../../clock.ts';

export type Question = {
  code: string;
  title: string;
  prompt: string;
  project: 'FLT' | 'ARC' | 'CF';
  source: string;
  sourceKind: 'conversation' | 'task';
  asker: string;
  kind: 'Decision' | 'Acceptance';
  asked: number;
  detail: string[];
  choices: [string, string];
};

const first: Question[] = [
  {
    code: 'Q-FLT-8197', title: 'Choose how to recover an interrupted preview',
    prompt: 'Should an interrupted preview reopen on its last usable frame?',
    project: 'FLT', source: 'C-FLT-8198', sourceKind: 'conversation', asker: 'Design lead',
    kind: 'Decision', asked: NOW - 52 * 3600_000,
    detail: [
      'A preview can stop while returning from an attachment. The viewer still has a confirmed frame from the earlier read. Operators need to finish comparing the result and return to the question that opened it.',
      'Resume the last usable frame. The operator returns to the same reading position. A freshness label shows when the frame was confirmed, and a retry requests a current frame.',
      'Reopen at the beginning. The viewer starts from a known position after every interruption. The operator may have to find the attachment and reading position again, especially on a phone.',
      'The return should preserve the originating question, selected tab, scroll position, and launcher focus. A direct link without a prior view should go to its parent queue on Close.',
      'Recommend resuming the last usable frame. Ask for rework if the recovery would present stale content without the age or an explicit retry.',
    ],
    choices: ['Resume the frame', 'Restart from beginning'],
  },
  {
    code: 'Q-FLT-8199', title: 'Accept the mobile navigation review?',
    prompt: 'Accept the retained report on mobile navigation?',
    project: 'FLT', source: 'T-FLT-8200', sourceKind: 'task', asker: 'Reviewer',
    kind: 'Acceptance', asked: NOW - 13 * 3600_000,
    detail: ['Verified list → detail → list on a phone and retained the focus and scroll readings. Installed PWA launch remains open.', 'Accept the review as evidence for the next design pass, or request rework if PWA launch must be part of this report.'],
    choices: ['Accept result', 'Request rework'],
  },
  {
    code: 'Q-ARC-8201', title: 'Use the approved fallback for missing thumbnails?',
    prompt: 'Use the project’s fallback thumbnail while missing assets are recovered?',
    project: 'ARC', source: 'C-ARC-8202', sourceKind: 'conversation', asker: 'PM · ARC',
    kind: 'Decision', asked: NOW - 4 * 3600_000, detail: ['The fallback keeps the result recognizable during the next import. It carries the project mark and a missing-preview label.'],
    choices: ['Use fallback', 'Keep current preview'],
  },
  {
    code: 'Q-CF-904', title: 'Accept the read-only content inventory?',
    prompt: 'Accept the content inventory with the two missing source pages recorded?',
    project: 'CF', source: 'T-CF-904', sourceKind: 'task', asker: 'Reviewer',
    kind: 'Acceptance', asked: NOW - 86 * 60_000, detail: ['The inventory records the observed pages and lists the two unavailable URLs for follow-up.'],
    choices: ['Accept result', 'Request rework'],
  },
];

const subjects = [
  'Compare export column names', 'Review the routing audit', 'Confirm the events digest', 'Choose the retry window',
  'Review the imported assets', 'Keep the previous report visible', 'Accept the task summary', 'Review the proxy rollout',
  'Confirm the remaining checks', 'Review the project handover', 'Keep the older permalink', 'Choose the validation order',
  'Check the observation record', 'Accept the attachment inventory', 'Restore the source preview', 'Review the repeated failures',
  'Choose the notification text', 'Confirm scope for the migration', 'Verify the keyboard review', 'Accept the accessibility audit',
];
const extra = subjects.map((title, index): Question => {
  const project = (['FLT', 'ARC', 'CF'] as const)[index % 3];
  const number = 905 + index;
  const acceptance = index % 3 === 0 || index === 19;
  return {
    code: `Q-${project}-${number}`, title, project, prompt: `${title}?`,
    source: `${acceptance ? 'T' : 'C'}-${project}-${number}`, sourceKind: acceptance ? 'task' : 'conversation',
    asker: acceptance ? 'Reviewer' : `PM · ${project}`, kind: acceptance ? 'Acceptance' : 'Decision',
    asked: NOW - (84 - index * 3) * 60_000,
    detail: ['The source records the proposal and the open verification item. Check it before sending your answer.'],
    choices: acceptance ? ['Accept result', 'Request rework'] : ['Continue', 'Request changes'],
  };
});

export const questions = [...first, ...extra];
export const projects = [{id:'FLT', name:'Fleet'}, {id:'ARC', name:'ARC'}, {id:'CF', name:'Content'}];
export const presets = [
  {id:'pm', name:'Project PM', description:'Discuss work with the project PM.', icon:'messages-square' as const, facts:['Workspace context']},
  {id:'discuss', name:'Discuss', description:'Start a conversation with an agent.', icon:'bot' as const, facts:['Code read only']},
];
export const problems = [
  { code:'P-901', title:'Renderer return is unconfirmed', phase:'Stuck', owner:'HAL0', count:3, age:'24m', detail:'The renderer finished its assigned step three times without returning a confirmed original. HAL0 is tracking the broker and owns the next diagnostic. The time shown is the most recent repeat.' },
  { code:'P-902', title:'Imported preview has no assigned bot', phase:'Without owner', owner:null, count:1, age:'2h', detail:'The assigned project had no configured duty bot when the preview failed. The existing queue keeps this item visible without a conversation action. Resolve ownership through the project’s existing duty routing.' },
  { code:'P-903', title:'Health probe recovered after a retry', phase:'Watching', owner:'HAL0', count:2, age:'3d', detail:'HAL0 is observing recurrence. The report stays open until the observation ends.' },
];

export const problemActivity = [
  { title:'Initial capture', detail:'The runner completed rendering but the receipt did not arrive. The browser stayed on the last confirmed image and reported its age.' },
  { title:'Retry on the same input', detail:'The fixture, viewport and theme matched the original request. The capture produced a frame locally. Its return stayed unconfirmed.' },
  { title:'Third occurrence', detail:'The same failure recurred on an independent request. Fleet grouped these occurrences under the first report and kept the last occurrence time.' },
  { title:'Owner notified', detail:'HAL0 opened the diagnostic conversation and recorded which stage confirmed completion. The problem remains open while the return path is checked.' },
  { title:'Next verification', detail:'Compare the expected frame receipt with the retained image and replay the route from a fresh browser context. Record the newest confirmation on this problem.' },
];

const catalogue = [
  ...projects,
  { id:'NDA', name:'Northstar' },
  { id:'NDB', name:'Northstar' },
  { id:'ARC', name:'Archive and Knowledge Operations for Independent Regional Publishing Teams' },
  { id:'ATL', name:'Atlas publishing' },
  { id:'OPS', name:'Operations handbook' },
  { id:'LAB', name:'Research Lab' },
  { id:'PIX', name:'Pixel studio' },
];
export const projectCatalogue = [
  ...catalogue,
  ...Array.from({length:110}, (_, index) => {
    const number = String(index + 1).padStart(3,'0');
    return {id:`P${number}`, name:`Workspace ${number}`};
  }),
];

// Invented equivalents of person settings and activity-sorted, caller-visible session rows.
export const projectFocus = ['FLT'];
export const ignoredProjects = ['PIX'];
export const recentSessions = ['ARC','ATL','ARC','CF','OPS','PIX','missing-project'].map(projectId => ({projectId}));


// Read the same ordinary PM row as the ARC project overview.
const archiveOverview = projectFacetFixture('project_view', { projectId: archiveId }, { role: 'holder', state: null, fixtures: [] });
export const quickExistingPm = (archiveOverview?.data as { conversations: {
  id: string; code: string; title: string; profileId: string; state: 'idle';
}[] }).conversations[0]!;
export const quickPmPath = '/conversations/' + quickExistingPm.id;
export const quickPmCodePath = '/conversations/' + quickExistingPm.code;
export const quickBot = botTalk.FLT;

export type QuickActor = 'fixture-operator' | 'fixture-reader';
export type QuickBotState = 'awake' | 'asleep' | 'busy';
export type QuickTalkTarget = Target & {
  projectId: string;
  action: 'open' | 'preset' | 'wake' | 'queue' | 'blocked';
  reason?: string;
  path?: string;
};

export function quickTalkTargets(bot: QuickBotState): QuickTalkTarget[] {
  return [
    { id: quickExistingPm.id, kind: 'pm', name: 'PM · ARC', project: 'ARC', projectId: 'ARC',
      about: 'Existing conversation', avatar: { letter: 'P', tone: 'neutral' }, state: 'asleep', action: 'open', path: quickPmPath },
    { id: 'fleet-pm-preset', kind: 'pm', name: 'PM · Fleet', project: 'Fleet', projectId: 'FLT',
      about: 'Starts from the Project PM preset', avatar: { letter: 'P', tone: 'neutral' }, state: 'asleep', action: 'preset' },
    { id: 'content-pm-blocked', kind: 'pm', name: 'PM · Content', project: 'Content', projectId: 'CF',
      about: 'PM preset unavailable', avatar: { letter: 'P', tone: 'neutral' }, state: 'asleep',
      action: 'blocked', reason: 'Content has no PM session or eligible PM preset.' },
    { id: quickBot.code, kind: 'bot', name: quickBot.name, project: 'Fleet', projectId: 'FLT',
      about: bot === 'asleep' ? 'Fleet · Asleep' : bot === 'busy' ? 'Fleet · Busy' : 'Fleet · Awake',
      avatar: { letter: 'H', tone: 'neutral' }, state: bot === 'busy' ? 'working' : bot === 'asleep' ? 'asleep' : 'done',
      action: bot === 'asleep' ? 'wake' : bot === 'busy' ? 'queue' : 'open', path: quickBot.conversation },
  ];
}

type QuickState = { drafts: Map<string, string>; receipts: Set<string>; awake: Set<string> };
const actorState = new Map<QuickActor, QuickState>();
function stateFor(actor: QuickActor): QuickState {
  let state = actorState.get(actor);
  if (!state) {
    state = { drafts: new Map(), receipts: new Set(), awake: new Set() };
    actorState.set(actor, state);
  }
  return state;
}

export function quickDraft(actor: QuickActor, route: string, ...identity: string[]): ComposerPersistence {
  const key = JSON.stringify([actor, route, ...identity]);
  const { drafts } = stateFor(actor);
  return {
    key,
    read: () => drafts.get(key) ?? '',
    write: text => { if (actor === 'fixture-operator') drafts.set(key, text); },
    clearIfUnchanged: text => { if (actor === 'fixture-operator' && drafts.get(key) === text) drafts.delete(key); },
  };
}

export function simulateQuickSend(actor: QuickActor, key: string, text: string, label: string) {
  if (actor !== 'fixture-operator') throw new Error('Preview access is read only.');
  const { receipts } = stateFor(actor);
  const operation = JSON.stringify([key, label, text]);
  receipts.add(operation);
  return label;
}

export const quickWasWoken = (actor: QuickActor, id: string) => stateFor(actor).awake.has(id);
export function simulateQuickWake(actor: QuickActor, id: string) {
  if (actor === 'fixture-operator') stateFor(actor).awake.add(id);
  return quickWasWoken(actor, id);
}
