import type { AccessHost, AccessItem, AccessStatus } from '../../../../../src/index.ts';

export function accessFixture(clock: number): AccessStatus {
  const at = (minutes: number) => clock - minutes * 60_000;
  const checked = (minutes: number, ok = true, text = 'Verified') => ({ at: at(minutes), ok, text });
  const host = (hostId: string, binding: string, readiness: string, stateText: string, extra?: Partial<AccessHost>): AccessHost =>
    ({ hostId, binding, readiness, stateText, connectivity: 'online', eligible: true, signInAvailable: true, ...extra });

  const antigravity: AccessItem = {
    id: 'account:antigravity', group: 'subscription', name: 'Antigravity', kind: 'Google login', provider: 'antigravity',
    state: 'works', stateText: 'Works on PDS18 and Workshop', holder: 'designer@example.invalid',
    hosts: [
      host('PDS18', 'primary', 'ready', 'Verified', { observedAt: at(5), signInAvailable: false, signInReason: 'Protected slot busy' }),
      host('Workshop', 'primary', 'ready', 'Verified', { observedAt: at(7) }),
      host('Remote Linux', 'remote', 'unknown', 'Awaiting a verified provider check', { connectivity: 'offline', signInAvailable: false, signInReason: 'Wait for host' }),
    ],
    usedBy: ['Coding worker', 'Reviewer'], limit: { text: '68% left' }, lastCheck: checked(5),
  };

  const antigravityStudio: AccessItem = {
    id: 'account:antigravity-studio', group: 'subscription', name: 'Antigravity Studio', kind: 'Google login', provider: 'antigravity',
    state: 'needs-login', stateText: 'Waiting for code on Workshop', holder: 'other@example.invalid',
    hosts: [
      host('PDS18', 'primary', 'ready', 'Verified', { observedAt: at(6) }),
      host('Workshop', 'studio', 'unknown', 'Waiting for authorization code', { login: { state: 'waiting', startedAt: at(2), needsCode: true } }),
    ],
    usedBy: ['Designer'], limit: { text: '68% left' }, lastCheck: checked(6),
  };

  const codex: AccessItem = {
    id: 'account:studio-codex', group: 'subscription', name: 'Codex Fleet', kind: 'ChatGPT login', provider: 'codex',
    state: 'failing', stateText: 'Needs attention on Workshop', holder: 'designer@example.invalid',
    hosts: [
      host('PDS18', 'fleet', 'ready', 'Verified', { observedAt: at(7) }),
      host('Workshop', 'fleet', 'unavailable', 'The provider requires sign-in', { observedAt: at(11), reason: 'auth-failed' }),
      host('Remote Linux', 'fleet', 'ready', 'Verified', { observedAt: at(24), connectivity: 'online' }),
    ],
    usedBy: ['Coding worker', 'Reviewer', 'Fleet PM'], limit: { text: '72% left' }, lastCheck: checked(7, false, 'Workshop sign-in failed'),
  };

  const claude: AccessItem = {
    id: 'account:studio-claude', group: 'subscription', name: 'Claude Studio', kind: 'Claude login', provider: 'claude',
    state: 'works', stateText: 'Works on PDS18 and Workshop', holder: 'designer@example.invalid',
    hosts: [
      host('PDS18', 'studio', 'ready', 'Verified', { observedAt: at(12) }),
      host('Workshop', 'studio', 'ready', 'Verified', { observedAt: at(14) }),
      host('Remote Linux', 'studio', 'unavailable', 'The host has no ready login', { connectivity: 'online' }),
    ],
    usedBy: ['Designer', 'Reviewer'], limit: { text: '45% left' }, lastCheck: checked(12),
  };

  const search: AccessItem = {
    id: 'connection:search', group: 'service', name: 'Tavily', kind: 'Search API key', provider: 'tavily',
    state: 'failing', stateText: 'Monthly credits used up', holder: 'designer@example.invalid',
    keys: 1, limit: { text: '0 credits left' }, lastCheck: checked(19, false, 'Monthly credits used up'),
    next: { action: 'billing', label: 'Top up or upgrade the plan', url: 'https://example.invalid/billing' },
  };

  return {
    checkedAt: clock, managesMachines: true, machineGrants: [], counts: { works: 5, needYou: 2, notAdded: 1 },
    items: [
      antigravity, antigravityStudio, codex, claude,
      { id: 'account:codex-tight', group: 'subscription', name: 'Codex Tight', kind: 'ChatGPT login', provider: 'codex',
        state: 'paused', stateText: 'Takes no new work (intake paused)', holder: 'designer@example.invalid',
        hosts: [host('PDS18', 'tight', 'ready', 'Verified', { observedAt: at(42) }), host('Workshop', 'tight', 'ready', 'Verified', { observedAt: at(42) })],
        limit: { text: '64% left' }, lastCheck: checked(42) },
      { id: 'connection:openai', group: 'model-key', name: 'OpenAI', kind: 'Model API key', provider: 'openai',
        state: 'works', stateText: 'Works', keys: 1, where: 'All projects', usedBy: ['Coding worker', 'Reviewer'], limit: { text: '$37 left' }, lastCheck: checked(8) },
      { id: 'connection:anthropic', group: 'model-key', name: 'Anthropic', kind: 'Model API key', provider: 'anthropic',
        state: 'needs-key', stateText: 'No active key', next: { action: 'add-key', label: 'Paste a key' }, where: 'Design' },
      search,
      { id: 'connection:github', group: 'service', name: 'GitHub', kind: 'Forge API key', provider: 'github',
        state: 'works', stateText: 'Works', where: 'All projects', keys: 1, lastCheck: checked(6) },
      { id: 'provider:meshy', group: 'service', name: 'Meshy', kind: '3D API key', provider: 'meshy',
        state: 'not-added', stateText: 'Not added', next: { action: 'add-connection', label: 'Add Meshy' } },
    ],
  };
}
