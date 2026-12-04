import { createSignal, For, onSettled, Show } from 'solid-js';
import {
  Button, Composer, DetailSection, EntityCode, FailedTasks, GroupHeader, PulseLine, SessionCard,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { failedTasks } from './fixture.ts';

const allTasks = '/projects/tasks?state=failed&triage=unacknowledged';
type FailedTask = (typeof failedTasks)[number];

export default function Scene(props: SceneProps) {
  const [working, setWorking] = createSignal(true);
  const [queued, setQueued] = createSignal(true);
  const [route, setRoute] = createSignal('');
  const returns = new Map<string, { opener: string; scroll: number }>();
  const scroller = () => document.querySelector('[data-failed-task-home]');
  const taskHref = (task: FailedTask) => '/projects/DEMO/tasks/' + task.code;
  const selected = () => failedTasks.find(task => taskHref(task) === route());
  const go = (href: string, opener: HTMLAnchorElement) => {
    returns.set(route(), { opener: opener.getAttribute('href') ?? href, scroll: scroller()?.scrollTop ?? 0 });
    history.pushState({ failedTaskPreview: href }, '', location.href);
    setRoute(href);
    requestAnimationFrame(() => {
      scroller()?.scrollTo(0, 0);
      document.querySelector<HTMLElement>('[data-preview-back] button')?.focus();
    });
  };
  onSettled(() => {
    const returned = () => {
      if (!route()) return;
      const previous = history.state?.failedTaskPreview ?? '';
      setRoute(previous);
      requestAnimationFrame(() => {
        const saved = returns.get(previous);
        if (!saved) return;
        scroller()?.scrollTo(0, saved.scroll);
        document.querySelector<HTMLElement>(`a[href="${CSS.escape(saved.opener)}"]`)?.focus({ preventScroll: true });
      });
    };
    addEventListener('popstate', returned);
    return () => removeEventListener('popstate', returned);
  });
  return <article class="home detail" data-ui="home" data-failed-task-home data-preview-route={route() || '/home'}>
    <Show when={!route()} fallback={
      <div>
        <div data-preview-back><Button label="Back" icon="arrow-left" iconOnly onClick={() => history.back()} /></div>
        <Show when={selected()} fallback={<DetailSection title="Failed tasks" count={failedTasks.length}><ul><For each={failedTasks}>{task => <li><a href={taskHref(task)}
          onClick={event => { event.preventDefault(); go(taskHref(task), event.currentTarget); }}>{task.title}</a></li>}</For></ul></DetailSection>}>
          {task => <DetailSection title={task().title}>
            <EntityCode kind="task" code={task().code} state="failed" form="code" />
            <p>{task().reason}</p>
          </DetailSection>}
        </Show>
      </div>
    }>
      <div class="home-head"><h1 class="home-hello">Good evening, Sam</h1>
      <PulseLine working={2} queued={1} done={5} liveHref="#/live" countHref={() => '#/conversations'} /></div>
      <Composer placeholder="Talk to anyone…" onSend={() => {}} />
      <Show when={!props.path.endsWith('empty')}>
        <FailedTasks rows={failedTasks.slice(0, 3)} total={failedTasks.length} href={allTasks} taskHref={taskHref} onOpen={go} />
      </Show>
      <section class="home-group" aria-label="Working">
        <GroupHeader label="Working" tone="running" icon="activity" count={2} open={working()} onToggle={() => setWorking(value => !value)} />
        <Show when={working()}>
          <div class="home-cards">
            <SessionCard name="Northwind PM" avatar={{ letter: 'N' }} project="northwind" state="working" now="Reviewing the next release." />
            <SessionCard name="Inventory PM" avatar={{ letter: 'I' }} project="inventory" state="working" now="Checking the export schedule." />
          </div>
        </Show>
      </section>
      <section class="home-group" aria-label="Queued">
        <GroupHeader label="Queued" tone="neutral" icon="clock" count={1} open={queued()} onToggle={() => setQueued(value => !value)} />
        <Show when={queued()}><div class="home-cards"><SessionCard name="Finance PM" avatar={{ letter: 'F' }} project="finance" state="queued" now="Waiting for a worker to start." /></div></Show>
      </section>
    </Show>
  </article>;
}
