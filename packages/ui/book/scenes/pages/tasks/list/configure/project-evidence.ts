export type ResourceScope = 'TST' | 'ARC';
export type SetupScope = ResourceScope | 'FLT';
export type ResourceCategory = 'tools' | 'costs';
type Check = { state: 'Ready' | 'Unknown' | 'Not applicable'; reason: string };

export const criteria = ['Git forge', 'Required connections', 'CI publishing', 'Agent site access', 'Project PM'] as const;
export const profiles = {
  TST: {
    project: 'Harbor', witness: 'FLT', revision: 17, availableTools: 244, observedPrices: 20,
    checks: [
      { state: 'Unknown', reason: 'Forge has no verified readback' },
      { state: 'Not applicable', reason: 'No required connection' },
      { state: 'Unknown', reason: 'Publishing has no verified readback' },
      { state: 'Unknown', reason: 'Applicability is unknown' },
      { state: 'Ready', reason: 'PM binding verified' },
    ],
    effective: ['Approvals', 'Artifact locations and rules', 'Cleanup', 'Data', 'Presets', 'Risks', 'Scripts and setup', 'Subscriptions', 'Worktree'],
  },
  ARC: {
    project: 'ARC', witness: 'ARC', revision: 11, availableTools: 154, observedPrices: 13,
    checks: [
      { state: 'Ready', reason: 'Forge verified' },
      { state: 'Ready', reason: 'Required connection verified' },
      { state: 'Ready', reason: 'Publishing verified' },
      { state: 'Unknown', reason: 'Applicability is unknown' },
      { state: 'Not applicable', reason: 'PM is not configured' },
    ],
    effective: ['Approvals', 'Artifact locations and rules', 'Cleanup', 'Context sources', 'Errors', 'Identity', 'Integration', 'Presets', 'Risks', 'Scripts and setup', 'Subscriptions', 'Worktree'],
  },
} satisfies Record<ResourceScope, { project: string; witness: string; revision: number; availableTools: number;
  observedPrices: number; checks: Check[]; effective: string[] }>;

// Labels and states for a synthetic reader and status sample. Values intentionally omit host and repository identity.
export const fleetSetup = {
  project: 'Fleet', witness: 'FLT', revision: 17,
  checks: [
    { state: 'Unknown', reason: 'Forge has no verified readback' },
    { state: 'Not applicable', reason: 'No required connection in the sample Fleet status' },
    { state: 'Unknown', reason: 'Publishing has no verified readback' },
    { state: 'Unknown', reason: 'Applicability is unknown' },
    { state: 'Ready', reason: 'Fleet PM binding verified in the sample status' },
  ],
  effective: ['Approvals', 'Artifact locations and rules', 'Cleanup', 'Data', 'Presets', 'Risks', 'Scripts and setup', 'Subscriptions', 'Worktree'],
  sections: [
    { title: 'Code', label: 'Repository', value: 'Listed in the project', basis: 'Repository identity omitted' },
    { title: 'Where agents work', label: 'Checkout location', value: 'Field present', basis: 'Host and path omitted' },
    { title: 'Who works', label: 'Team configuration', value: 'Section observed', basis: 'Current assignments unverified' },
  ],
  grantRows: 3,
  differences: 8,
  inherited: ['Artifact rules', 'Artifact locations', 'Subscriptions'],
} as const;

export type ToolItem = { key: string; name: string; connection: string | null; calls: number; errors: number };
const fixtureTools = [
  'Artifact lookup', 'Board read', 'Context read', 'Execution lookup', 'History lookup',
  'Project detail', 'Resource summary', 'Result metadata', 'Task detail', 'Workspace inventory',
];
export function resourcePages(scope: ResourceScope) {
  const rows: ToolItem[] = fixtureTools.map((name, i) => ({
    key: 'tool-' + (i + 1), name, connection: i % 3 ? null : 'Fixture connection',
    calls: (scope === 'ARC' ? 15 : 24) + i, errors: i === 4 ? 1 : 0,
  }));
  const cursor = scope === 'TST' ? 'fixture-v1-tst-next' : 'fixture-v1-archive-next';
  const version = (scope === 'TST' ? '00000000-0000-4000-8000-000000000206' : '00000000-0000-4000-8000-000000000207') + ':1';
  return [
    { rows: rows.slice(0, 5), version, nextCursor: cursor, previousCursor: null },
    { rows: rows.slice(5), version, nextCursor: null, previousCursor: cursor },
  ] as const;
}
