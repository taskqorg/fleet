import { createEffect, createSignal, For, Show, Switch, Match } from 'solid-js';
import {
  Button, DefinitionEditor, EvidenceLayout, DetailSection, DiffRow, DraftBar, EntityCode, InheritedRows,
  KvRow, ListDetail, StateBadge, TextField, type IconName,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { Panel, useHashLocation } from '../../../../scene-parts.tsx';
import { responses as data, routes, type Surface } from './fixture.ts';

const tabs = {
  agent: ['Configuration', 'Effective', 'Diff', 'Compatibility', 'Usage', 'History'],
  pipeline: ['Definition', 'Experiments', 'History'],
  experiment: ['Compare', 'Trials', 'Assessment'],
  trial: ['Evidence'],
};
const defaultTabs = { agent: 'Configuration', pipeline: 'Definition', experiment: 'Compare', trial: 'Evidence' };
const returnTo = { agent: 'pipeline', pipeline: 'agent', experiment: 'pipeline', trial: 'experiment' } as const;
const positions = new Map<Surface, { tab: string; scroll: number; key: string; inheritedOpen: boolean }>();
const parents = new Map<Surface, Surface>();
let restore: Surface | undefined;
let personalDraft = data.definition_get.draft;

function Rows(props: { rows: readonly { label: string; value: string }[] }) {
  return <For each={props.rows}>{row => <KvRow label={row.label} value={<span>{row.value}</span>} />}</For>;
}

export default function Scene(props: SceneProps) {
  const [, go] = useHashLocation();
  const surface = (): Surface => {
    if (props.path === routes.trial) return 'trial';
    if (props.path === routes.experiment) return 'experiment';
    if (props.path === routes.pipeline) return 'pipeline';
    return 'agent';
  };
  const [tab, setTab] = createSignal(defaultTabs[surface()]);
  const [draft, setDraft] = createSignal(personalDraft);
  let root: HTMLDivElement | undefined;
  const detail = () => root?.querySelector<HTMLElement>('[data-ui=detail]');
  const routeTitle = () => ({
    agent: data.definition_get.name, pipeline: data.project_pipeline_view.name,
    experiment: data.lab_experiment_get.name, trial: data.lab_trial_get.name,
  })[surface()];

  createEffect(surface, current => {
    const back = restore === current ? positions.get(current) : undefined;
    restore = undefined;
    setTab(back?.tab ?? defaultTabs[current]);
    requestAnimationFrame(() => {
      const panel = detail();
      if (!panel) return;
      const inherited = panel.querySelector<HTMLButtonElement>('.dr-fold[aria-expanded="false"]');
      if (back?.inheritedOpen) inherited?.click();
      requestAnimationFrame(() => {
        panel.scrollTop = back?.scroll ?? 0;
        const opener = back && panel.querySelector<HTMLElement>(`[data-return-key="${back.key}"]`);
        (opener || panel).focus({ preventScroll: true });
      });
    });
  });

  function open(target: Surface, key: string) {
    const current = surface();
    parents.set(target, current);
    positions.set(current, {
      tab: tab(), scroll: detail()?.scrollTop ?? 0, key,
      inheritedOpen: !!detail()?.querySelector('.dr-fold[aria-expanded="true"]'),
    });
    go(routes[target]);
  }

  function back() {
    const current = surface();
    const parent = parents.get(current);
    if (parent) {
      parents.delete(current);
      restore = parent;
      history.back();
    } else {
      go(routes[returnTo[current]]);
    }
  }

  const link = (key: string, label: string, icon: IconName, target: Surface) =>
    <Button returnKey={key} cls="arch-link" label={label} icon={icon} onClick={() => open(target, key)} />;

  const agentLink = (key: string) => link(key, data.definition_get.name, 'bot', 'agent');
  const pipelineLink = (key: string) => link(key, 'Fleet · research-agent', 'network', 'pipeline');
  const experimentLink = (key: string) => link(key, 'Citation quality in research reports', 'chart-no-axes-column', 'experiment');
  const trialLink = (key: string) => link(key, 'Trial 07', 'file-text', 'trial');

  function Agent() {
    return <Switch>
      <Match when={tab() === 'Configuration'}>
        <DetailSection title="Differs from system default">
          <DiffRow field="Model" value={data.definition_get.model} base="Harness default" />
          <DiffRow field="Instructions" value={data.definition_get.instructions} base="Researcher role" />
          <InheritedRows count={3}><Rows rows={Object.entries(data.definition_get.inherited).map(([label, value]) => ({ label, value }))} /></InheritedRows>
        </DetailSection>
        <DetailSection title="Draft instructions">
          <DraftBar changes={draft() === data.definition_get.instructions ? 0 : 1} base="revision 12"
            note="Only you can see this draft. New executions use revision 12."
            actions={[{ label: 'Review diff', onClick: () => setTab('Diff') }]} />
          <TextField label="Instructions" multiline value={draft()} onChange={value => { personalDraft = value; setDraft(value); }} />
        </DetailSection>
      </Match>
      <Match when={tab() === 'Effective'}>
        <DetailSection title="Sources in execution order"><Rows rows={data.agent_effective} /></DetailSection>
        <DetailSection title="Project scope"><p class="arch-copy">Fleet. The saved revision is resolved with this project’s rules and grants.</p>{pipelineLink('effective-pipeline')}</DetailSection>
      </Match>
      <Match when={tab() === 'Diff'}>
        <DetailSection title="Revision 12 · saved"><p class="arch-copy">{data.definition_get.instructions}</p></DetailSection>
        <DetailSection title="Personal draft"><p class="arch-copy">{draft()}</p></DetailSection>
      </Match>
      <Match when={tab() === 'Compatibility'}>
        <DetailSection title="Host and model"><Rows rows={data.agent_compatibility} /></DetailSection>
      </Match>
      <Match when={tab() === 'Usage'}>
        <DetailSection title="Used by">{pipelineLink('usage-pipeline')}</DetailSection>
      </Match>
      <Match when={tab() === 'History'}>
        <DetailSection title="Saved revisions"><Rows rows={data.definition_history} /></DetailSection>
      </Match>
    </Switch>;
  }

  function Pipeline() {
    return <Switch>
      <Match when={tab() === 'Definition'}>
        <DetailSection title="Execution scope">
          <Rows rows={[{ label: 'Project', value: 'Fleet' }, { label: 'Resources', value: 'Fleet connection grant · read-only workspace' }]} />
        </DetailSection>
        <DetailSection title="Steps">
          <KvRow icon="bot" label="Research" meta="Agent revision 12" value={agentLink('pipeline-agent')} />
          <KvRow icon="file-text" label="Retain citations" meta="Execution result" />
        </DetailSection>
      </Match>
      <Match when={tab() === 'Experiments'}>
        <DetailSection title="Experiments">{experimentLink('pipeline-experiment')}</DetailSection>
      </Match>
      <Match when={tab() === 'History'}>
        <DetailSection title="Captured execution">
          <KvRow label="Source" value={<EntityCode kind="execution" code={data.lab_trial_get.source} />} />
          <KvRow label="Pipeline revision" value={String(data.project_pipeline_view.revision)} />
          {experimentLink('history-experiment')}
        </DetailSection>
      </Match>
    </Switch>;
  }

  function Experiment() {
    return <Switch>
      <Match when={tab() === 'Compare'}>
        <DetailSection title="Variants">
          <KvRow label={data.lab_experiment_get.baseline} meta="Baseline" value="0.71" />
          <KvRow label={data.lab_experiment_get.candidate} value="0.83" />
        </DetailSection>
        <DetailSection title="Trial evidence">{trialLink('compare-trial')}</DetailSection>
      </Match>
      <Match when={tab() === 'Trials'}>
        <DetailSection title="Completed trials">{trialLink('trials-trial')}</DetailSection>
      </Match>
      <Match when={tab() === 'Assessment'}>
        <DetailSection title="Retained assessment"><p class="arch-copy">{data.lab_experiment_get.assessment}</p></DetailSection>
        <DetailSection title="Promotion authority"><p class="arch-copy">An authorized architect can make a separate promotion decision. The recommendation is unchanged.</p></DetailSection>
      </Match>
    </Switch>;
  }

  function Trial() {
    return <>
      <DetailSection title="Result">
        <Rows rows={[{ label: 'Case', value: data.lab_trial_get.case }, { label: 'Judge', value: data.lab_trial_get.judge }, { label: 'Cost', value: data.lab_trial_get.cost }]} />
      </DetailSection>
      <DetailSection title="Inputs used by this execution">
        <Rows rows={[{ label: 'Harness', value: data.lab_trial_get.harness }, { label: 'Instructions', value: 'Revised instructions · experiment variant' }]} />
      </DetailSection>
    </>;
  }

  function Evidence() {
    return <Switch>
      <Match when={surface() === 'agent'}><DetailSection title="Project use">
        <p class="arch-copy">Fleet uses the saved revision in its research pipeline.</p>
        {pipelineLink('agent-evidence-pipeline')}
      </DetailSection></Match>
      <Match when={surface() === 'pipeline'}><DetailSection title="Evaluation">
        <p class="arch-copy">The Fleet research pipeline is the baseline for this Lab comparison.</p>
        {experimentLink('pipeline-evidence-experiment')}
      </DetailSection></Match>
      <Match when={surface() === 'experiment'}><DetailSection title="Evidence limits">
        <p class="arch-copy">{data.lab_experiment_get.confounder} Cost is unavailable for those trials.</p>
        <Button label="Read assessment" icon="file-text" onClick={() => setTab('Assessment')} />
      </DetailSection></Match>
      <Match when={surface() === 'trial'}><DetailSection title="Execution provenance">
        <KvRow label="Source execution" value={<EntityCode kind="execution" code={data.lab_trial_get.source} />} />
        <KvRow label="Pipeline revision" value={String(data.lab_trial_get.pipelineRevision)} />
        <KvRow label="Agent revision" value={String(data.lab_trial_get.agentRevision)} />
      </DetailSection></Match>
    </Switch>;
  }

  function RecordBody() {
    return <div class="stack"><Switch>
      <Match when={surface() === 'agent'}><Agent /></Match>
      <Match when={surface() === 'pipeline'}><Pipeline /></Match>
      <Match when={surface() === 'experiment'}><Experiment /></Match>
      <Match when={surface() === 'trial'}><Trial /></Match>
    </Switch></div>;
  }

  const siblingNames = () => ({
    agent: ['codex-worker', 'claude-reviewer', 'codex-designer'],
    pipeline: ['coding-task', 'search-basic', 'worker-agent'],
    experiment: ['Source discovery', 'Contrast model effort', 'Host compatibility'],
    trial: ['Trial 04', 'Trial 05', 'Trial 06'],
  })[surface()];

  return <div ref={root} data-architect-view={surface()} style={{ height: '100%' }}>
    <ListDetail detailKey={surface()} list={
      <Panel title={surface() === 'agent' ? 'Agents' : surface() === 'pipeline' ? 'Fleet pipelines' : surface() === 'experiment' ? 'Experiments' : 'Trials'}>
        <div class="stack">
          <KvRow label={routeTitle()} lead={<StateBadge family="definition" state={surface() === "agent" || surface() === "experiment" ? "unchecked" : "ready"} compact />} />
          <For each={siblingNames()}>{name => <KvRow label={name} lead={<StateBadge family="definition" state="unchecked" compact />} />}</For>
        </div>
      </Panel>
    } detail={<DefinitionEditor label={routeTitle()} title={routeTitle()}
      crumb={{ agent: 'Library · revision 12', pipeline: 'Fleet · revision 8', experiment: 'Lab · Fleet', trial: 'Lab · Citation quality in research reports' }[surface()]}
      tabs={tabs[surface()]} tab={tab()} onTab={setTab}
      actions={<Button label="Back" cls="arch-back" icon="arrow-left" iconOnly kind="quiet" onClick={back} />}
      state={<div class="arch-state">
        <Show when={surface() === 'agent'}><StateBadge family="definition" state="unchecked" /><span>Personal draft</span></Show>
        <Show when={surface() === 'pipeline'}><StateBadge family="definition" state="ready" /><span>18 executions in Fleet</span></Show>
        <Show when={surface() === 'experiment'}><span>10 of 12 scored · partial comparison</span></Show>
        <Show when={surface() === 'trial'}><StateBadge family="execution" state="succeeded" /><span>Score {data.lab_trial_get.score}</span></Show>
      </div>}>
      <EvidenceLayout evidence={<Evidence />}><RecordBody /></EvidenceLayout>
    </DefinitionEditor>} />
  </div>;
}
