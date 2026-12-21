// The repository a task's work is in (docs/design-system/pages/tasks.md): a quiet read-only row above the task tabs.
import { KvRow } from '../controls/primitives.tsx';

export type TaskRepository = {
  id: string;
  slug?: string | null;
  defaulted: boolean;
  /** False when the named repository is no longer configured on the project. */
  resolved?: boolean;
};

export function TaskRepositoryFact(props: { repository: TaskRepository }) {
  const text = () => {
    const r = props.repository;
    if (r.resolved === false) return `${r.id} (no longer configured on this project)`;
    return `${r.id}${r.slug ? ` · ${r.slug}` : ''}${r.defaulted ? ' (project default)' : ''}`;
  };
  return (
    <div data-ui="task-repository">
      <KvRow label="Repository" meta={<span>{text()}</span>} />
    </div>
  );
}
