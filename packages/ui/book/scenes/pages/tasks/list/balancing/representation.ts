import { percent, states } from '../../../../../../src/index.ts';
import { accounts, evidenceTime, hosts, pausedHost, snapshotAt, type Account, type Host } from './fixture.ts';

export const quotaViews = [
  { id: 'interval', label: 'Selected interval' },
  { id: 'last-recorded', label: 'Last recorded' },
  { id: 'confirmed-fixture', label: 'Confirmed fixture' },
] as const;
export type QuotaMode = typeof quotaViews[number]['id'];

export function quotaMode(path: string): QuotaMode {
  const value = new URLSearchParams(path.split('?')[1]).get('quota');
  return quotaViews.find(option => option.id === value)?.id ?? 'interval';
}

export function quotaPath(path: string, mode: QuotaMode) {
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  if (mode === 'interval') params.delete('quota');
  else params.set('quota', mode);
  return base + (params.size ? '?' + params : '');
}

const displayTime = (at: string) => evidenceTime(at, {
  day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', second: '2-digit',
});
export function accountSummary(account: Account, stale = false, mode: QuotaMode = 'interval') {
  const confirmed = mode === 'confirmed-fixture' && !stale && account.name === 'sample-claude';
  const windows = account.quotaWindows.map(window => ({
    label: window.period === 'weekly-fable' ? 'Weekly Fable' : 'Weekly',
    left: window.percentRemaining, used: window.percentUsed,
    readAt: window.lastReadingAt, resetAt: window.resetsAt,
    source: 'Measured · subscription_limits',
    observed: displayTime(window.lastReadingAt), reset: displayTime(window.resetsAt),
    freshness: confirmed && window.period === 'weekly' ? 'Synthetic confirmation'
      : stale ? 'Stale fixture · retained reading'
      : 'Last recorded · ' + (Date.parse(snapshotAt) - Date.parse(window.lastReadingAt) < 60000 ? '<1 min before packet'
        : Math.floor((Date.parse(snapshotAt) - Date.parse(window.lastReadingAt)) / 60000) + ' min before packet'),
  }));
  const eligibilityState = confirmed ? 'weeklyExhausted' as const : 'unknown' as const;
  return {
    policy: account.intake === 'unknown' ? 'Unknown' : states.subscription[account.intake].label,
    eligibility: states.placementEligibility[eligibilityState].label,
    eligibilityState,
    coverage: confirmed ? 'Synthetic weekly confirmation'
      : !windows.length ? 'No quota reading in packet'
      : mode === 'last-recorded' ? 'Measured · last recorded'
      : 'Selected interval unverified',
    outsideSelection: windows.length > 0 && !confirmed,
    windows,
  };
}

export const windowQuota = (window: { left: number }) => percent(window.left, 100).text + ' left';

export function hostSummary(host: Host, stale = false) {
  const paused = host.intake === 'New work paused';
  return {
    contact: host.contactFresh === false ? 'Stale · online status unknown'
      : stale ? 'Unconfirmed · stale fixture'
      : states.host[host.runtime].label + (host.fixture && !paused ? ' · fixture' : ''),
    readiness: stale ? 'Unknown' : host.ready,
    admission: stale ? 'Unknown' : host.intake,
    paused: !stale && paused,
  };
}

export function slotBasis(host: Host, stale = false) {
  return host.fixture ? 'Fixture slots' : stale || host.contactFresh === false ? 'Last reported slots' : 'Observed slots';
}

export const findHost = (name: string, paused: boolean) =>
  paused && name === pausedHost.name ? pausedHost : hosts.find(host => host.name === name);
export const accountId = (account: Account) => new URL(account.ownerHref).pathname.split('/').at(-1)!;
export const findAccount = (id?: string, code?: string) => accounts.find(account => accountId(account) === id || account.name === code);
