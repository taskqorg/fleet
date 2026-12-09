import type { Automation, Timer } from '../../../../../src/index.ts';

export const contextFixture: { timers: Timer[]; automations: Automation[] } = {
  timers: [
    { id: 'focus', schedule: 'Focus changes', text: 'Every 15s · Task, question, execution', readOnly: true },
    { id: 'check', schedule: 'Conversation check', text: 'Every 5m', readOnly: true },
  ],
  automations: [{ rule: 'Daily reconciliation', when: 'Daily at 09:00' }],
};
