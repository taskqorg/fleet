import type { Field } from './editor.tsx';

export const projectId = 'configure-harbor';
export const projectCode = 'TST';
export const botId = '00000000-0000-4000-8000-000000000204';
export const taskId = '00000000-0000-4000-8000-000000000205';
export const taskCode = 'T-TST-1';
export const resultCode = 'R-TST-1';
export const release = 'v0.0.7';
import { NOW } from '../../../../../clock.ts';

export const now = new Date(NOW);
export const stamp = now.toISOString();
const f = (label: string, value: string, source?: string, multiline?: boolean): Field => ({ label, value, source, multiline });
export const setup = [
  { id:'code', title:'Code', icon:'git-pull-request', fields:[
    f('Repository', 'example/harbor', 'Project override'), f('Provider', 'GitHub', 'Repository binding'),
    f('Default branch', 'main', 'Repository binding'), f('Merge method', 'Squash', 'Shared default')] },
  { id:'environment', title:'Where agents work', icon:'panels-top-left', fields:[
    f('Environment', 'Managed Linux', 'Project override'), f('Repository scope', 'Harbor', 'Project mapping'),
    f('Worktree mode', 'Worktree', 'Shared default'), f('Readiness', 'Unknown · no current probe', 'Host observation')] },
  { id:'roles', title:'Who works', icon:'bot', fields:[
    f('PM profile', 'Project PM', 'Shared default'), f('Worker profile', 'Harbor worker', 'Project override'),
    f('Reviewer profile', '', 'Project definition')] },
  { id:'workflow', title:'Workflow', icon:'settings', fields:[
    f('Review', 'Independent review before merge', 'Project rules'), f('Checks', 'Repository candidate checks', 'Project rules'),
    f('Result acceptance', 'Person decides after verification', 'Project override')] },
  { id:'artifacts', title:'Artifact placement', icon:'archive', fields:[
    f('Result destination', 'Project result store', 'Project override'), f('Placement rule', 'Store originals before offering a result', 'Shared default')] },
  { id:'access', title:'Access', icon:'lock', fields:[
    f('Connection', 'Repository metadata', 'Project access record'), f('Observed scope', 'Repository read only', 'Read observation'),
    f('Files', '', 'No visible record'), f('Online probe', 'Unavailable', 'Grant service read')] },
] as const;
export const setupEditable = [
  f('Description', 'Check harbor delivery and evidence.', 'Project override'),
];
export const botSettings = [
  f('Name','Harbor coordinator','Bot definition'), f('Purpose','Review readiness and keep the project operator informed.','Bot definition', true),
  f('Fleet profile','Project PM','Project preset'), f('Instructions','Summarize delivery changes with exact evidence.','Bot definition', true),
  f('SOUL','Ask before taking an action.','Bot definition', true),
];
export const memory = [f('Memory','Review the queue before reporting ready.','Saved bot record · Harbor project scope', true)];
export const automation = [f('Name','Daily readiness check','Bot trigger'), f('Daily time','09:30','Schedule in Asia/Bangkok')];
export const prId = 'example~harbor~41';
export const prTitle = 'Verify harbor delivery receipts';
export const gitlabPrId = 'example~quay~82';
export const gitlabPrTitle = 'Clarify quay release evidence';
