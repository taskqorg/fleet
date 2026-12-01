import { Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Ago, Button, StateBadge } from './primitives.tsx';
import { EntityCode } from './overlays.tsx';
import { ProjectTile } from './identity.tsx';
import { Fact, RowCheck, RowFacts, RowPin } from './lists.tsx';
import { states, type StateOf } from '../registry.ts';

export const TASK_ROW_HEIGHT = { wide: 76, narrow: 116 };
export const TASK_ROW_NARROW_WIDTH = 560;

export const TASK_PRIORITY_ORDER = ['urgent', 'normal', 'background'] as const;
export type TaskPriority = typeof TASK_PRIORITY_ORDER[number];

export function readTaskPriority(value: unknown): TaskPriority | undefined {
  return TASK_PRIORITY_ORDER.find(priority => priority === value);
}

export function taskPriorityLabel(priority?: TaskPriority): string {
  return priority ? priority[0].toUpperCase() + priority.slice(1) : 'Priority unavailable';
}

export type TaskRowTrigger = 'title' | 'actions';
type RowPosition = { x: number; y: number; trigger?: TaskRowTrigger };
export type TaskExecutionFact =
  | { basis: 'current'; id: string; state: 'running' | 'preparing' }
  | { basis: 'latest'; id: string; state: 'failed'; active: 'none' }
  | { basis: 'last-observed'; id: string; state: 'running' | 'preparing' }
  | { basis: 'unavailable' };

export function taskExecutionLabel(fact: TaskExecutionFact): string {
  if (fact.basis === 'unavailable') return 'Execution evidence unavailable';
  const state = states.execution[fact.state].label.toLowerCase();
  if (fact.basis === 'last-observed') return 'Last observed ' + state;
  return fact.basis === 'latest' ? 'Latest run ' + state : states.execution[fact.state].label + ' execution';
}

export type TaskListRowProps = {
  id?: string;
  code?: string;
  title: string;
  state: StateOf<'task'>;
  reason?: string;
  priority?: TaskPriority;
  priorityGrouped?: boolean;
  unconfirmed?: boolean;
  /** The task's last update. Relationship or execution times belong in secondary facts. */
  changedAt?: number;
  project?: { code: string; name: string };
  /** Omit for a read-only display surface such as the Live wall. */
  href?: string;
  /** Keep the code informational where the row already supplies the only task launcher. */
  staticCode?: boolean;
  /** A surface can supply the shared life indicator when execution activity qualifies task state. */
  status?: JSX.Element;
  /** A complete work-facts group for surfaces where time in work replaces time last changed. */
  workFacts?: JSX.Element;
  secondary?: JSX.Element;
  facts?: JSX.Element;
  execution?: TaskExecutionFact;
  actions?: JSX.Element;
  selected?: boolean;
  checked?: boolean;
  pinned?: boolean;
  onOpen?: () => void;
  onSelect?: () => void;
  onPin?: () => void;
  onMenu?: (at: RowPosition) => void;
};

/** One task entity row. The caller owns scope, actions and return state. */
export function TaskListRow(p: TaskListRowProps) {
  const context = (target: HTMLElement, trigger: TaskRowTrigger) => {
    const rect = target.getBoundingClientRect();
    p.onMenu?.({ x: rect.left, y: rect.bottom, trigger });
  };
  const executionFact = () => <Show when={p.execution}>{fact => {
    const record = () => {
      const value = fact();
      return value.basis === 'unavailable' ? undefined : value;
    };
    const tip = () => [record()?.id, taskExecutionLabel(fact())].filter(Boolean).join(' · ');
    return <span data-execution-basis={fact().basis} data-execution-id={record()?.id} data-execution-state={record()?.state}>
      <Fact tip={tip()}>
        {taskExecutionLabel(fact())}
      </Fact>
    </span>;
  }}</Show>;
  return <div class={['shared-task-row', { 'task-row-selected': p.selected }]}
    data-ui="task-list-row" data-task-code={p.code} data-task-priority={p.priority} data-static={p.href ? undefined : true} data-selected={p.selected ? 'true' : undefined}
    onClick={e => {
      if ((e.target as HTMLElement).closest('a,button,input')) return;
      if (p.checked !== undefined || e.shiftKey && p.onSelect) p.onSelect?.();
      else p.onOpen?.();
    }}
    onContextMenu={e => {
      if (!p.onMenu) return;
      e.preventDefault();
      e.stopPropagation();
      p.onMenu({ x: e.clientX, y: e.clientY });
    }}>
    <span class="task-row-state" data-slot="status">
      {p.status ?? <StateBadge family="task" state={p.state} reason={p.reason} unconfirmed={p.unconfirmed} compact />}
    </span>
    <div class="task-row-core" data-slot="task">
      <Show when={p.href} fallback={<span class="task-row-title">{p.title}</span>}>
        <a class="row-link task-row-title" href={p.href} data-task-link={p.code} data-tip={p.title}
          aria-keyshortcuts={[p.onPin && 'P', p.onSelect && 'X', p.onMenu && 'Shift+F10'].filter(Boolean).join(' ') || undefined}
          onClick={e => {
            if (e.ctrlKey || e.metaKey || e.altKey) return;
            if (p.onSelect && (p.checked !== undefined || e.shiftKey)) { e.preventDefault(); p.onSelect(); }
            else if (p.onOpen) { e.preventDefault(); p.onOpen(); }
          }}
          onKeyDown={e => {
            if (e.altKey || e.ctrlKey || e.metaKey) return;
            if (e.key.toLowerCase() === 'p' && p.onPin) { e.preventDefault(); p.onPin(); }
            if (e.key.toLowerCase() === 'x' && p.onSelect) { e.preventDefault(); p.onSelect(); }
            if (p.onMenu && (e.key === 'ContextMenu' || e.shiftKey && e.key === 'F10')) {
              e.preventDefault();
              context(e.currentTarget, 'title');
            }
          }}>{p.title}</a>
      </Show>
      <div class="task-row-meta">
        <Show when={p.href && !p.staticCode} fallback={<Show when={p.code}><span class="mono">{p.code}</span></Show>}>
          <Show when={p.code || p.id}><EntityCode kind="task" code={p.code} id={p.id} /></Show>
        </Show>
        <Show when={p.project}>{project => <ProjectTile code={project().code} label={project().name} size="xs" />}</Show>
        <Show when={p.pinned && p.onPin}><RowPin label={p.title} onToggle={() => p.onPin?.()} /></Show>
        <Show when={!p.priorityGrouped && p.priority && p.priority !== 'normal' ? p.priority : undefined}>{priority =>
          <span class={['chip-age', { 't-danger alert': priority() === 'urgent' }]} data-slot="priority"
            role="img" aria-label={taskPriorityLabel(priority()) + ' priority'}>{priority()}</span>
        }</Show>
        {p.secondary}
      </div>
      <div class="task-row-reason" data-slot="reason" data-tip={p.reason}>
        {p.unconfirmed ? p.reason ? 'Unconfirmed · ' + p.reason : 'Unconfirmed' : p.reason}
      </div>
    </div>
    <div class="task-row-facts" data-slot="facts">
      {p.workFacts ? <><Show when={p.execution}><RowFacts>{executionFact()}</RowFacts></Show>{p.workFacts}</> : <RowFacts>
        {executionFact()}{p.facts}
        <Fact icon="clock" tip={p.changedAt == null ? 'Task last changed unavailable' : 'Task last changed'}>
          <Ago t={p.changedAt ?? NaN} />
        </Fact>
      </RowFacts>}
    </div>
    <div class="task-row-actions" data-slot="actions">
      <Show when={p.checked !== undefined && p.onSelect}>
        <RowCheck checked={!!p.checked} label={'Select ' + p.title} onToggle={() => p.onSelect?.()} />
      </Show>
      {p.actions}
      <Show when={p.onMenu}>
        <Button label={'Actions for ' + p.title} icon="ellipsis" iconOnly kind="quiet" onClick={e => context(e.currentTarget as HTMLElement, 'actions')} />
      </Show>
    </div>
  </div>;
}
