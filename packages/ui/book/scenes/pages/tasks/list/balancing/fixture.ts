import readback from './readback.json';

export type Host = {
  name: string;
  platform: string;
  runtime: 'online' | 'offline';
  ready: 'Ready' | 'Overloaded' | 'Unknown';
  intake: 'Eligible' | 'Spare' | 'New work paused' | 'Unknown';
  used: number | null;
  cap: number | null;
  contactFresh?: boolean;
  fixture?: boolean;
  lastContact: string;
  contactAt?: string;
  why: string;
};

const platformByHost: Record<string, string> = { 'sample-linux': 'Linux', 'sample-win': 'Windows', 'sample-mac': 'macOS' };
export const snapshotAt = readback.asOfUtc;
export const placementReadback = readback.placementExamples[0];
export const evidenceTime = (date: string, options: Intl.DateTimeFormatOptions = { hour: '2-digit', minute: '2-digit', second: '2-digit' }) =>
  new Intl.DateTimeFormat('en-GB', { ...options, timeZone: 'Asia/Bangkok' }).format(new Date(date));

export const hosts: Host[] = [
  ...readback.hostReads.map((record): Host => ({
    name: record.host, platform: platformByHost[record.host], runtime: 'online', contactFresh: record.contactFresh,
    ready: 'Unknown', intake: 'Unknown', used: record.reportedRunning, cap: record.limit,
    lastContact: evidenceTime(record.lastSeenAt), contactAt: record.lastSeenAt,
    why: record.contactFresh ? 'The host reported slots. Readiness and intake were absent from the packet.'
      : 'Contact was stale. The reported running count is historical. Current occupancy, limit and intake are unknown.',
  })),
  { name: 'studio-linux', platform: 'Linux', runtime: 'offline', ready: 'Unknown', intake: 'Unknown', used: null,
    cap: 4, lastContact: '18:47:09', fixture: true, why: 'Offline fixture. Current occupancy and intake are unknown.' },
];

export type Account = {
  name: string;
  provider: string;
  intake: 'all' | 'paused' | 'unknown';
  ownerHref: string;
  harness: 'codex' | 'claude' | 'antigravity';
  work: string;
  projects: string;
  bindingCount: number;
  quotaWindows: typeof readback.accountReads[number]['quotaWindows'];
};

function accountHref(id: string) {
  return 'https://fleet.example.invalid/system/accounts/' + id;
}
export function hostHref(name: string) {
  return name === 'studio-linux' ? undefined : 'https://fleet.example.invalid/system/hosts/' + encodeURIComponent(name);
}

const providers = { codex: 'OpenAI', claude: 'Anthropic', antigravity: 'Google' };
const practice = {
  codex: 'Codex · supported models depend on the login',
  claude: 'Claude · availability depends on the quota window and login',
  antigravity: 'Antigravity · readiness by binding is unobserved',
};
const observedAccounts: readonly (string & keyof typeof readback.accountIds)[] = [
  'sample-secondary', 'sample-codex-linux', 'sample-claude', 'sample-antigravity',
  'sample-primary', 'sample-graph-linux', 'sample-codex-win',
];
export const accounts: Account[] = observedAccounts.map(name => {
  const row = readback.accountReads.find(record => record.name === name)!;
  const harness = row.harness as Account['harness'];
  return {
    name, harness, provider: providers[harness], intake: row.intake === 'all' ? 'all' : 'unknown',
    ownerHref: accountHref(readback.accountIds[name]), work: practice[harness], projects: 'Unconfirmed',
    bindingCount: row.hostBindingCount, quotaWindows: row.quotaWindows,
  };
});

export const pausedHost: Host = {
  ...hosts[2], fixture: true, runtime: 'online', ready: 'Ready', intake: 'New work paused', used: 2,
  why: 'Maintenance fixture. Two synthetic active processes continue. Proposed resume at 21:00.',
};

export const baseline = 'https://fleet.example.invalid/api/results/00000000-0000-4000-8000-0000000001f4/preview#/system/balancing-paused';
export const reuseReview = 'https://fleet.example.invalid/results/00000000-0000-4000-8000-0000000001f5';
export const waitingTaskHref = 'https://fleet.example.invalid/projects/FLT/tasks/T-FLT-8141';
export const waitingTaskTitle = 'Review the sample delivery workflow';
export const taskHref = 'https://fleet.example.invalid/projects/FLT/tasks/T-FLT-8142';
export const projectHref = 'https://fleet.example.invalid/projects/FLT';
export const liveEvidence = 'https://fleet.example.invalid/results/00000000-0000-4000-8000-0000000001f6';
export const liveDecision = 'https://fleet.example.invalid/executions/00000000-0000-4000-8000-0000000001f7';
export const live = 'https://fleet.example.invalid/live';

export const states = [
  { path: '/system/balancing', label: 'Overview' },
  { path: '/system/balancing-paused', label: 'Paused host' },
  { path: '/system/balancing-scoped', label: 'Project scoped' },
  { path: '/system/balancing-readonly', label: 'Read-only' },
  { path: '/system/balancing-stale', label: 'Stale data' },
  { path: '/system/balancing-empty', label: 'Empty' },
  { path: '/system/balancing-draft', label: 'Unsent draft' },
] as const;

export const fleetOrigin = 'https://fleet.example.invalid';
export const runPath = new URL(liveDecision).pathname;
export const runId = runPath.split('/').at(-1)!;
export const runAt = '2026-12-06T19:44:00+07:00';
export const rehearsalPath = (path: string) => path + '?pilot=balancing-reuse';
export const hostComparison = rehearsalPath('/system/hosts');
export const accountComparison = rehearsalPath('/system/accounts');
export const resourceComparison = '/system/balancing-compare';

export type OwnerSample = { kind: 'host'; host: Host } | { kind: 'account'; account: Account } | { kind: 'execution' | 'task' | 'project'; href: string };
export const ownerSamples: Record<string, OwnerSample> = {
  ...Object.fromEntries(hosts.filter(h => hostHref(h.name)).map(host => [rehearsalPath(new URL(hostHref(host.name)!).pathname), { kind: 'host', host }])),
  ...Object.fromEntries(accounts.map(account => [rehearsalPath(new URL(account.ownerHref).pathname), { kind: 'account', account }])),
  [rehearsalPath(runPath)]: { kind: 'execution', href: liveDecision },
  '/projects/FLT?pilot=balancing-reuse': { kind: 'project', href: projectHref },
  '/projects/FLT/tasks/T-FLT-8142?pilot=balancing-reuse': { kind: 'task', href: taskHref },
};

export const sameShellRoutes = [hostComparison, accountComparison, resourceComparison, ...Object.keys(ownerSamples)];
