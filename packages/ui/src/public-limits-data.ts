// Version 1 of the coordinator's public snapshot (go/coordinator/public_limits.go).
export type Reading = {
  period: string;
  pct: number | null;
  updatedMs: number | null;
  resetsMs: number | null;
  day: (number | null)[];
  week: (number | null)[];
};

type Month = {
  month: string;
  listPriceUsd: number | null;
  inputTokens: number | null;
  outputTokens: number | null;
  estimatedResets: number | null;
  partial: boolean;
};

const periods = {
  claude: ['weekly'],
  codex: ['weekly'],
  antigravity: ['5h-gemini-models', 'weekly-gemini-models', '5h-claude-and-gpt-models', 'weekly-claude-and-gpt-models'],
};
const statuses = ['Available', 'Host offline', 'Account re-auth pending', 'Unknown'] as const;

export type Subscription = {
  provider: keyof typeof periods;
  number: number;
  status: typeof statuses[number];
  windows: Reading[];
  months: Month[];
};

export type PublicLimitsSnapshot = { version: 1; generatedMs: number; accounts: Subscription[] };

const record = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === 'object' && !Array.isArray(value);
const nullableNumber = (value: unknown) => value === null || typeof value === 'number' && Number.isFinite(value);
const timestamp = (value: unknown) => typeof value === 'number' && Number.isInteger(value) && value > 0 && value <= 8.64e15;
const history = (value: unknown) => Array.isArray(value) && value.length === 22 && value.every(nullableNumber);

function validWindow(value: unknown, period: string) {
  return record(value) && value.period === period && nullableNumber(value.pct)
    && (value.updatedMs === null || timestamp(value.updatedMs)) && (value.resetsMs === null || timestamp(value.resetsMs))
    && history(value.day) && history(value.week);
}

function validMonth(value: unknown) {
  return record(value) && typeof value.month === 'string' && /^\d{4}-(0[1-9]|1[0-2])$/.test(value.month)
    && nullableNumber(value.listPriceUsd) && nullableNumber(value.inputTokens)
    && nullableNumber(value.outputTokens) && nullableNumber(value.estimatedResets) && typeof value.partial === 'boolean';
}

function validSubscription(value: unknown): value is Subscription {
  if (!record(value) || typeof value.provider !== 'string' || !Object.hasOwn(periods, value.provider)
    || typeof value.number !== 'number' || !Number.isSafeInteger(value.number) || value.number < 1
    || !statuses.some(status => status === value.status)) return false;

  const expected = periods[value.provider as keyof typeof periods];
  const windows = value.windows;
  return Array.isArray(windows) && windows.length === expected.length
    && expected.every((period, index) => validWindow(windows[index], period))
    && Array.isArray(value.months) && value.months.length === 2 && value.months.every(validMonth);
}

export function parsePublicLimits(value: unknown): PublicLimitsSnapshot {
  if (!record(value) || value.version !== 1 || !timestamp(value.generatedMs) || !Array.isArray(value.accounts)
    || !value.accounts.every(validSubscription)
    || new Set(value.accounts.map(account => `${account.provider}:${account.number}`)).size !== value.accounts.length) {
    throw new Error('Invalid public limits snapshot');
  }
  return value as PublicLimitsSnapshot;
}
