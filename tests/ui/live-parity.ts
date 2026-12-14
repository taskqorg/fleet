// /live parity (T-FLT-1039): a number shown on Live must equal the number of the same source the reports use (ops or the DB).
// A difference over 1% fails; a confirmed zero must show zero; an unavailable source must show its reason, never "0" or "?".
import { execFileSync } from 'node:child_process';

/** atLeast: the page marks its number as a lower bound ("at least N"); it passes while it does not exceed the source. */
export type Reading = { label: string; shown: number | null; reason?: string | null; expected: number | null; atLeast?: boolean;
  /** Absolute slack for a figure that moves between the page read and the source read (busy slots), on top of 1%. */
  slack?: number };
export const TOLERANCE = 0.01;
/** A lower bound ("at least N") passes only from this share of the source up. */
export const LOWER_BOUND_FLOOR = 0.5;

/** The failures of one set of readings, empty when Live tells the truth. */
export function parityFailures(readings: readonly Reading[]): string[] {
  const out: string[] = [];
  for (const r of readings) {
    if (r.expected === null) {
      if (r.shown !== null) out.push(`${r.label}: shows ${r.shown} but the source is unavailable`);
      else if (!r.reason) out.push(`${r.label}: unavailable without a reason`);
      continue;
    }
    if (r.shown === null) { out.push(`${r.label}: shows ${r.reason ? `only "${r.reason}"` : 'nothing'}, source says ${r.expected}`); continue; }
    // A lower bound must not exceed the source, and must not be far under it: at least half (LOWER_BOUND_FLOOR), never 0 against a positive source.
    if (r.atLeast) {
      if (r.shown > r.expected * (1 + TOLERANCE)) out.push(`${r.label}: shows at least ${r.shown}, source says ${r.expected}`);
      else if (r.expected > 0 && (r.shown === 0 || r.shown < r.expected * LOWER_BOUND_FLOOR)) out.push(`${r.label}: shows at least ${r.shown}, too far under the source's ${r.expected}`);
      continue;
    }
    const off = Math.abs(r.shown - r.expected);
    if (off > (r.slack ?? 0) && (r.expected === 0 || off / Math.abs(r.expected) > TOLERANCE)) out.push(`${r.label}: shows ${r.shown}, source says ${r.expected}`);
  }
  return out;
}

const UNITS: Record<string, number> = { k: 1e3, m: 1e6, b: 1e9 };
/** The number in a figure's text: "7.2k" is 7200, "$12.50" is 12.5, "–" is null. */
export function shownNumber(text: string): number | null {
  const m = /^[^\d-]{0,2}(-?\d+(?:\.\d+)?(?:e[+-]?\d+)?)([kKmMbB])?(?![a-zA-Z])/.exec(text.split(', ')[0].trim());
  return m ? Number(m[1]) * (UNITS[(m[2] ?? '').toLowerCase()] ?? 1) : null;
}

/** Readings from the figure tiles' accessible names on /live (`Label: [at least ]value[ of N], sub[, stale]` or `Label: unknown, reason`), matched with the source's numbers by label. */
export function readFigures(names: readonly string[], source: Record<string, number | null>, slack: Record<string, number> = {}): Reading[] {
  return Object.entries(source).map(([label, expected]): Reading => ({ ...readFigure(names, label, expected), ...(slack[label] ? { slack: slack[label] } : {}) }));
}

function readFigure(names: readonly string[], label: string, expected: number | null): Reading {
  const name = names.find(n => n.startsWith(label + ': '));
  if (!name) return { label, shown: null, reason: null, expected };
  let rest = name.slice(label.length + 2).replace(/, stale$/, '');
  const atLeast = rest.startsWith('at least ');
  if (atLeast) rest = rest.slice('at least '.length);
  if (rest.startsWith('unknown')) return { label, shown: null, reason: rest.replace(/^unknown,?\s*/, '') || null, expected };
  return { label, shown: shownNumber(rest.replace(/^(\S+) of \d+/, '$1')), reason: null, expected, ...(atLeast ? { atLeast } : {}) };
}

/** libpq environment for a postgres:// URL: the connection never appears in a command line or its error. */
export function pgEnv(url: string): Record<string, string> {
  const u = new URL(url);
  if (!/^postgres(ql)?:$/.test(u.protocol)) throw Error('the database URL must be postgres://');
  const env: Record<string, string> = {};
  if (u.hostname) env.PGHOST = decodeURIComponent(u.hostname);
  if (u.port) env.PGPORT = u.port;
  if (u.username) env.PGUSER = decodeURIComponent(u.username);
  if (u.password) env.PGPASSWORD = decodeURIComponent(u.password);
  const db = decodeURIComponent(u.pathname.replace(/^\//, ''));
  if (db) env.PGDATABASE = db;
  const ssl = u.searchParams.get('sslmode');
  if (ssl) env.PGSSLMODE = ssl;
  return env;
}

/** Text with URL userinfo and the given secrets replaced by [redacted]. */
export function scrubSecrets(text: string, secrets: readonly string[] = []): string {
  let out = text.replace(/([a-z][a-z0-9+.-]*:\/\/)[^\s/@]*@/gi, '$1[redacted]@');
  for (const s of secrets) if (s && s.length >= 3) out = out.split(s).join('[redacted]');
  return out;
}

/** Runs each query through psql over a read-only transaction, the connection passed in the environment only; a failure
 *  throws an error whose message carries no password, user or URL. One number (or null) per label. */
export function dbNumbers(url: string, queries: Record<string, string>, psql = 'psql'): Record<string, number | null> {
  const env = pgEnv(url);
  const secrets = [url, env.PGPASSWORD ?? '', env.PGUSER ?? ''];
  const out: Record<string, number | null> = {};
  for (const [label, sql] of Object.entries(queries)) {
    try {
      const text = execFileSync(psql, ['-XAtq', '-v', 'ON_ERROR_STOP=1', '-c', `SET default_transaction_read_only = on; ${sql}`],
        { encoding: 'utf8', env: { ...process.env, ...env }, stdio: ['ignore', 'pipe', 'pipe'] }).trim();
      out[label] = text === '' ? null : Number(text);
    } catch (e) {
      const stderr = String((e as { stderr?: unknown }).stderr ?? '').split('\n').find(l => l.trim()) ?? '';
      throw Error(scrubSecrets(`${label}: psql failed: ${stderr || String((e as Error).message).split('\n')[0]}`, secrets));
    }
  }
  return out;
}
