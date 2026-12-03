// Invented comparison data. Each key names the coordinator read supplying the preview.
export const routes = {
  agent: '/library/agents/antigravity-researcher',
  pipeline: '/projects/FLT/pipelines/research-agent',
  experiment: '/lab/exp-research',
  trial: '/lab/exp-research/trials/trial-07',
} as const;

export type Surface = keyof typeof routes;

export const responses = {
  definition_get: {
    name: 'antigravity-researcher', revision: 12, model: 'Gemini 3.8 Flash Low',
    instructions: 'Cite a primary source for each material finding.',
    draft: 'Cite a primary source and record which claims could not be verified.',
    inherited: { network: 'Granted connections only', effort: 'Harness default', workspace: 'Read-only' },
  },
  agent_effective: [
    { label: 'Shared rules', value: 'Use primary sources' },
    { label: 'Researcher role', value: 'Retain citations with findings' },
    { label: 'Agent revision 12', value: 'Gemini 3.8 Flash Low' },
    { label: 'Fleet project', value: 'Project sources and read-only workspace' },
  ],
  agent_compatibility: [
    { label: 'Linux', value: 'Checked on revision 12' },
    { label: 'Windows', value: 'Unchecked · host did not report this model' },
  ],
  definition_history: [
    { label: 'Revision 12', value: 'Repository · clarified citation scope' },
    { label: 'Revision 11', value: 'Repository · updated model' },
  ],
  project_pipeline_view: { name: 'research-agent', revision: 8, agentRevision: 12, scope: 'Fleet', recentRuns: 18 },
  lab_experiment_get: {
    name: 'Citation quality in research reports', baseline: 'Current instructions', candidate: 'Revised instructions',
    score: '0.71 → 0.83', completed: 10, planned: 12,
    confounder: 'Two candidate trials ran on a newer harness.',
    assessment: 'Citation quality improved on the completed trials. The harness change limits attribution.',
  },
  lab_trial_get: {
    name: 'Trial 07', case: 'Trace the source of a reported claim', source: 'E-FLT-1042',
    score: '0.83', judge: 'Primary source retained', cost: 'Unavailable · no cost meter',
    harness: 'Antigravity 1.5.21', pipelineRevision: 8, agentRevision: 12,
  },
};
