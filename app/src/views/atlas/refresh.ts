import type { Ops } from '../../api.ts';

export type AtlasRequest = Ops['atlas_view']['request'];
export type AtlasReply = Ops['atlas_view']['reply'];
type Fact = AtlasReply['facts'][number];
type Source = Fact['source'];

export const dayMs = 24 * 60 * 60_000;
export const atlasFullRefreshMs = 10 * 60_000;

export type AtlasRefreshState = {
  base: AtlasReply | null;
  fullAt: number;
  goodAt: number;
};

export function atlasComplete(reply: AtlasReply | null | undefined): reply is AtlasReply {
  return !!reply && reply.sources.length > 0 && reply.sources.every(source => source.state === 'complete');
}

export function joinAtlasReply(held: AtlasReply, fresh: AtlasReply): AtlasReply {
  const cutoff = fresh.at - dayMs;
  const byId = new Map<string, Fact>();
  for (const fact of held.facts) {
    if (fact.at >= cutoff) byId.set(fact.id, fact);
  }
  for (const fact of fresh.facts) {
    if (fact.at >= cutoff) byId.set(fact.id, fact);
  }
  const facts = [...byId.values()];
  const stats = new Map<Source, { count: number; latestAt?: number }>();
  for (const fact of facts) {
    const entry = stats.get(fact.source);
    if (!entry) stats.set(fact.source, { count: 1, latestAt: fact.at });
    else {
      entry.count++;
      if (entry.latestAt === undefined || fact.at > entry.latestAt) entry.latestAt = fact.at;
    }
  }
  const joinedSources = fresh.sources.map(read => {
    if (read.state === 'unavailable') return { source: read.source, state: read.state };
    const stat = stats.get(read.source);
    return {
      source: read.source,
      state: read.state,
      count: stat?.count ?? 0,
      ...(stat?.latestAt !== undefined ? { latestAt: stat.latestAt } : {}),
    };
  });
  return { at: fresh.at, facts, sources: joinedSources };
}

export function useShortAtlasWindow(
  state: AtlasRefreshState,
  req: AtlasRequest,
  fixedWindow: boolean,
  now: number,
): boolean {
  return req.day === true && req.until === undefined && !fixedWindow &&
    atlasComplete(state.base) &&
    now - state.fullAt < atlasFullRefreshMs &&
    now - state.goodAt < atlasFullRefreshMs;
}

export async function readAtlasWindow(
  state: AtlasRefreshState,
  req: AtlasRequest,
  fixedWindow: boolean,
  fetchReply: (request: AtlasRequest) => Promise<AtlasReply>,
  now: () => number = Date.now,
): Promise<AtlasReply> {
  const started = now();
  if (useShortAtlasWindow(state, req, fixedWindow, started)) {
    const { day: _day, until: _until, ...shortReq } = req;
    const partial = await fetchReply(shortReq);
    const finished = now();
    if (atlasComplete(partial) && state.base && finished - state.goodAt < atlasFullRefreshMs) {
      const joined = joinAtlasReply(state.base, partial);
      state.base = joined;
      state.goodAt = finished;
      return joined;
    }
    state.base = null;
  }
  const full = await fetchReply(req);
  const finished = now();
  if (req.day === true && req.until === undefined && !fixedWindow && atlasComplete(full)) {
    state.base = full;
    state.fullAt = finished;
    state.goodAt = finished;
  } else {
    state.base = null;
  }
  return full;
}
