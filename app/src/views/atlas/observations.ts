import { action, key, type Mark } from './model.ts';

export const colonyPrefix = 'operation:';

export function singletonBuckets(all: readonly Mark[]) {
  const runs = Object.groupBy(all, r => key(r, 'runs'));
  const isolated = Object.values(runs).flatMap(rows =>
    rows?.length === 1 && rows[0].run && rows[0].tool && rows[0].outcome === 'ok'
      && rows[0].read === true ? rows : []);
  return Object.entries(Object.groupBy(isolated, r => colonyPrefix + r.tool))
    .filter((entry): entry is [string, Mark[]] => !!entry[1] && entry[1].length > 1);
}

export function uniqueSuffixes(rows: readonly Mark[]) {
  const runs = [...new Set(rows.flatMap(r => r.run ? [r.run] : []))];
  const bySuffix = Object.groupBy(runs, id => id.slice(-4));
  return new Map(runs.map(id => {
    const peers = bySuffix[id.slice(-4)] ?? [];
    let length = 4;
    while (length < id.length && peers.some(peer => peer !== id && peer.slice(-length) === id.slice(-length))) length++;
    return [id, id.slice(-length)] as const;
  }));
}
export const consequence = (r: Mark) =>
  r.outcome === 'error' ? 'Error' : r.outcome === 'refused' ? 'Refused' : '';
export const access = (r: Mark) => r.read === true ? 'Read' : r.read === false ? 'Change' : '';
export const context = (r: Mark) => r.task ?? r.host ?? r.fact.conversationCode ?? r.actor;
export const rowOperation = (r: Mark) => action(r) + (consequence(r) ? ' · ' + consequence(r) : '');

export function runCaption(rows: readonly Mark[], name: string, suffix?: string) {
  const special = rows.find(r => consequence(r)) ?? (rows.length === 1 && rows[0].read === false ? rows[0] : undefined);
  if (!rows[0].run) return { label: name + ' ×' + rows.length, priority: 5 };
  if (rows.length > 1) {
    const place = rows.find(r => r.task)?.task ?? rows.find(r => r.host)?.host ?? 'Run';
    return { label: [place, suffix].filter(Boolean).join(' · '), priority: special ? 8 : 4, quiet: true };
  }
  const r = rows[0];
  const failure = r.outcome === 'error';
  return {
    label: [r.tool ?? action(r), suffix, r.outcome === 'refused' ? consequence(r) : ''].filter(Boolean).join(' · '),
    priority: special ? consequence(r) ? 8 : 6 : 0,
    failure,
  };
}
