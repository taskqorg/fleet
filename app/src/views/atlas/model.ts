import type { Ops } from '../../api.ts';
import { glossary, historyKinds } from '../../../../packages/ui/src/registry.ts';

export type AtlasReply = Ops['atlas_view']['reply'];
export type Fact = AtlasReply['facts'][number];
export type Source = Fact['source'];

export const dayMs = 24 * 60 * 60_000;
export const activityMs = 5 * 60_000;
export const noHost = 'No host recorded';
export const sources = {
  history: 'History',
  tools: 'Tools',
  coordinator: 'Coordinator',
} as const satisfies Record<Source, string>;

export type Mark = {
  fact: Fact;
  id: string;
  layer: typeof sources[Source];
  kind: string;
  outcome: Fact['outcome'];
  at: number;
  s?: number;
  ms?: number;
  verb: string;
  run?: string;
  task?: string;
  actor?: string;
  host?: string;
  app?: string;
  conversation?: string;
  experiment?: string;
  typ?: string;
  tool?: string;
  trace?: string;
  span?: string;
  parent?: string;
  route?: string;
  read?: boolean;
};

const adapters = {
  history: (f: Fact) => f.kind,
  tools: () => 'tool',
  coordinator: () => 'decision',
} satisfies Record<Source, (fact: Fact) => string>;

export function mergeAtlasReply(previous: AtlasReply, delta: AtlasReply): AtlasReply {
  const cutoff = delta.at - dayMs;
  const byId = new Map<string, Fact>();
  for (const fact of previous.facts) {
    if (fact.at >= cutoff) byId.set(fact.id, fact);
  }
  for (const fact of delta.facts) {
    if (fact.at >= cutoff) byId.set(fact.id, fact);
  }
  const facts = [...byId.values()];
  const summary = new Map<Source, { count: number; latestAt?: number }>();
  for (const fact of facts) {
    const cur = summary.get(fact.source);
    if (!cur) summary.set(fact.source, { count: 1, latestAt: fact.at });
    else {
      cur.count++;
      if (cur.latestAt === undefined || fact.at > cur.latestAt) cur.latestAt = fact.at;
    }
  }
  const mergedSources: AtlasReply['sources'] = delta.sources.map(read => {
    if (read.state === 'unavailable') return { source: read.source, state: 'unavailable' };
    const counts = summary.get(read.source);
    return counts
      ? { source: read.source, state: read.state, count: counts.count, latestAt: counts.latestAt }
      : { source: read.source, state: read.state, count: 0 };
  });
  return { at: delta.at, facts, sources: mergedSources };
}

export function marks(reply: AtlasReply): Mark[] {
  return reply.facts.flatMap(fact => {
    if (!Object.hasOwn(adapters, fact.source) || !Number.isFinite(fact.at)) return [];
    return [{
      fact,
      id: fact.id,
      layer: sources[fact.source],
      kind: adapters[fact.source](fact),
      at: fact.at,
      s: fact.start,
      ms: fact.durationMs,
      verb: fact.verb,
      outcome: fact.outcome,
      run: fact.runLabel,
      task: fact.taskCode,
      conversation: fact.sessionId,
      experiment: fact.experimentCode,
      typ: fact.type,
      actor: fact.actor,
      host: fact.host,
      app: fact.harness,
      tool: fact.operation,
      trace: fact.traceId,
      span: fact.spanId,
      parent: fact.parentSpanId,
      route: fact.route,
      read: fact.read,
    }];
  }).sort((a, b) => a.at - b.at || a.id.localeCompare(b.id, 'en', { numeric: true }));
}

export const outcomes = {
  ok: { name: 'OK', motion: 'returning', glyph: 'loop' },
  error: { name: 'Error', motion: 'breaking', glyph: 'break' },
  refused: { name: 'Refused', motion: 'rebound', glyph: 'stop' },
  cancelled: { name: 'Cancelled', motion: 'fade', glyph: 'slash' },
  running: { name: 'Running', motion: 'fade', glyph: 'dot' },
  waiting: { name: 'Waiting', motion: 'fade', glyph: 'dot' },
  observed: { name: 'Observed', motion: 'fade', glyph: 'dot' },
  unknown: { name: 'Unknown', motion: 'fade', glyph: 'dot' },
} as const satisfies Record<Fact['outcome'], { name: string; motion: string; glyph: string }>;

export const lensLabels = {
  events: 'Events', runs: 'Runs', streams: 'Streams', work: 'Work', task: 'Tasks', actor: 'Actors',
  host: 'Hosts', ops: 'Actions', experiment: 'Lab', conversation: glossary.conversation.label, app: 'Harness',
} as const;
export type Lens = keyof typeof lensLabels;

export function channelName(mark: Mark): string {
  if (mark.fact.source === 'tools') {
    const name = mark.tool?.split('/')[0];
    switch (name) {
      case 'commandExecution': return 'Commands';
      case 'imageView': return 'Images';
      case 'project-browser': return 'Browser';
      case 'fleet': return 'Fleet tools';
      default: return name ?? 'Tools';
    }
  }
  if (mark.fact.source === 'coordinator') {
    switch (mark.route) {
      case 'mcp.tool.dispatch': return 'MCP';
      case 'dispatch.command': return 'Dispatch';
      case 'POST /api/hosts/agent-tools': return 'Agent requests';
      case 'POST /api/hosts/project-operations': return 'Project ops';
      case 'POST /api/hosts/artifacts/reserve': return 'Reservations';
      default: return mark.route ?? 'Coordinator';
    }
  }
  return mark.task ?? mark.tool ?? kindLabel(mark);
}

export type Family = {
  when: (mark: Mark) => boolean;
  group: (mark: Mark) => string;
  form: string;
  tone?: string;
};
const fallback: Family = { when: () => true, group: channelName, form: 'branch' };

const families: readonly Family[] = [
  { when: r => r.typ === 'pipeline_run', group: r => r.run ?? 'Pipeline runs', form: 'branch', tone: 'conversation' },
  { when: r => r.typ === 'pipeline_step', group: r => r.run ?? 'Pipeline steps', form: 'branch', tone: 'conversation' },
  { when: r => r.kind === 'lab' || !!r.fact.experimentId, group: r => r.experiment ?? 'Lab', form: 'branch', tone: 'lab' },
  { when: r => r.layer === 'Coordinator', group: channelName, form: 'hive', tone: 'delivery' },
  { when: r => r.layer === 'Tools', group: channelName, form: 'seed', tone: 'run' },
  { when: r => !!r.task, group: channelName, form: 'clock', tone: 'task' },
  { when: r => r.kind === 'call' && r.read === true, group: channelName, form: 'seed', tone: 'call' },
  { when: r => r.kind === 'call', group: channelName, form: 'hive', tone: 'question' },
];

export function grammar(extensions: readonly Family[] = []) {
  const rules = [...extensions, ...families];
  return (r: Mark) => rules.find(family => family.when(r)) ?? fallback;
}

export const family = grammar();

export function familyTone(r: Mark, classify = family): string {
  return classify(r).tone ?? (r.task ? 'task' : r.conversation ? 'run' : r.read ? 'call' : r.kind);
}

const toneTokens: Readonly<Record<string, string>> = {
  run: 'id-sky',
  call: 'id-teal',
  lab: 'id-rose',
  task: 'id-violet',
  question: 'attention-fg',
  conversation: 'id-sand',
  delivery: 'id-lime',
  failed: 'danger-fg',
  waiting: 'attention-fg',
};

export const tone = (key: string) => `var(--${Object.hasOwn(toneTokens, key) ? toneTokens[key] : 'fg-muted'})`;

export function kindLabel(r: Mark): string {
  if (r.typ === 'pipeline_run') return 'Pipeline run';
  if (r.typ === 'pipeline_step') return 'Pipeline step';
  const kind = historyKinds[r.kind as keyof typeof historyKinds];
  if (kind && 'label' in kind) return kind.label;
  if (kind && 'term' in kind) return glossary[kind.term as keyof typeof glossary].label;
  return r.layer === 'History' ? 'Event' : r.layer === 'Tools' ? 'Tool' : 'Coordinator';
}

function eventGroup(r: Mark): string {
  const labels: Record<string, string> = {
    run: 'Runs', call: 'Hub calls', task: 'Tasks', conversation: 'Conversations', question: 'Questions',
    lab: 'Lab', delivery: 'Delivery', problem: 'Problems', release: 'Releases', access: 'Access', settings: 'Settings',
    tool: 'Tools', decision: 'Coordinator',
  };
  return labels[r.kind] ?? kindLabel(r);
}

export function action(r: Mark): string {
  return r.tool || r.route || kindLabel(r) + ' · ' + r.verb;
}

export function key(r: Mark, lens: Lens, classify = family): string {
  switch (lens) {
    case 'events': return eventGroup(r);
    case 'host': return r.host ?? noHost;
    case 'runs': return r.run ?? r.layer;
    case 'streams': return classify(r).group(r);
    case 'work': return r.task ?? r.tool ?? kindLabel(r);
    case 'ops': return action(r);
    case 'conversation': return value(r, 'conversation') ?? 'Unspecified';
    default: return r[lens] ?? 'Unspecified';
  }
}

export type Focus = { lens: Lens; key: string };
export type ConditionField = 'tool' | 'host' | 'actor' | 'task' | 'layer' | 'outcome' | 'app' | 'run' | 'experiment' | 'conversation';
export const fields: Record<ConditionField, string> = {
  tool: glossary.operation.label,
  outcome: glossary.outcome.label,
  layer: 'Source',
  task: 'Task',
  run: 'Run',
  actor: 'Agent',
  host: 'Host',
  app: 'Harness',
  experiment: 'Experiment',
  conversation: glossary.conversation.label,
};

export function value(r: Mark, field: ConditionField): string | undefined {
  if (field === 'host') return r.host ?? noHost;
  if (field === 'outcome') return r.outcome === 'error' ? 'Failed' : outcomes[r.outcome]?.name;
  if (field === 'tool') return r.tool;
  if (field === 'conversation') return r.conversation ? r.fact.conversationCode ?? 'Conversation' : undefined;
  return r[field];
}

export type Condition = { field: ConditionField; value: string; exclude?: boolean };
export const matches = (r: Mark, focus?: Focus) => !focus || key(r, focus.lens) === focus.key;
export function accepts(r: Mark, query: string, conditions: readonly Condition[]) {
  const words = [action(r), r.verb, r.layer, outcomes[r.outcome]?.name, r.actor, r.host, r.task, r.run, r.app, r.experiment, r.fact.reason];
  return words.some(word => word?.toLowerCase().includes(query.toLowerCase())) &&
    conditions.every(c => (value(r, c.field) === c.value) !== !!c.exclude);
}
