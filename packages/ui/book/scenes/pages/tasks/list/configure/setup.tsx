import { For, Show } from 'solid-js';
import { DetailSection, Disclosure, ErrorBanner, KvRow } from '../../../../../../src/index.ts';
import { ProjectAccess } from '../project-access.tsx';
import { FixtureEditor, failure } from './editor.tsx';
import { setup } from './model.ts';
import { projectPort } from './ports.ts';
import { criteria, fleetSetup, profiles, type ResourceCategory, type SetupScope } from './project-evidence.ts';
import { SetupJourney, SetupJourneyRows, setupJourney } from './setup-journeys.tsx';
import { ProjectResourcePane, ProjectResourcesLauncher } from './project-resources.tsx';

export function ProjectSetupScene(p: { path: string; mode: string; scope: SetupScope;
  resources: ResourceCategory | null; tool: string | null; readError: boolean; repoChanged: boolean }) {
  const mode = () => p.mode;
  const profile = () => p.scope === 'FLT' ? fleetSetup : profiles[p.scope];
  const resourceScope = () => p.scope === 'FLT' ? undefined : p.scope;
  const editorMode = () => p.repoChanged ? 'readonly' : mode();
  const port = projectPort(editorMode());
  const snapshot = port.snapshot();
  const journey = () => p.scope === 'FLT' ? setupJourney(p.path) : undefined;
  return <article class="detail fixture-scene" aria-label="Project Setup" data-scene="DB-PROJECT-SETUP-RESOURCES" data-setup-scope={p.scope} tabindex={-1}>
    <Show when={mode() !== 'denied' && mode() !== 'unavailable'} fallback={<ErrorBanner text={failure(mode())!} />}>
      <Show when={journey()} keyed fallback={<Show when={p.resources} keyed fallback={
        <div data-setup-reader>
          <DetailSection title="Readiness">
            <For each={profile().checks}>{(check, i) => <KvRow label={criteria[i()]}
              value={p.readError && i() === 0 ? 'Check error' : check.state}
              meta={p.readError && i() === 0 ? 'Fixture status read failed' : check.reason} />}</For>
          </DetailSection>
          <Show when={p.scope === 'TST'} fallback={<DetailSection title="About">
            <KvRow label="Project" value={p.scope === 'FLT' ? 'Fleet' : 'Digital Assets Management'} meta="Read-side fixture" />
            <Show when={p.scope === 'FLT'}><KvRow label="Access mode" value="Read only" /></Show>
          </DetailSection>}>
            <FixtureEditor title="About" state={editorMode()} snapshot={snapshot} port={port} />
          </Show>
          <Show when={p.scope === 'FLT'}>
            <SetupJourneyRows path={p.path} />
            <For each={fleetSetup.sections}>{section => <DetailSection title={section.title}>
              <KvRow label={section.label} value={section.value} meta={section.basis} />
            </DetailSection>}</For>
          </Show>
          <DetailSection title="Configuration source">
            <KvRow label="Source" value={p.repoChanged ? 'Repository source changed' : 'Store-only'} meta={profile().witness + ' readback · revision ' + profile().revision} />
            <Show when={p.repoChanged}>
              <ErrorBanner text="Fixture comparison conflict. Read the current repository source and review it before saving." />
            </Show>
            <KvRow label="Project-authored" value={p.scope === 'TST' ? 'Local project fields' : 'Authored project settings'} />
            <Disclosure summary="Effective settings outside authored content">
              <p class="muted">{profile().effective.join(', ')}. Individual origins need the corresponding shared setting or project record.</p>
            </Disclosure>
          </DetailSection>
          <Show when={p.scope === 'TST'}>
            <For each={setup}>{part =>
              <DetailSection title={part.title}>
                <For each={part.fields}>{field =>
                  <KvRow label={field.label} value={mode() === 'empty' ? 'Empty' : field.value || 'Empty'}
                    meta={field.source === 'Shared default' ? 'Effective · inherited from shared defaults'
                      : field.source === 'Project override' ? 'Project-authored · override' : field.source} />
                }</For>
              </DetailSection>
            }</For>
          </Show>
          <DetailSection title={p.scope === 'TST' ? 'Site access' : 'Access'}>
            <KvRow label="Agent site-access targets" value="None returned in the sampled read" />
            <KvRow label="Member and agent grants" value="Unverified by this read" />
            <Show when={p.scope === 'ARC'}><ProjectAccess path={p.path} surface="setup" /></Show>
            <Show when={p.scope === 'FLT'}>
              <KvRow label="Visible grant records" value={fleetSetup.grantRows} meta="Scope and effective authority unverified" />
            </Show>
          </DetailSection>
          <Show when={p.scope === 'FLT'}>
            <DetailSection title="Apps"><KvRow label="App inventory" value="Unknown" meta="Section visible in the sampled reader" /></DetailSection>
            <DetailSection title="Open questions"><KvRow label="Question records" value="Unverified" meta="Section visible in the sampled reader" /></DetailSection>
            <DetailSection title="Differs from defaults" count={fleetSetup.differences}>
              <KvRow label="Origin of individual fields" value="Unknown" />
              <Disclosure summary="Inherited defaults">
                <For each={fleetSetup.inherited}>{label => <KvRow label={label} value="Empty in the sampled setting" />}</For>
              </Disclosure>
            </DetailSection>
          </Show>
          <Show when={resourceScope()} keyed>{scope => <ProjectResourcesLauncher path={p.path} scope={scope} />}</Show>
        </div>
      }>
        {category => <Show when={resourceScope()} keyed>{scope =>
          <ProjectResourcePane path={p.path} scope={scope} category={category} tool={p.tool} />
        }</Show>}
      </Show>}>{kind => <SetupJourney path={p.path} kind={kind} />}</Show>
    </Show>
  </article>;
}
