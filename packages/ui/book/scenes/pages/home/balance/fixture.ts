import type { BalanceLineData } from '../../../../../src/index.ts';

const running = [{ kind: 'Codex', account: 'main', count: 4 }, { kind: 'Antigravity', account: null, count: 2 }];
const out = ['Mac out until 18:00', 'Codex second out (99% used, reset 20:00)'];
export const attention: BalanceLineData = {
  now: 'Next: Codex main. Antigravity needs sign-in.',
  running, out, needsOwner: ['Finish Antigravity sign-in'],
};
export const states: Record<string, BalanceLineData | undefined> = {
  quiet: { now: 'Next new task goes to Antigravity.', running, out, needsOwner: [] },
  blocked: { now: 'New work waits because every eligible account is out.', running, out,
    needsOwner: ['Work waiting for an account'] },
  projected: { now: 'Next new task goes to Codex main.', running, out,
    needsOwner: ['Codex main may run out before reset'] },
  empty: { now: 'Next new task goes to Codex main.', running: [], out: [], needsOwner: [] },
  unknown: undefined,
};
