import { workspaces, type NavItem } from '../../../../../src/index.ts';

export type Destination = NavItem & {
  href: string;
  owner?: string;
  detail?: string;
  restricted?: boolean;
};

// Fixture copies canonical routes from app/src/routes.ts. Production reuses the route codec.
const targets: Record<string, string> = {
  'history-time': '/history/time', tasks: '/projects/tasks', results: '/projects/results', delivery: '/projects/delivery',
  catalogue: '/library/methods', agents: '/library/agents', bots: '/library/bots', pipelines: '/library/pipelines',
  skills: '/library/skills', changes: '/library/changes', hosts: '/system', limits: '/system/accounts',
  access: '/system/access', keys: '/system/connections', runners: '/system/runners', problems: '/system/problems',
  'agent-gaps': '/system/agents', balancing: '/system/balancing', spend: '/system/spend', humans: '/system/people',
};

export const sections: Destination[] = workspaces.map(entry => ({
  id: entry.id,
  label: entry.label,
  icon: entry.icon,
  owner: entry.nav ? undefined : ({
    projects: 'Projects', system: 'System', library: 'Library', history: 'History',
  } as Record<string, string>)[entry.section],
  href: targets[entry.id] ?? '/' + entry.id,
  restricted: ['access', 'humans', 'limits', 'agents'].includes(entry.id),
  count: entry.id === 'questions' ? { label: 'Open', n: 3, tone: 'attention' }
    : entry.id === 'delivery' ? { label: 'In flight', n: 2, tone: 'running', icon: 'git-pull-request' }
    : undefined,
}));

export const views: Destination[] = [
  { id: 'view-tasks-fleet', label: 'Fleet active tasks', icon: 'list', href: '/projects/FLT/tasks?state=held,in_progress,paused,queued,waiting', detail: 'Tasks · Fleet' },
  { id: 'view-delivery-tight', label: 'Tight delivery', icon: 'git-merge', href: '/projects/TIGHT/delivery', detail: 'Delivery · Tight' },
  { id: 'view-critical', label: 'Critical problems', icon: 'circle-alert', href: '/system/problems?severity=critical', detail: 'Problems' },
  { id: 'view-agents', label: 'Agent actions', icon: 'history', href: '/history?actor=codex&hours=0', detail: 'History · Codex' },
];

export const objects: Destination[] = [
  { id: 'project-fleet', label: 'Fleet project', icon: 'folder-open', href: '/projects/FLT', detail: 'Project' },
  { id: 'bot-release', label: 'Release bot', icon: 'bot', href: '/library/bots/release', detail: 'Bot' },
  { id: 'conversation-night', label: 'Nightly release handoff for Linux runners', icon: 'messages-square', href: '/conversations/C-FLT-87', detail: 'Conversation' },
];

export const groups = [
  { title: 'Sections', rows: sections },
  { title: 'Saved views', rows: views },
  { title: 'Work objects', rows: objects },
];

export const catalogue: Destination = { id: 'all-sections', label: 'All sections', icon: 'rows-3', href: '/all-sections' };
export const standard = workspaces.filter(entry => entry.nav).map(entry => entry.id);
export const selectedOrder = ['delivery', 'view-tasks-fleet', 'project-fleet', 'conversation-night', 'bot-release', 'questions', 'history'];
