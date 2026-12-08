// Invented operation replies. Times displayed in these scenes are UTC+7.
const gib = 1024 ** 3;
const at = (minute: number) => `2026-12-08T10:${minute}:00Z`;
export const memoryWindow = {
  signal: 'memory', fromMs: Date.parse(at(18)), toMs: Date.parse(at(24)),
} as const;
const samples = [
  [14, 8.8, 1.2, 0, 1.2, 0.4, 92],
  [15, 8.1, 1.2, 0, 1.4, 0.4, 92],
  [16, 7.2, 1.5, 1, 1.3, 0.4, 92],
  [18, 3.2, 3.0, 6, 1.5, 0.5, 91],
  [19, 2.4, 4.4, 8, 1.4, 0.7, 91],
  [20, 1.5, 5.3, 10, 1.6, 0.8, 91],
  [21, 1.2, 5.7, 12, 1.8, 0.8, 91],
  [22, 1.4, 5.8, 11, 1.7, 0.8, 91],
  [23, 1.6, 5.9, 10, 1.7, 0.8, 91],
  [24, 1.8, 6.0, 9, 1.8, 0.8, 91],
] as const;
export const hostHealth = {
  hostId: 'pds20',
  fromMs: Date.parse(at(14)), toMs: Date.parse(at(24)),
  pressure: [memoryWindow],
  points: samples.map(([minute, free, swap, memory, cpu, io, disk]) => ({
    at: at(minute), memFree: free * gib, swapUsed: swap * gib, swapTotal: 8 * gib,
    memorySomeAvg10: memory, cpuSomeAvg10: cpu, ioSomeAvg10: io, workDiskFree: disk * gib,
    topRss: [{ command: 'edge-runtime', residentBytes: 7.2 * gib }, { command: 'postgres', residentBytes: 3.1 * gib }],
  })),
};
export const execution = {
  title: 'Verify database migrations', state: 'failed', reason: 'Timed out',
  startedAt: Date.parse(at(16)), endedAt: Date.parse(at(23)),
} as const;
export const ciJob = {
  title: 'Integration · Database shard 2', workflow: 'Merge request checks',
  state: 'failed', reason: 'Timed out', startedAt: Date.parse(at(20)), endedAt: Date.parse(at(25)),
} as const;
export const executionPressure = {
  hostId: hostHealth.hostId, failureClassification: 'host_pressure_overlap',
  pressure: [{ ...memoryWindow, toMs: execution.endedAt }],
} as const;
export const ciPressure = {
  jobId: 61999, status: 'failed', failureReason: 'Timed out',
  hostPressure: { hostId: hostHealth.hostId, pressure: [{ ...memoryWindow, fromMs: ciJob.startedAt }] },
} as const;
