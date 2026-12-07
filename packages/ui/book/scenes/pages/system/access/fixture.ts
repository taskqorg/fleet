import type { AccessItem, AccessStatus } from '../../../../../src/index.ts';

export function accessFixture(clock: number): AccessStatus {
  const at = (minutes: number) => clock - minutes * 60_000;
  const checked = (minutes: number, ok = true, text = 'Verified') => ({ at: at(minutes), ok, text });
  const host = (hostId: string, readiness: string, stateText: string, observedAt?: number, reason?: string) =>
    ({ hostId, binding: `binding-${hostId}`, readiness, stateText, observedAt, reason });

  const codex: AccessItem = {
    id: 'account:studio-codex', group: 'subscription', name: 'Studio Codex', kind: 'ChatGPT login', provider: 'codex',
    state: 'works', stateText: 'Works on Workshop, Studio Mac and Windows',
    hosts: [host('Workshop', 'ready', 'Verified', at(7)), host('Studio Mac', 'ready', 'Verified', at(11)), host('Windows', 'ready', 'Verified', at(24))],
    usedBy: ['Coding worker', 'Reviewer', 'Fleet PM'], limit: { text: '72% left' }, lastCheck: checked(7),
  };

  const claude: AccessItem = {
    id: 'account:studio-claude', group: 'subscription', name: 'Studio Claude', kind: 'Claude login', provider: 'claude',
    state: 'failing', stateText: 'Needs attention on Windows', holder: 'designer@example.invalid',
    hosts: [host('Workshop', 'ready', 'Verified', at(12)), host('Windows', 'unavailable', 'The provider requires sign-in', at(31), 'auth-expired'),
      host('Remote Linux', 'unknown', 'Awaiting a verified provider check')],
    usedBy: ['Designer', 'Reviewer'], limit: { text: '48% left' }, lastCheck: checked(12, false, 'Windows needs sign-in'),
  };

  const search: AccessItem = {
    id: 'connection:search', group: 'service', name: 'Tavily', kind: 'Search API key', provider: 'tavily',
    state: 'failing', stateText: 'Monthly credits used up', holder: 'designer@example.invalid',
    keys: 1, limit: { text: '0 credits left' }, lastCheck: checked(19, false, 'Monthly credits used up'),
    next: { action: 'billing', label: 'Top up or upgrade the plan', url: 'https://example.invalid/billing' },
  };

  return {
    checkedAt: clock, managesMachines: true, machineGrants: [], counts: { works: 4, needYou: 3, notAdded: 1 },
    items: [
      claude, codex,
      { id: 'account:gemini', group: 'subscription', name: 'Research Gemini', kind: 'Google login', provider: 'gemini',
        state: 'works', stateText: 'Works on Workshop', hosts: [host('Workshop', 'ready', 'Verified', at(42))], lastCheck: checked(42) },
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
