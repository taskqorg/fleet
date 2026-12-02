export const approval = {
  machine: 'workflow-intake',
  role: 'Operator',
  scope: 'All projects, including Fleet and future projects',
  choices: [
    { label: 'Approve enrollment', value: 'approve', primary: true },
    { label: 'Decline', value: 'decline' },
  ],
};
