export type TriggerState = 'overdue' | 'runaway' | 'scheduled' | 'unknown' | 'manual' | 'paused';

export type TriggerRow = {
  key: string;
  name: string;
  target: string;
  cadence: string;
  state: TriggerState;
  lastFire: string;
  evidence: string;
  owner?: string;
};

export type TriggerOverview = { rows: TriggerRow[] };

// Invented preview observations. These examples do not define detection thresholds.
export const triggerFixture: TriggerOverview = {
  rows: [
    { key: 'review-sync', name: 'Review sync', target: 'Release manager', cadence: 'Every 5 min', state: 'runaway',
      lastFire: '1 min ago', evidence: '24 wakes in 10 min. The configured interval is 5 min.', owner: 'HAL0' },
    { key: 'queue-check', name: 'Queue check', target: 'Delivery watch', cadence: 'Every 15 min', state: 'overdue',
      lastFire: '1 h ago', evidence: 'The scheduler is reporting. It missed three checks for this trigger.', owner: 'HAL0' },
    { key: 'morning-digest', name: 'Morning digest', target: 'Ops digest', cadence: 'Daily at 09:00', state: 'scheduled',
      lastFire: '4 h ago', evidence: 'Last wake completed. Next wake tomorrow at 09:00 (UTC+7).' },
    { key: 'mirror-check', name: 'Mirror check', target: 'Repository watch', cadence: 'Every 30 min', state: 'unknown',
      lastFire: 'Unknown', evidence: 'Fleet could not read this trigger’s recent scheduler history.' },
    { key: 'handoff-summary', name: 'Handoff summary', target: 'Release desk', cadence: 'On demand', state: 'manual',
      lastFire: 'Yesterday', evidence: 'Runs only when requested.' },
    { key: 'nightly-report', name: 'Nightly report', target: 'Reporting', cadence: 'Daily at 02:00', state: 'paused',
      lastFire: '2 Dec', evidence: 'The schedule is paused.' }
  ]
};
