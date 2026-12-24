import accounts from '../../contracts/ops-accounts.schema.json' with { type: 'json' };
import artifacts from '../../contracts/ops-artifacts.schema.json' with { type: 'json' };
import executions from '../../contracts/ops-executions.schema.json' with { type: 'json' };
import lab from '../../contracts/ops-lab.schema.json' with { type: 'json' };
import people from '../../contracts/ops-people.schema.json' with { type: 'json' };
import projects from '../../contracts/ops-projects.schema.json' with { type: 'json' };
import sessions from '../../contracts/ops-sessions.schema.json' with { type: 'json' };
import tasks from '../../contracts/ops-tasks.schema.json' with { type: 'json' };
import ops from '../../contracts/ops.schema.json' with { type: 'json' };

const schemas = { ops, 'ops-accounts': accounts, 'ops-artifacts': artifacts, 'ops-executions': executions,
  'ops-lab': lab, 'ops-people': people, 'ops-projects': projects, 'ops-sessions': sessions, 'ops-tasks': tasks };
const replies = new Map([
  ['boot', ['ops-people', 'BootReply']], ['me', ['ops-people', 'MeReply']],
  ['person_settings_get', ['ops-people', 'PersonSettingsGetReply']], ['nav_counts', ['ops-people', 'NavCountsReply']],
  ['project_list', ['ops-tasks', 'ProjectListReply']], ['project_context', ['ops-tasks', 'ProjectContextReply']],
  ['projects_view', ['ops-tasks', 'ProjectsViewReply']], ['project_view', ['ops-tasks', 'ProjectViewReply']],
  ['access_grants', ['ops-accounts', 'AccessGrantsReply']], ['project_apps', ['ops-projects', 'ProjectAppsReply']],
  ['system_versions', ['ops-executions', 'SystemVersionsReply']], ['changes_since', ['ops-sessions', 'ChangesSinceReply']],
]);

const keywords = new Set(['$ref', '$comment', 'type', 'required', 'properties', 'additionalProperties',
  'unevaluatedProperties', 'items', 'enum', 'oneOf', 'minimum']);
const types = {
  array: Array.isArray,
  object: value => value !== null && typeof value === 'object' && !Array.isArray(value),
  null: value => value === null,
  integer: Number.isSafeInteger,
  number: Number.isFinite,
  string: value => typeof value === 'string',
  boolean: value => typeof value === 'boolean',
};

// Only the schema vocabulary used by the Setup reply definitions is supported.
// References resolve against the bundled contracts, and new keywords fail closed.
function matches(value, schema, file) {
  if (typeof schema === 'boolean') return schema;
  if (!schema || Object.keys(schema).some(key => !keywords.has(key))) return false;
  if (schema.$ref) {
    const [source, name] = schema.$ref.split('#/$defs/');
    const target = source ? source.replace(/\.schema\.json$/, '') : file;
    if (!matches(value, schemas[target]?.$defs[name], target)) return false;
  }
  if (schema.type && ![schema.type].flat().some(type => types[type]?.(value))) return false;
  if (schema.enum && !schema.enum.includes(value)) return false;
  if (schema.oneOf && schema.oneOf.filter(part => matches(value, part, file)).length !== 1) return false;
  if (schema.minimum !== undefined && value < schema.minimum) return false;
  if (Array.isArray(value) && schema.items && !value.every(item => matches(item, schema.items, file))) return false;
  if (!types.object(value)) return true;
  if (schema.required?.some(key => !Object.hasOwn(value, key))) return false;
  const properties = schema.properties ?? {};
  const additional = schema.additionalProperties ?? schema.unevaluatedProperties ?? true;
  return Object.entries(value).every(([key, field]) =>
    matches(field, Object.hasOwn(properties, key) ? properties[key] : additional, file));
}

// Every definition the check above can read, by "file#name": what capture-parts.mjs records of the contract schemas.
export function setupReplyContract() {
  const found = new Map();
  const add = (file, name) => {
    const key = `${file}#${name}`;
    if (found.has(key)) return;
    found.set(key, schemas[file]?.$defs[name]);
    walk(found.get(key), file);
  };
  const walk = (node, file) => {
    if (!node || typeof node !== 'object') return;
    if (typeof node.$ref === 'string') {
      const [source, name] = node.$ref.split('#/$defs/');
      add(source ? source.replace(/\.schema\.json$/, '') : file, name);
    }
    for (const part of Object.values(node)) walk(part, file);
  };
  for (const [file, name] of replies.values()) add(file, name);
  return Object.fromEntries([...found].sort(([a], [b]) => a.localeCompare(b)));
}

export function checkSetupReplyShapes(responses) {
  for (const { op, reply } of responses) {
    const definition = replies.get(op);
    if (definition) {
      const [file, name] = definition;
      if (matches(reply, schemas[file].$defs[name], file)) continue;
    }
    throw new Error(`Invalid Setup ${op} reply for the operation contract`);
  }
}
