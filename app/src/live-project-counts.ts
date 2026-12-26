import type { TaskRow } from '../../contracts/generated/ops.ts';

type LiveTaskActivity = Partial<Pick<TaskRow, 'activeState' | 'outcome'>>;
type LiveProjectTask = LiveTaskActivity & Pick<TaskRow, 'projectId' | 'state' | 'pauseReason'>;
type LiveProjectTaskCounts = { running: number; open: number; queued: number; held: number };

/** An agent works on the task, or its run is about to start. A run that no host takes is not work: the outcome says Waiting. */
export const isLiveTaskActive = (task: LiveTaskActivity) =>
  task.outcome?.state !== 'waiting' && (task.activeState === 'running' || task.activeState === 'preparing');

export function countLiveProjectTasks(tasks: readonly LiveProjectTask[]): Map<string | null, LiveProjectTaskCounts> {
  const projects = new Map<string | null, LiveProjectTaskCounts>();
  for (const task of tasks) {
    const projectId = task.projectId ?? null;
    const counts = projects.get(projectId) ?? { running: 0, open: 0, queued: 0, held: 0 };
    const held = task.state === 'paused' && task.pauseReason === 'held';
    if (held) counts.held++;
    if (task.state === 'queued' || held) counts.queued++;
    else if (isLiveTaskActive(task)) counts.running++;
    else counts.open++;
    projects.set(projectId, counts);
  }
  return projects;
}
