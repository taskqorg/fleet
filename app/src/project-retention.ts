export function retentionRules(value: unknown): unknown[] {
  return Array.isArray(value) ? value : value == null ? [] : [value];
}

export function retentionRuleLabel(value: unknown): string {
  if (!value || typeof value !== 'object' || !('older_than_days' in value) || typeof value.older_than_days !== 'number') return 'Unreadable rule';
  const rule = value as { scope?: unknown; action?: unknown; to?: unknown; older_than_days: number };
  const scope = rule.scope === 'prod' ? 'Project' : rule.scope === 'lab' ? 'Lab' : 'Unknown scope';
  const action = rule.action === 'move' ? 'Move' : rule.action === 'delete' ? 'Delete' : 'Unknown action';
  const hosts = rule.action === 'move' && Array.isArray(rule.to) ? rule.to.filter((host): host is string => typeof host === 'string') : [];
  return `${scope} · ${action.toLowerCase()} after ${rule.older_than_days} days${hosts.length ? ' · ' + hosts.join(', ') : ''}`;
}
