// Route health lines on Live (docs/designs/fleet-route-health.md, Fleet home line; T-FLT-1039 amendment): one line per
// route that is not healthy, `host · kind · account · project` with `state · last cause · next check in`, and one count
// line for the healthy routes. State, cause and next check come from route_health_list's stored rows, not from the client.
import { countdown } from '../format.ts';
import type { Tone } from '../states.ts';

export type RouteRow = { host: string; agentKind: string; account: string; project: string; state: string; share: number; lastCause: string; nextCheckAt?: string | null };
export type RouteLine = { key: string; name: string; fact: string; tone: Tone; trouble: boolean };

const ORDER: Record<string, number> = { down: 0, suspect: 1, recovering: 2 };
const TONE: Record<string, Tone> = { down: 'danger', suspect: 'attention', recovering: 'attention', healthy: 'success' };

/** The lines: unhealthy routes first (down, suspect, recovering), then "N routes healthy"; empty when Fleet observed no route. */
export function routeLines(rows: readonly RouteRow[], now: number, names: { account?: (id: string) => string | undefined; project?: (id: string) => string | undefined } = {}): RouteLine[] {
  const bad = rows.filter(r => r.state !== 'healthy').sort((a, b) => (ORDER[a.state] ?? 3) - (ORDER[b.state] ?? 3) || a.host.localeCompare(b.host));
  const out: RouteLine[] = bad.map(r => {
    const account = r.account ? names.account?.(r.account) ?? 'unnamed account' : 'no account';
    const project = r.project ? names.project?.(r.project) ?? r.project : 'no project';
    const next = r.nextCheckAt ? Date.parse(r.nextCheckAt) : NaN;
    const state = r.state === 'recovering' ? `recovering ${r.share}%` : r.state;
    const fact = [state, r.lastCause || 'cause unknown', Number.isFinite(next) ? (next <= now ? 'check due' : `next check ${countdown(next, now).text}`) : r.state === 'down' ? 'no check scheduled' : '']
      .filter(Boolean).join(' · ');
    return { key: [r.host, r.agentKind, r.account, r.project].join('|'), name: [r.host, r.agentKind, account, project].join(' · '), fact, tone: TONE[r.state] ?? 'neutral', trouble: r.state === 'down' };
  });
  const healthy = rows.length - bad.length;
  if (healthy > 0) out.push({ key: 'healthy', name: `${healthy} ${healthy === 1 ? 'route' : 'routes'} healthy`, fact: 'all work', tone: 'success', trouble: false });
  return out;
}
