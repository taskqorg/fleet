// The read operations of the contracts with one request each (S2, S3): required fields from the request schema, filled
// from the ids the run made. A new read operation needs nothing here unless its request has a shape of its own.
import {readdirSync, readFileSync} from 'node:fs';
import {join} from 'node:path';
import {root} from '../harness.ts';

type Schema = Record<string, any>;
export type Ids = Record<string, unknown>;

export function reads(ids: Ids): {name: string, body: Record<string, unknown>}[] {
  const dir = join(root, 'contracts'), files = new Map<string, Schema>();
  const load = (f: string) => { if (!files.has(f)) files.set(f, JSON.parse(readFileSync(join(dir, f), 'utf8'))); return files.get(f)!; };
  function value(file: string, s: Schema, name: string): unknown {
    if (s.$ref) { const [f, path] = s.$ref.split('#/$defs/'); return value(f || file, load(f || file).$defs[path], name); }
    if (name in ids && !s.enum) return s.type === 'array' ? [ids[name]].flat() : ids[name];
    if (s.enum) return s.enum[0];
    const type = [s.type].flat()[0];
    if (type === 'array') return [value(file, s.items ?? {}, name.replace(/s$/, ''))];
    if (type === 'integer' || type === 'number') return Math.max(1, s.minimum ?? 1);
    if (type === 'boolean') return true;
    if (type === 'object') return Object.fromEntries((s.required ?? []).map((k: string) => [k, value(file, s.properties[k] ?? {}, k)]));
    return 'x';
  }
  // Requests whose schema leaves the choice open ("exactly one of").
  const own: Record<string, Record<string, unknown>> = {
    entity_card: {id: ids.taskId}, entity_refs: {refs: [{id: ids.taskId, kind: 'task'}, {id: ids.sessionId, kind: 'conversation'}]},
    thread_blocks: {rows: [{kind: 'message', id: ids.messageId}]}, view_link: {url: '/tasks'}, problem_get: {id: ids.taskId}, route_decisions: {executionId: ids.executionId},
    definition_diff: {from: {revision: 1}, to: {repository: true}}, artifact_rule_preview: {rule: {mediaType: 'text/plain', days: 1}},
  };
  const out = [];
  for (const file of readdirSync(dir).filter(f => /^ops.*\.schema\.json$/.test(f)).sort()) {
    const doc = load(file);
    for (const [name, o] of Object.entries<Schema>(doc.operations ?? {})) if (o.read) {
      const type = name.split('_').map(p => p[0].toUpperCase() + p.slice(1)).join('') + 'Request';
      const body = value(file, doc.$defs[type] ? {...doc.$defs[type], type: 'object'} : {type: 'object'}, '') as Record<string, unknown>;
      out.push({name, body: {...body, ...own[name]}});
    }
  }
  return out;
}
