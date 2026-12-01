import { omit, Show } from 'solid-js';
import {
  DetailSection, Disclosure, Empty, TaskListRow, taskExecutionLabel,
  type TaskExecutionFact, type TaskListRowProps,
} from '../../../../../src/index.ts';

// One private read projection. These are synthetic execution IDs, linked only to their exact fixture Task.
const taskExecutions: Readonly<Partial<Record<string, TaskExecutionFact>>> = {
  'T-FLT-8148': { basis: 'current', id: 'E-FLT-8235', state: 'running' },
  'T-FLT-8300': { basis: 'current', id: 'E-FLT-8236', state: 'preparing' },
  'T-FLT-8301': { basis: 'latest', id: 'E-FLT-8237', state: 'failed', active: 'none' },
  'T-FLT-8155': { basis: 'last-observed', id: 'E-FLT-8238', state: 'running' },
  'T-FLT-8302': { basis: 'unavailable' },
};

export function readTaskExecution(code?: string, stale = false): TaskExecutionFact | undefined {
  const fact = code ? taskExecutions[code] : undefined;
  return stale && fact?.basis === 'current' ? { ...fact, basis: 'last-observed' } : fact;
}

export function FixtureTaskListRow(p: Omit<TaskListRowProps, 'execution'> & { staleExecution?: boolean }) {
  return <TaskListRow {...omit(p, 'staleExecution')} execution={readTaskExecution(p.code, p.staleExecution)} />;
}

export function TaskExecutions(p: { code: string; attempts?: number; stale?: boolean }) {
  const evidence = () => readTaskExecution(p.code, p.stale);
  const entry = () => {
    const fact = evidence();
    return fact?.basis === 'unavailable' ? undefined : fact;
  };
  const noActive = () => {
    const fact = entry();
    return fact?.basis === 'latest' && fact.active === 'none';
  };
  return <DetailSection title="Executions">
    <p>{p.attempts === undefined ? 'Execution count unavailable'
      : p.attempts === 0 ? 'No executions recorded' : p.attempts + ' recorded'}</p>
    <Show when={entry()} fallback={<Show when={p.attempts !== 0}><Empty text="Execution evidence unavailable." /></Show>}>
      {record => <>
        <p class="row" data-execution-id={record().id} data-execution-state={record().state} data-execution-basis={record().basis}>
          <span class="mono">{record().id}</span>
          <span>{taskExecutionLabel(record())}</span>
        </p>
        <Show when={noActive()}><p class="muted">This fixture reports no active execution.</p></Show>
        <Show when={record().basis === 'last-observed'}><p class="muted">Current activity is unconfirmed.</p></Show>
        <Disclosure summary={'Inspect ' + record().id}>
          <Empty text="Execution detail and duration are unavailable for this record." />
        </Disclosure>
      </>}
    </Show>
  </DetailSection>;
}
