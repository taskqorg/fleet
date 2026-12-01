import { createMemo, createSignal, Show, Switch, Match } from 'solid-js';
import {
  BoundaryRow, Button, Choice, Composer, DetailSection, Empty, ListDetail, PresetPicker,
  ProblemRow, ProjectPick, ShellActions, type ComposerChip, type StartFact,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { useHashLocation } from '../../../../scene-parts.tsx';
import { review, reviewers, reset, scenarios } from './fixture.ts';

const start = scenarios[0].id;
const codex = scenarios[1].id;
const claude = scenarios[2].id;
const wait = scenarios[3].id;
const NOW = Date.parse('2026-11-29T11:14:00Z');
const chip = (f: StartFact): ComposerChip => ({ key: f.key, icon: f.icon, harness: f.harness, label: f.text, tip: f.tip });

function ReviewDraft(props: SceneProps) {
  const [, go] = useHashLocation();
  const [project, setProject] = createSignal<string | null>('fleet');
  const [picked, setPicked] = createSignal(props.path === claude ? 'claude' : 'auto');
  const openScenario = (path: string) => {
    setProject('fleet');
    setPicked(path === claude ? 'claude' : 'auto');
    go(path);
  };
  const pickReviewer = (id: string) => {
    setPicked(id);
    if (props.path !== start) go(start);
  };
  const selection = () => project() ? picked() : 'claude';
  const reviewer = createMemo(() => reviewers.find(option => option.id === selection()) ?? reviewers[0]);
  const facts = createMemo<StartFact[]>(() => [
    { key: 'project', icon: 'folder-open', text: project() ? 'Fleet' : 'No project', tip: 'Project' },
    { key: 'agent', icon: 'bot', text: reviewer().name, tip: reviewer().description },
    { key: 'access', icon: 'shield', text: 'Code read only', tip: 'This review uses read-only tools.' },
    ...(project() ? [{ key: 'branch', icon: 'git-pull-request' as const, text: 'No branch', tip: 'This review uses a detached checkout.' }] : []),
  ]);
  const showStart = () => props.path !== '/conversations';
  return <>
    <ShellActions><Button label="New conversation" icon="plus" iconOnly kind="primary" pressed={showStart()} onClick={() => go(start)} /></ShellActions>
    <ListDetail
      list={<Empty text="Review conversations" action={<Button label="Open review draft" onClick={() => go(start)} />} />}
      idle={<Empty text="Open the review draft to try the start and placement scenarios." />}
      detailKey={showStart() ? 'review-draft' : undefined}
      detail={showStart() ? <article class="detail new-conversation" data-ui="detail" tabindex={-1} aria-label="New conversation">
        <header class="detail-h">
          <Button label="Close" icon="x" iconOnly onClick={() => go('/conversations')} />
          <h2 class="detail-title">New conversation</h2>
        </header>
        <DetailSection title="Unsigned draft · review scenarios">
          <Choice label="Review scenarios" options={scenarios} value={props.path} onChange={openScenario} />
        </DetailSection>
        <Show when={props.path !== start}>
          <DetailSection title="After Send">
            <div role="status" aria-live="polite">
              <Switch>
                <Match when={props.path === codex}>
                  <p class="muted">{selection() === 'auto' ? 'Auto chose Codex GPT-6.2 Sol. Claude’s weekly quota is at 100%.' : 'Review started with the selected Codex GPT-6.2 Sol.'}</p>
                  <BoundaryRow executionId="review-preview-codex" state="running" mark={{ harness: 'codex', model: 'gpt-6.2-sol' }} now={NOW} />
                </Match>
                <Match when={props.path === claude}>
                  <ProblemRow severity="warning" title="Waiting for Claude Sonnet" facts={reset} actions={[]} />
                </Match>
                <Match when={props.path === wait}>
                  <ProblemRow severity="warning" title="Waiting for a reviewer" facts="All eligible hosts are busy." actions={[]} />
                </Match>
              </Switch>
            </div>
          </DetailSection>
        </Show>
        <DetailSection title="Project">
          <ProjectPick projects={[{ id: 'fleet', name: 'Fleet' }]} value={project()} onChange={value => { setProject(value); if (props.path !== start) go(start); }} />
        </DetailSection>
        <DetailSection title="What are we doing">
          <PresetPicker presets={[review]} value="review" onChange={() => {}} />
        </DetailSection>
        <Show when={project()}>
          <DetailSection title="Reviewer">
            <PresetPicker label="Reviewer" presets={reviewers} value={picked()} onChange={pickReviewer} />
          </DetailSection>
        </Show>
        <Composer draftKey="t-flt-221-review-preview" chips={facts().map(chip)} chipsLabel="Start settings"
          placeholder={project() ? 'Describe the work in Fleet' : 'Describe the work'}
          onSend={() => go(selection() === 'claude' ? claude : codex)} />
      </article> : undefined}
    />
  </>;
}

export default ReviewDraft;
