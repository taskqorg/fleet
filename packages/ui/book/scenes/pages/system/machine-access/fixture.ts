export type Machine = {
  name: string;
  role: 'Viewer' | 'Operator';
  scope: string;
  expiry: string;
  lastUse: string;
};

export const allProjects = 'All projects, including Fleet and future projects';
export const namedProject = 'Atlas';
export const machines: Machine[] = [
  { name: 'atlas-reporting', role: 'Viewer', scope: namedProject, expiry: '18 Nov 2027', lastUse: '30 Nov 2026, 14:20' },
  { name: 'workflow-runner', role: 'Operator', scope: allProjects, expiry: '2 Dec 2027', lastUse: '2 Dec 2026, 14:45' },
];
