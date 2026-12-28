import type { AccessHost, AccessHostRuntime, AccessItem, AccessStatus, ExternalAgent } from '../../../../../src/index.ts';

export type AccessSceneScenario = 'incident' | 'green' | 'clean' | 'page-error';

export function accessHostsFixture(scenario: AccessSceneScenario): AccessHostRuntime[] {
  const green = scenario === 'green';
  return [
    {
      id: 'PDS18', online: true, executes: true,
      sandboxWrite: green ? 'passed' : 'failed',
      hasSandboxWriteCapability: green,
      browserAvailable: true,
    },
    {
      id: 'Workshop', online: true, executes: true,
      sandboxWrite: 'passed', hasSandboxWriteCapability: true,
      browserAvailable: green,
    },
    {
      id: 'Remote Linux', online: green, executes: true,
      sandboxWrite: 'passed', hasSandboxWriteCapability: true,
      browserAvailable: green,
    },
  ];
}

export function accessFixture(clock: number, scenario: AccessSceneScenario = 'incident'): AccessStatus {
  const at = (minutes: number) => clock - minutes * 60_000;
  const checked = (minutes: number, ok = true, text = 'Verified') => ({ at: at(minutes), ok, text });
  const host = (hostId: string, binding: string, readiness: string, stateText: string, extra?: Partial<AccessHost>): AccessHost =>
    ({ hostId, binding, readiness, stateText, connectivity: 'online', eligible: true, signInAvailable: true, ...extra });
  const green = scenario === 'green';

  const antigravity: AccessItem = {
    id: 'account:antigravity', group: 'subscription', name: 'Antigravity', kind: 'Google login', provider: 'antigravity',
    state: 'works', stateText: 'Works on PDS18 and Workshop', holder: 'designer@example.invalid',
    hosts: [
      host('PDS18', 'primary', 'ready', 'Verified', {
        observedAt: at(5),
        signInAvailable: green,
        signInReason: green ? undefined : 'Protected slot busy',
      }),
      host('Workshop', 'primary', 'ready', 'Verified', { observedAt: at(7) }),
      host('Remote Linux', 'remote', green ? 'ready' : 'unknown', green ? 'Verified' : 'Awaiting a verified provider check', {
        observedAt: green ? at(9) : undefined,
        connectivity: green ? 'online' : 'offline',
        signInAvailable: green,
        signInReason: green ? undefined : 'Wait for host',
      }),
    ],
    usedBy: ['Coding worker', 'Reviewer'], limit: { text: '68% left' }, lastCheck: checked(5),
  };

  const antigravityStudio: AccessItem = {
    id: 'account:antigravity-studio', group: 'subscription', name: 'Antigravity Studio', kind: 'Google login', provider: 'antigravity',
    state: green ? 'works' : 'needs-login',
    stateText: green ? 'Works on PDS18 and Workshop' : 'Waiting for code on Workshop',
    holder: 'designer@example.invalid',
    hosts: [
      host('PDS18', 'primary', 'ready', 'Verified', { observedAt: at(6) }),
      host('Workshop', 'studio', green ? 'ready' : 'unknown', green ? 'Verified' : 'Waiting for authorization code', {
        observedAt: green ? at(6) : undefined,
        login: green ? undefined : { state: 'waiting', startedAt: at(2), needsCode: true },
      }),
    ],
    usedBy: ['Designer'], limit: { text: '68% left' }, lastCheck: checked(6),
  };

  const codex: AccessItem = {
    id: 'account:studio-codex', group: 'subscription', name: 'Codex Fleet', kind: 'ChatGPT login', provider: 'codex',
    state: green ? 'works' : 'failing',
    stateText: green ? 'Works on PDS18, Workshop and Remote Linux' : 'Needs attention on Workshop',
    holder: 'designer@example.invalid',
    hosts: [
      host('PDS18', 'fleet', 'ready', 'Verified', { observedAt: at(7) }),
      host('Workshop', 'fleet', green ? 'ready' : 'unavailable', green ? 'Verified' : 'The provider requires sign-in', {
        observedAt: at(11), reason: green ? undefined : 'auth-failed',
      }),
      host('Remote Linux', 'fleet', 'ready', 'Verified', { observedAt: at(24), connectivity: 'online' }),
    ],
    usedBy: ['Coding worker', 'Reviewer', 'Fleet PM'], limit: { text: '72% left' }, lastCheck: checked(7, green, green ? 'Verified' : 'Workshop sign-in failed'),
  };

  const claude: AccessItem = {
    id: 'account:studio-claude', group: 'subscription', name: 'Claude Studio', kind: 'Claude login', provider: 'claude',
    state: 'works', stateText: 'Works on PDS18 and Workshop',
    holder: green ? 'designer@example.invalid' : 'other@example.invalid',
    hosts: [
      host('PDS18', 'studio', 'ready', 'Verified', { observedAt: at(12) }),
      host('Workshop', 'studio', 'ready', 'Verified', { observedAt: at(14) }),
      host('Remote Linux', 'studio', green ? 'ready' : 'unavailable', green ? 'Verified' : 'The host has no ready login', {
        observedAt: green ? at(15) : undefined, connectivity: 'online',
      }),
    ],
    usedBy: ['Designer', 'Reviewer'], limit: { text: '45% left' }, lastCheck: checked(12),
  };

  const tight: AccessItem = {
    id: 'account:codex-tight', group: 'subscription', name: 'Codex Tight', kind: 'ChatGPT login', provider: 'codex',
    state: green ? 'works' : 'paused',
    stateText: green ? 'Works on PDS18, Workshop and Remote Linux' : 'Takes no new work (intake paused)',
    holder: 'designer@example.invalid',
    hosts: [
      host('PDS18', 'tight', 'ready', 'Verified', { observedAt: at(42) }),
      host('Workshop', 'tight', 'ready', 'Verified', { observedAt: at(42) }),
      host('Remote Linux', 'tight', 'ready', 'Verified', { observedAt: at(42) }),
    ],
    limit: { text: '64% left' }, lastCheck: checked(42),
  };

  const subscriptions = scenario === 'clean'
    ? [antigravity, codex, claude, tight]
    : [antigravity, antigravityStudio, codex, claude, tight];

  const rest: AccessItem[] = green ? [
    { id: 'connection:openai', group: 'model-key', name: 'OpenAI', kind: 'Model API key', provider: 'openai',
      state: 'works', stateText: 'Works', keys: 1, where: 'All projects', usedBy: ['Coding worker', 'Reviewer'], limit: { text: '$37 left' }, lastCheck: checked(8) },
    { id: 'connection:github', group: 'service', name: 'GitHub', kind: 'Forge API key', provider: 'github',
      state: 'works', stateText: 'Works', where: 'All projects', keys: 1, lastCheck: checked(6) },
  ] : [
    { id: 'connection:openai', group: 'model-key', name: 'OpenAI', kind: 'Model API key', provider: 'openai',
      state: 'works', stateText: 'Works', keys: 1, where: 'All projects', usedBy: ['Coding worker', 'Reviewer'], limit: { text: '$37 left' }, lastCheck: checked(8) },
    { id: 'connection:anthropic', group: 'model-key', name: 'Anthropic', kind: 'Model API key', provider: 'anthropic',
      state: 'needs-key', stateText: 'No active key', next: { action: 'add-key', label: 'Paste a key' }, where: 'Design' },
    { id: 'connection:search', group: 'service', name: 'Tavily', kind: 'Search API key', provider: 'tavily',
      state: 'failing', stateText: 'Monthly credits used up', holder: 'designer@example.invalid',
      keys: 1, limit: { text: '0 credits left' }, lastCheck: checked(19, false, 'Monthly credits used up'),
      next: { action: 'billing', label: 'Top up or upgrade the plan', url: 'https://example.invalid/billing' } },
    { id: 'connection:github', group: 'service', name: 'GitHub', kind: 'Forge API key', provider: 'github',
      state: 'works', stateText: 'Works', where: 'All projects', keys: 1, lastCheck: checked(6) },
    { id: 'provider:meshy', group: 'service', name: 'Meshy', kind: '3D API key', provider: 'meshy',
      state: 'not-added', stateText: 'Not added', next: { action: 'add-connection', label: 'Add Meshy' } },
  ];

  return {
    checkedAt: clock, managesMachines: true, machineGrants: [],
    counts: green ? { works: 7, needYou: 0, notAdded: 0 } : { works: 5, needYou: 2, notAdded: 1 },
    items: [...subscriptions, ...rest],
  };
}

/** External agents as the owner chose them (Q-FLT-2452): one failing chat with a later success elsewhere, a machine
 * check without a chat and a connection with no call. */
export function externalAgentsFixture(now: number, scenario: AccessSceneScenario): ExternalAgent[] {
  const at = (minutes: number) => now - minutes * 60_000;
  const incident = scenario === 'incident';
  return [
    {
      id: 'hub-codex', route: 'hub', client: 'Codex', machine: 'Studio Mac', person: 'Maya Chen', tools: [
        {
          connection: 'fleet-postgres', tool: 'sql_query', state: incident ? 'failed' : 'recovered', at: at(incident ? 3 : 0.5), chatId: 'a', chatSince: at(40),
          ...(incident ? { cause: 'The service failed the call.', owner: 'Fleet', recovery: 'Check Fleet problems, then repeat a read in this chat.' } : {}),
          history: [{ at: at(1), ok: true, sameChat: false }, { at: at(24), ok: true, sameChat: true }],
        },
        { connection: 'agent-hub', tool: 'task_get', state: 'confirmed', at: at(24), chatId: 'a', chatSince: at(40), history: [] },
      ],
    },
    {
      id: 'local-claude', route: 'local', client: 'Claude Code', machine: 'Build Mac', person: 'Jon Bell',
      tools: [{ connection: 'youtrack', tool: 'issue_get', state: 'confirmed', at: at(11), history: [] }],
    },
    { id: 'hub-antigravity', route: 'hub', client: 'Antigravity', machine: 'Build and Qualification Workstation', person: 'Sam Rivera', tools: [] },
  ];
}
