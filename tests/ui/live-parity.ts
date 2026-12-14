// /live parity (T-FLT-1039): a number shown on Live must equal the number of the same source the reports use (ops or the DB).
// A difference over 1% fails; a confirmed zero must show zero; an unavailable source must show its reason, never "0" or "?".
export type Reading = { label: string; shown: number | null; reason?: string | null; expected: number | null };
export const TOLERANCE = 0.01;

/** The failures of one set of readings, empty when Live tells the truth. */
export function parityFailures(readings: readonly Reading[]): string[] {
  const out: string[] = [];
  for (const r of readings) {
    if (r.expected === null) { if (r.shown !== null) out.push(`${r.label}: shows ${r.shown} but the source is unavailable`); continue; }
    if (r.shown === null) { if (!r.reason) out.push(`${r.label}: unavailable without a reason, source says ${r.expected}`); else out.push(`${r.label}: shows only "${r.reason}", source says ${r.expected}`); continue; }
    if (r.expected === 0 ? r.shown !== 0 : Math.abs(r.shown - r.expected) / Math.abs(r.expected) > TOLERANCE) out.push(`${r.label}: shows ${r.shown}, source says ${r.expected}`);
  }
  return out;
}

/** The number in a figure's text: "7.2k" is 7200, "$12.50" is 12.5, "–" is null. */
export function shownNumber(text: string): number | null {
  const m = /(-?\d[\d,]*(?:\.\d+)?)\s*([kKmMbB])?/.exec(text.replace(/ /g, ' '));
  if (!m) return null;
  return Number(m[1].replace(/,/g, '')) * ({ k: 1e3, m: 1e6, b: 1e9 } as Record<string, number>)[(m[2] ?? '').toLowerCase()] || Number(m[1].replace(/,/g, ''));
}
