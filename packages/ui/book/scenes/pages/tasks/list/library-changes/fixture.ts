import type { Ops, Tone } from '../../../../../../src/index.ts';
import { experimentPath } from '../lab/lab-fixture.ts';
import { host } from '../system/fixture.ts';

type Changes = Ops['system_changes']['reply'];
type Definition = Changes['storeOnly'][number];
type Group = Changes['components'][number];
type HostState = Group['components'][number]['hosts'][number]['state'];
const at = '2026-12-06T18:15:00Z';
export const production = {
  version: '1.2.0',
  at,
  releaseAt: "2026-12-06T13:52:59Z",
  proposalAt: "2026-12-05T12:22:28Z",
  hosts: ['sample-mac', 'sample-linux', 'sample-win'],
};

export type Component = { name: string; pin: string; candidate?: string; hosts: HostState[] };
const observed = (name: string, pin: string, candidate?: string): Component =>
  ({ name, pin, candidate, hosts: ['pinned', 'pinned', 'unknown'] });
export const observedGroups = [
  { label: 'Agent CLIs', components: [observed('codex','1.2.0'), observed('claude','1.2.0'), observed('antigravity','1.2.0','1.3.0')] },
  { label: 'Host tools', components: [
    observed('node','1.2.0'), observed('pnpm','1.2.0'), observed('gh','1.2.0'), observed('glab','1.2.0'),
    observed('jq','1.2.0'), observed('rg','1.2.0'), observed('python','1.2.0'), observed('playwright','1.2.0'), observed('chromium','1.2.0'),
  ] },
];

export const hostStates: Partial<Record<HostState, [string, Tone]>> = {
  pinned: ['Aligned', 'success'],
  behind: ['Behind · sample 0.9.1', 'attention'],
  installing: ['Installing sample 1.0.0', 'running'],
  refused: ['Refused · validation failed', 'danger'],
  unknown: ['No component reading', 'neutral'],
};
export const fixtureHosts = ['Sample Linux', 'Sample edge', 'Sample builder', 'Sample runner'];
export const fixtureHostPath = host + '?tab=versions';
export const fixtureExperiment = experimentPath + '?tab=variants';
export const fixtureComponents: Component[] = [{ name: 'Sample CLI', pin: 'Sample 1.0.0', hosts: ['pinned','behind','installing','refused'] }];

export type ChangeExample = {
  id: string;
  name: string;
  kind: Definition['kind'];
  state: Definition['state'];
  path: string;
  taskPath?: string;
  summary: string;
  chip: [string, Tone];
  tone?: 'attention' | 'danger';
  actions?: ('Keep mine' | 'Take repository' | 'Publish')[];
};
export const definitionExamples: ChangeExample[] = [
  { id:'staged', name:'Coding-task pipeline', kind:'pipeline', state:'ahead', path:'/library/pipelines/coding-task?tab=history',
    summary:'The repository accepted the change. A release still has to ship it.', chip:['PR merged · awaits release','success'] },
  { id:'conflict', name:'Antigravity researcher', kind:'agent', state:'repository-changed', path:'/library/agents/antigravity-researcher?tab=diff',
    summary:'The repository changed under a retained Fleet edit.', chip:['Conflict','attention'], tone:'attention', actions:['Keep mine','Take repository'] },
  { id:'failed', name:'Coding worker', kind:'agent', state:'ahead', path:'/library/agents/coding-worker',
    taskPath:'/tasks/T-FLT-8148', summary:'The sample publication failed its checks. Open the linked task for context.', chip:['Publication failed','danger'], tone:'danger' },
  { id:'store-only', name:'Methods catalogue', kind:'catalogue', state:'store-only', path:'/library/methods/catalogue',
    summary:'This example exists only in the store and is outside Lab.', chip:['New in Fleet','neutral'], actions:['Publish'] },
];
