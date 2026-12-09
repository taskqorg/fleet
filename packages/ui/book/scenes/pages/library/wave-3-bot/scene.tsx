import { For, Match, Show, Switch } from 'solid-js';
import {
  Button, ConfigurationFacts, DetailSection, Empty, ErrorBanner, Icon, PolicyObservation, RunHistoryRow, StateBadge, TextField,
} from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { NOW } from '../../../../clock.ts';
import { botScope, memory, runs } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const mode = () => props.path.replace('/library/wave-3-bot', '');
  return <article class="detail" data-wave-bot aria-label="HAL0">
    <Switch>
      <Match when={mode() === '-memory' || mode() === '-conflict'}>
        <DetailSection title="Project memory">
          <ConfigurationFacts rows={[
            { label: 'Memory', value: memory }, { label: 'Scope', value: botScope }, { label: 'Revision', value: '3' },
          ]} />
        </DetailSection>
        <Show when={mode() === '-conflict'}>
          <ErrorBanner text="Revision changed. Your draft is still here." />
          <TextField label="Memory" multiline value="Check readback and installed versions before calling a delivery complete." onChange={() => undefined} />
        </Show>
      </Match>
      <Match when={mode() === '-automations' || mode() === '-confirmed'}>
        <DetailSection title="Daily readiness check">
          <Show when={mode() === '-confirmed'}><p role="status" class="t-success">Confirmed readback. Saved value and revision match.</p></Show>
          <ConfigurationFacts rows={[
            { label: 'Daily time', value: mode() === '-confirmed' ? '10:15 · Asia/Bangkok' : '09:30 · Asia/Bangkok' },
            { label: 'Scope', value: botScope }, { label: 'Trigger', value: 'Daily schedule' },
          ]} />
          <a href="#/library/wave-3-bot-scoped">Run history</a>
        </DetailSection>
        <PolicyObservation><p>{mode() === '-confirmed' ? 'Saved · schedule application unconfirmed.' : 'Last scheduled day processed · 2026-12-02'}</p></PolicyObservation>
        <Show when={mode() === '-automations'}>
          <DetailSection title="Focus changes">
            <ConfigurationFacts rows={[
              { label: 'Trigger', value: 'Every 15s' }, { label: 'Events', value: 'Task, question, execution' },
              { label: 'Scope', value: botScope }, { label: 'Status', value: 'Enabled' },
            ]} />
          </DetailSection>
        </Show>
      </Match>
      <Match when={mode() === '-run'}>
        <DetailSection title="Run observation" action={<Button label="Close run observation" icon="x" iconOnly onClick={() => { location.hash = '/library/wave-3-bot-scoped'; }} />}>
          <ConfigurationFacts rows={[
            { label: 'Run', value: 'Daily readiness check' }, { label: 'State', value: 'Unknown outcome' },
            { label: 'Scope', value: botScope }, { label: 'Evidence', value: 'Wake receipt missing' },
          ]} />
        </DetailSection>
      </Match>
      <Match when={['-runs', '-scoped', '-unavailable', '-empty'].includes(mode())}>
        <DetailSection title={mode() === '-scoped' ? 'Daily readiness check · Runs' : 'Wake and run history'}>
          <p class="muted">{mode() === '-scoped' ? 'This automation' : 'All wakes'} · {botScope}</p>
          <Switch>
            <Match when={mode() === '-unavailable'}><ErrorBanner text="Run history unavailable. Current outcomes are unknown." /></Match>
            <Match when={mode() === '-empty'}><Empty text="No wake runs recorded for this scope." /></Match>
            <Match when={true}>
              <ul class="bot-run-history" aria-label="Bot runs">
                <For each={runs.filter(row => mode() !== '-scoped' || row.scheduled)}>{(run, i) =>
                  <RunHistoryRow href="#/library/wave-3-bot-run" returnKey={'example-run-' + i()}
                    title={run.scheduled ? 'Daily readiness check' : 'Manual wake'} at={NOW - (i() + 1) * 60_000} summary={run.summary}
                    state={run.unknown ? <span class="badge t-attention bot-run-unknown"><Icon name="circle-dashed" /> Unknown outcome</span>
                      : <StateBadge family="botRun" state={run.state} />} />
                }</For>
              </ul>
            </Match>
          </Switch>
        </DetailSection>
      </Match>
      <Match when={true}>
        <Show when={mode() === '-denied'}><ErrorBanner text="Access denied. The saved value is intact." /></Show>
        <DetailSection title="Bot settings">
          <ConfigurationFacts rows={[
            { label: 'Purpose', value: 'Report readiness and follow up on stuck work.' },
            { label: 'Scope', value: botScope }, { label: 'Revision', value: '7' }, { label: 'Profile', value: 'Operations' },
          ]} />
        </DetailSection>
        <PolicyObservation><p>{mode() === '-denied' ? 'Read-only access to these values.' : 'Fleet permits this account to edit these values.'}</p></PolicyObservation>
        <DetailSection title="Project memory" href="#/library/wave-3-bot-memory">
          <ConfigurationFacts rows={[{ label: 'Scope', value: botScope }, { label: 'Revision', value: '3' }]} />
        </DetailSection>
      </Match>
    </Switch>
  </article>;
}
