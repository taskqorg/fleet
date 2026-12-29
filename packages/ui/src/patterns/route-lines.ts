// "Where agents can work" on Live (docs/designs/fleet-route-health.md, The page): one line per route that is not healthy or
// has only passed its test, `host · kind · account · project` with `state · cause · tested · next test · what happens now`,
// and a count for the routes a run proved. Untried routes retain their names. Every fact is route_health_list's stored
// row: only a route proven by a run or a passing test is shown as healthy, and only a run's proof is shown as good.
import { causeText, moment } from '../format.ts';
import type { Tone } from '../states.ts';

export type RouteRow = { host: string; agentKind: string; account: string; project: string; state: string; lastCause: string; detail: string; provenBy: string; note: string; lastTestAt?: string | null; nextTestAt?: string | null };
export type RouteLine = { key: string; name: string; fact: string; tone: Tone; trouble: boolean };
export type RouteNames = { host?: (id: string) => string | undefined; account?: (id: string) => string | undefined; project?: (id: string) => string | undefined };

const ORDER: Record<string, number> = { down: 0, suspect: 1, healthy: 2 };

const routeName = (r: RouteRow, names: RouteNames): string => [names.host?.(r.host) ?? r.host, r.agentKind,
  r.account ? names.account?.(r.account) ?? 'unnamed account' : 'no account',
  r.project ? names.project?.(r.project) ?? r.project : 'no project'].join(' · ');

// The stored cause in words: what a test found, else the registered cause's sentence (a run's stored problem is a raw
// line, never shown).
const causeOfRoute = (r: RouteRow): string => r.detail && !r.detail.startsWith('preparation failed') ? r.detail : causeText(r.lastCause);

/** What the host's tile says about a route that is not healthy; the tile already names the host. */
export const routeTrouble = (r: RouteRow, names: RouteNames = {}): string =>
  [`${[r.agentKind, r.account && (names.account?.(r.account) ?? 'unnamed account'), r.project && (names.project?.(r.project) ?? r.project)].filter(Boolean).join(' · ')} is ${r.state}`, causeOfRoute(r)].filter(Boolean).join(': ');

/** The lines: down, suspect, passed a test only, then the counts; empty when Fleet observed no route.
 *  offset: the coordinator's clock minus the viewer's, so the times read on the viewer's clock, with the day when it is not today. */
export function routeLines(rows: readonly RouteRow[], now: number, offset: number, names: RouteNames = {}): RouteLine[] {
  const at = (t: string) => moment(Date.parse(t) - offset, now - offset);
  const shown = rows.filter(r => r.state !== 'healthy' || r.provenBy !== 'run')
    .sort((a, b) => (ORDER[a.state] ?? 3) - (ORDER[b.state] ?? 3) || a.host.localeCompare(b.host));
  const out: RouteLine[] = shown.map(r => {
    const next = r.nextTestAt ? Date.parse(r.nextTestAt) - offset : NaN;
    const fact = [r.state === 'healthy' ? (r.provenBy === 'test' ? 'Test only' : 'Untried') : r.state, r.state === 'healthy' ? '' : causeOfRoute(r), r.lastTestAt ? `tested ${at(r.lastTestAt)}` : '',
      Number.isFinite(next) ? `${next <= now - offset ? 'test due since' : 'next test'} ${at(r.nextTestAt!)}` : '', r.note].filter(Boolean).join(' · ');
    return { key: [r.host, r.agentKind, r.account, r.project].join('|'), name: routeName(r, names), fact,
      tone: r.state === 'down' ? 'danger' : r.state === 'suspect' ? 'attention' : 'neutral', trouble: r.state === 'down' };
  });
  const count = (n: number, key: string, text: string, tone: Tone) => { if (n > 0) out.push({ key, name: `${n} ${n === 1 ? 'route' : 'routes'} ${text}`, fact: '', tone, trouble: false }); };
  count(rows.filter(r => r.state === 'healthy' && r.provenBy === 'run').length, 'working', 'working', 'success');
  return out;
}
