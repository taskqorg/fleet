import { Show } from 'solid-js';
import {
  Button, ConfigurationFacts, ConfigurationSource, DetailSection, PolicyObservation,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { readiness, retention, source, visible } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const mode = () => props.path.replace('/projects/wave-3-setup', '');
  return (
    <article class="detail" data-ui="project-setup" aria-label="Setup">
      <Show when={mode() === '-source'} fallback={
        <>
          <Show when={mode() === '-readonly'}><p class="muted" role="status">Read-only configuration</p></Show>
          <DetailSection title="Readiness"><ConfigurationFacts rows={readiness} /></DetailSection>
          <DetailSection title="Result retention" action={mode() === '-readonly' ? undefined : <Button label="Edit result retention" icon="pencil" iconOnly />}>
            <ConfigurationFacts rows={retention} />
            <a href="#/projects/wave-3-setup-source">Project definition</a>
          </DetailSection>
          <PolicyObservation onRefresh={mode() === '-stale' ? () => undefined : undefined}>
            <p>{mode() === '-stale' ? 'Observation is stale. Check policy before relying on it.'
              : mode() === '-pending' ? 'Saved · apply pending. The store has no confirmation for this rule.'
                : 'Confirmed store policy for this rule. Individual results are checked separately.'}</p>
          </PolicyObservation>
          <DetailSection title="Visible results" action={mode() === '-readonly' ? undefined : <Button label="Edit visible results" icon="pencil" iconOnly />}>
            <ConfigurationFacts rows={visible} />
            <p class="muted">This applies when evidence is missing. Only project Fleet keeps approved designs, so in other projects a person decides such a result.</p>
          </DetailSection>
          <DetailSection title="Access grants">
            <ConfigurationFacts rows={[
              { label: 'Design evidence files', value: 'Read-only · Fleet preview results' },
              { label: 'Last access probe', value: 'Read succeeded · write denied' },
            ]} />
          </DetailSection>
          <DetailSection title="Resources">
            <ConfigurationFacts rows={[{ label: 'Work placement', value: 'Managed Linux worktree' }]} />
          </DetailSection>
        </>
      }>
        <ConfigurationSource rows={source} onClose={() => { location.hash = '/projects/wave-3-setup'; }} />
      </Show>
    </article>
  );
}
