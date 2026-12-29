// Invented values from the selected Wave 3 draft.
export const readiness = [
  { label: 'Repository', value: 'taskqorg/fleet' },
  { label: 'Worker environment', value: 'Managed Linux · host probe received' },
  { label: 'Task intake', value: 'Project PM triage · owner directs work' },
];

export const retention = [
  { label: 'Saved rules', value: 'Project · delete after 90 days' },
  { label: 'Scope', value: 'Fleet results' },
  { label: 'Revision', value: '11' },
];

export const source = [
  { label: 'Source', value: 'Project definition' },
  { label: 'Scope', value: 'Fleet results' },
  { label: 'Saved revision', value: '11' },
  { label: 'Inherited retention', value: 'No shared age-based rule' },
];

export const visible = [
  { label: 'Accepted by', value: 'Another agent, by the approved design' },
  { label: 'Conditions', value: 'Matches the approved design. Deviations go to the owner.' },
];
