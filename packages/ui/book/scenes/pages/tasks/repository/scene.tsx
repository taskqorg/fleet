import { createSignal, For, Match, Show, Switch, onSettled } from 'solid-js';
import { AgeChip, Button, DetailSection, Empty, EntityCode, KvRow, OutcomeBlock, StateBadge, TabBar } from '../../../../../src/index.ts';
import { NOW } from '../../../../clock.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { cases, listPath, sourceRows, title } from './fixture.ts';
import { TaskRepositoryFact } from './repository.tsx';

let returnRow: string | undefined;
let returnScroll = 0;
const tabs = [
  { id: 'details', label: 'Details' },
  { id: 'executions', label: 'Executions' },
  { id: 'results', label: 'Results' },
  { id: 'history', label: 'History' },
];

function TaskList(props: { go: (path: string) => void }) {
  let list!: HTMLElement;
  onSettled(() => {
    if (!returnRow) return;
    const scroll = list.closest(".shell-main");
    if (scroll) scroll.scrollTop = returnScroll;
    list.querySelector<HTMLElement>(`a[href="#${returnRow}"]`)?.focus({ preventScroll: true });
    returnRow = undefined;
  });
  return (
    <article ref={list} class="detail" aria-label="Project tasks">
      <h2 class="detail-title">Example project tasks</h2>
      <For each={sourceRows}>{row =>
        <DetailSection title={row.title} href={row.path ? '#' + row.path : undefined}
          onOpen={() => {
            const path = row.path!;
            returnRow = path;
            returnScroll = list.closest(".shell-main")?.scrollTop ?? 0;
            props.go(path);
          }}>
          <StateBadge family="task" state="waiting" compact />
        </DetailSection>
      }</For>
    </article>
  );
}

function TaskDetail(props: { task: typeof cases[keyof typeof cases]; onClose: () => void }) {
  const [tab, setTab] = createSignal('details', { ownedWrite: true });
  let detail!: HTMLElement;
  onSettled(() => { detail.focus({ preventScroll: true }); });
  return (
    <article ref={detail} class="detail" data-ui="detail" tabindex={-1} aria-label={title}>
      <header class="detail-h">
        <Button label="Close" icon="x" iconOnly onClick={props.onClose} />
        <EntityCode code="REPO" kind="project" />
      </header>
      <h2 class="detail-title">{title}<EntityCode code={props.task.code} kind="task" form="code" /></h2>
      <div class="state-line"><StateBadge family="task" state="waiting" /><AgeChip t={NOW - 3_600_000} /></div>
      <Show when={props.task.repository}>{repository => <TaskRepositoryFact repository={repository()} />}</Show>
      <TabBar cls="detail-tabs" label="Task views" tabs={tabs} value={tab()} onChange={setTab} />
      <div role="tabpanel" aria-label={tabs.find(item => item.id === tab())?.label} class="stack">
        <Switch fallback={<>
          <OutcomeBlock outcome="Import the DAM assets through the existing import command." requirements={[]} inputs={[]} />
          <DetailSection title="Task facts">
            <KvRow label="Delivery" value="No recent delivery reported" />
            <KvRow label="Executions" value={0} />
          </DetailSection>
        </>}>
          <Match when={tab() === 'executions'}><Empty text="No executions recorded." /></Match>
          <Match when={tab() === 'results'}><Empty text="No results yet." /></Match>
          <Match when={tab() === 'history'}><Empty text="No history yet." /></Match>
        </Switch>
      </div>
    </article>
  );
}

export default function Scene(props: SceneProps) {
  const [path, setPath] = createSignal(props.path, { ownedWrite: true });
  const go = (next: string) => {
    history.pushState(null, '', '#' + next);
    setPath(next);
  };
  onSettled(() => {
    const sync = () => setPath(location.hash.slice(1) || props.path);
    addEventListener('popstate', sync);
    return () => removeEventListener('popstate', sync);
  });
  const task = () => (cases as Partial<Record<string, typeof cases[keyof typeof cases]>>)[path()];
  return <Show when={task()} keyed fallback={<TaskList go={go} />}>{current =>
    <TaskDetail task={current} onClose={() => go(listPath)} />
  }</Show>;
}
