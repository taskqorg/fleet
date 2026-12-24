// The host and host-history shapes this scene reads: the subset of the hosts_list and live_host_history replies
// (contracts/ops-executions.schema.json, contracts/ops-telemetry.schema.json) the copied Live parts use. A preview may
// import only the scene and shared UI, so the scene keeps its own copy of the fields it shows.
export type HostProblem = { kind: string; route: string; status: number; location: string | null; detail: string };
export type HostLoad = {
  at: number; load1: number; cpus: number; memFree: number; memTotal: number;
  diskFree?: number; diskTotal?: number; diskSampleAt?: number;
};
export type HostRow = {
  id: string;
  configured: boolean;
  intake?: 'in' | 'out' | 'spare';
  executes?: boolean;
  concurrencyCap?: number;
  platform: string | null;
  lastSeenAt: number | null;
  capabilities: string[];
  problems: HostProblem[];
  runningByHarness: Record<string, number>;
  running: number;
  slots: unknown;
  queued: number;
  stores: string;
  version: string | null;
  autoUpdate: unknown;
  update: unknown;
  pollError?: { reason: string };
  harnessVersions?: { harness: string }[];
  slotLimit?: number | null;
  load?: HostLoad;
  disk?: { at: number; disk: { free: number; total: number } };
  diskCapacity?: { stale?: boolean; warning?: string };
};
export type LiveHostBucket = {
  starts: number; cpuLoadPct?: number; ramUsedPct?: number; diskFreeBytes?: number; diskTotalBytes?: number; diskSeverity?: string;
  swapUsedBytes?: number; swapTotalBytes?: number; swapPressure?: string;
};
export type LiveHostHistoryReply = { fromMs: number; bucketMs: number; hosts: { hostId: string; buckets: LiveHostBucket[] }[] };
