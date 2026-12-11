import { For, Show } from 'solid-js';
import { Ago, EntityCode, Icon, StateBadge } from '../controls.tsx';

type FailedTask = { code: string; title: string; reason: string; failedAt: number };

export function FailedTasks(props: {
  total: number;
  rows: FailedTask[];
  href: string;
  taskHref: (task: FailedTask) => string;
  onOpen: (href: string, opener: HTMLAnchorElement) => void;
}) {
  const open = (event: MouseEvent & { currentTarget: HTMLAnchorElement }, href: string) => {
    if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    props.onOpen(href, event.currentTarget);
  };
  return (
    <Show when={props.total > 0}>
      <section class="home-group" aria-labelledby="failed-task-heading">
        <h2 id="failed-task-heading" class="failed-task-heading">
          <a href={props.href} onClick={event => open(event, props.href)}>
            <Icon name="octagon-x" /> Lost tasks <span class="num">{props.total}</span><Icon name="chevron-right" />
          </a>
        </h2>
        <ul class="failed-task-rows">
          <For each={props.rows} keyed={task => task.code}>{task => (
            <li class="failed-task-row">
              <StateBadge family="task" state="failed" label="Lost" compact />
              <div class="failed-task-copy">
                <div class="failed-task-title">
                  <a href={props.taskHref(task())} onClick={event => open(event, props.taskHref(task()))}>{task().title}</a>
                  <EntityCode kind="task" code={task().code} state="failed" title={task().title} form="code" />
                </div>
                <span class="muted">{task().reason}</span>
              </div>
              <Ago t={task().failedAt} />
            </li>
          )}</For>
        </ul>
      </section>
    </Show>
  );
}
