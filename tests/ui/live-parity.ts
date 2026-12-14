// /live parity (T-FLT-1039): a number shown on Live must equal the number of the same source the reports use (ops or the DB).
// A difference over 1% fails; a confirmed zero must show zero; an unavailable source must show its reason, never "0" or "?".
/** atLeast: the page marks its number as a lower bound ("at least N"); it passes while it does not exceed the source. */
export type Reading = { label: string; shown: number | null; reason?: string | null; expected: number | null; atLeast?: boolean };
export const TOLERANCE = 0.01;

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
    if (r.atLeast) { if (r.shown > r.expected * (1 + TOLERANCE)) out.push(`${r.label}: shows at least ${r.shown}, source says ${r.expected}`); continue; }
    if (r.expected === 0 ? r.shown !== 0 : Math.abs(r.shown - r.expected) / Math.abs(r.expected) > TOLERANCE) out.push(`${r.label}: shows ${r.shown}, source says ${r.expected}`);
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
export function readFigures(names: readonly string[], source: Record<string, number | null>): Reading[] {
  return Object.entries(source).map(([label, expected]) => {
    const name = names.find(n => n.startsWith(label + ': '));
    if (!name) return { label, shown: null, reason: null, expected };
    let rest = name.slice(label.length + 2).replace(/, stale$/, '');
    const atLeast = rest.startsWith('at least ');
    if (atLeast) rest = rest.slice('at least '.length);
    if (rest.startsWith('unknown')) return { label, shown: null, reason: rest.replace(/^unknown,?\s*/, '') || null, expected };
    return { label, shown: shownNumber(rest.replace(/^(\S+) of \d+/, '$1')), reason: null, expected, ...(atLeast ? { atLeast } : {}) };
  });
}
