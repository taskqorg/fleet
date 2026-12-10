import type { ReadinessFinding, SandboxProof } from '../../../../../src/index.ts';

export const clock = Date.parse('2026-12-09T13:23:00Z');
export const sandbox = {
  measuring: { state: 'not-measured', since: clock - 13 * 60_000 },
  passed: { state: 'passed', measuredAt: clock },
  failed: { state: 'failed', measuredAt: clock },
} satisfies Record<string, SandboxProof>;
export const access = '/system/access';
export const hostRoute = '/system/hosts/windows';

export const findings: ReadinessFinding[] = [
  {
    id: 'sign-in-unfinished', title: 'Claude sign-in expired', scope: 'windows · Fleet · Claude · Claude Work',
    actor: 'Subscription holder or Fleet owner', remedy: 'Start a new sign-in on windows.',
    href: access, label: 'Open Claude access',
  },
  {
    id: 'forge-login-missing', title: 'GitLab credentials missing', scope: 'windows · Tight · Codex · Codex Work',
    actor: 'Windows host administrator', remedy: 'Sign in to GitLab on windows.',
    href: access, label: 'Open GitLab access',
  },
  {
    id: 'quota-never-read', title: 'No quota reading yet', scope: 'windows · Fleet · Codex · Codex Work',
    actor: 'Subscription holder', remedy: 'Refresh the account in Access.',
    href: access, label: 'Open account access',
  },
  {
    id: 'worktree-unwritable', title: 'Worktree root is read-only', scope: 'windows · Tight · Claude · Claude Work',
    actor: 'Windows host administrator', remedy: 'Grant worktree-root write access to the executor account.',
    href: hostRoute, label: 'Open windows',
  },
];
