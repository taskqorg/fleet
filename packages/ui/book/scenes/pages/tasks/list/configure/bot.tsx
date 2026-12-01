import { createSignal, For, Show } from 'solid-js';
import { Avatar, Button, DetailHead, DetailSection, Empty, ErrorBanner, KvRow, TabBar } from '../../../../../../src/index.ts';
import { FixtureEditor, failure } from './editor.tsx';
import { botPort, triggerPort } from './ports.ts';
import { ConfigureLink } from './links.tsx';
import { TalkToBot } from '../bot-entry/launch.tsx';
import { automationRunsFocus, botTabs, readinessAutomation, runsAddress } from '../bot-runs/paths.ts';
import { bookCloseContext, bookOpenContext } from '../routes.ts';
import { AutomationCreate, type AutomationDraft } from './automation-create.tsx';
import { BotAppearance, savedBotAvatar } from './bot-appearance.tsx';

const automationCreateFocus = 'hal0-automation-new';
const observedSchedules = ['DAILY SAMPLE PRICE REVIEW', 'DAILY SAMPLE RECONCILIATION'];
const [createdAutomation, setCreatedAutomation] = createSignal<AutomationDraft | null>(null, { ownedWrite: true });

export type BotScope = 'FLT' | 'ARC' | 'TST';
export const botIdentity = {
  FLT: { name: 'HAL0', project: 'Fleet' },
  ARC: { name: 'ARC PM', project: 'ARC' },
  TST: { name: 'Harbor coordinator', project: 'Harbor' },
};
type ManagedBotScope = Exclude<BotScope, 'TST'>;
export function BotSectionIdentity(p: { scope: ManagedBotScope; talk?: boolean; status?: string; onClose?: () => void; closeLabel?: string; appearanceHidden?: boolean }) {
  const identity = () => botIdentity[p.scope];
  const appearance = () => savedBotAvatar(p.scope === 'FLT' && !p.appearanceHidden ? 'B-FLT-8149' : '');
  return <div data-bot-identity={p.scope} data-book-arrival tabindex={-1} aria-label={identity().name + ' · ' + identity().project}>
    <DetailHead title={identity().name} aside={identity().project} lead={<Avatar letter={identity().name} tone="neutral" size="lg" {...appearance()} />}
      actions={p.talk ? <TalkToBot scope={p.scope} /> : undefined} state={p.status}
      onClose={p.onClose} closeLabel={p.closeLabel} />
  </div>;
}

export function BotSectionTabs(p: { scope: ManagedBotScope; value: string; onChange: (next: string) => void }) {
  const tabs = () => p.scope === 'ARC' ? botTabs.filter(t => ['automations','tasks','settings'].includes(t.id)) : botTabs;
  return <TabBar label="Bot sections" tabs={tabs()} value={p.value} onChange={p.onChange} />;
}

const states = ['scheduled','disabled','paused','manual','unknown'] as const;
function automationState(value: string | null) {
  return states.find(s => s === value) ?? 'scheduled';
}

export function BotConfigurationScene(p: { tab: 'settings' | 'automations'; mode: string; scope?: BotScope; path?: string }) {
  const scope = p.scope ?? 'TST';
  const identity = botIdentity[scope];
  const mode = () => p.mode;
  const wrong = () => mode() === 'wrong-scope';
  const denied = () => wrong() || mode() === 'denied' || mode() === 'unavailable';
  const bot = botPort('settings', mode(), scope);
  const mem = botPort('memory', mode(), scope);
  const daily = triggerPort(mode(), scope);
  const params = new URLSearchParams(p.path?.split('?')[1]);
  const state = automationState(params.get('state'));
  const eligible = scope === 'FLT' && mode() === 'edit';
  const creating = eligible && params.get('edit') === 'new';
  const parent = (p.path?.split('?')[0] ?? '/library/bots/B-FLT-8149') + '?tab=automations&case=edit';
  const closeCreate = () => bookCloseContext(parent, automationCreateFocus);
  const botSnapshot = bot.snapshot(), memorySnapshot = mem.snapshot(), dailySnapshot = daily.snapshot();
  const [dailyTime, setDailyTime] = createSignal(dailySnapshot.fields.find(f => f.label === 'Daily time')?.value ?? '');
  const timer = () => state === 'manual' || state === 'disabled' || state === 'paused' ? null
    : state === 'unknown' || !dailyTime() ? 'Unknown' : 'Tomorrow at ' + dailyTime();
  return <section class="stack fixture-scene" data-bot-scope={scope}
    aria-label={p.tab === 'settings' ? 'Settings and memory' : 'Automations'}
    data-scene={p.tab === 'settings' ? 'DB-BOT-SETTINGS-GRANTS'
      : scope === 'FLT' && (params.get('state') === null) ? 'DB-BOT-AUTOMATIONS' : 'DB-BOT-AUTOMATION-DISABLED'}>
    <Show when={!denied()} fallback={<ErrorBanner text={wrong() ? 'The requested project does not own this bot. Its project is ' + identity.project + '.' : failure(mode())!} />}>
      <Show when={p.tab === 'settings'} fallback={
        <Show when={!creating} fallback={<AutomationCreate close={closeCreate} create={draft => {
          setCreatedAutomation(draft);
          closeCreate();
        }} />}>
          <Show when={mode() !== 'empty'} fallback={<Empty text="No automations yet." />}>
            <Show when={scope === 'FLT'}>
              <DetailSection title="Automations" action={<Show when={eligible}>
                <span data-book-focus={automationCreateFocus}>
                  <Button label="New automation" icon="plus" kind="primary" onClick={() => bookOpenContext(
                    '/library/bots/B-FLT-8149?tab=automations&edit=new&case=edit', automationCreateFocus, ['[data-bot-config]'],
                  )} />
                </span>
              </Show>}>
                <Show when={eligible && createdAutomation()}>{draft =>
                  <p role="status" data-automation-receipt>Simulated creation for {draft().name}.</p>
                }</Show>
                <For each={observedSchedules}>{name =>
                  <div data-automation-observed><KvRow label={name} value="Daily schedule" /></div>
                }</For>
              </DetailSection>
            </Show>
            <DetailSection title="Trigger and outcome">
              <KvRow label="Execution project" value={identity.project} />
              <KvRow label="Bot" value={state === 'paused' ? 'Paused · future wakes blocked' : 'Available'} />
              <KvRow label="Trigger" value={state === 'disabled' ? 'Disabled' : 'Enabled'} />
              <KvRow label="Cause" value={state === 'manual' ? 'Manual · on demand' : 'Daily schedule'} />
              <Show when={timer()}>{next => <KvRow label="Next scheduled run" value={next()} />}</Show>
              <KvRow label="Last outcome" value={state === 'unknown' || state === 'manual' ? 'No observation'
                : scope === 'ARC' ? 'Running · sampled outcome' : scope === 'FLT' ? 'Succeeded · sampled outcome' : 'No run observed'} />
              <KvRow label="Capability" value={mode() === 'readonly' ? 'Read only in this fixture' : 'Local fixture editor'} />
              <Show when={scope === 'FLT'}>
                <div class="row fixture-actions">
                  <ConfigureLink to="/library/bots/B-FLT-8149?tab=runs" label="Bot Runs" />
                  <ConfigureLink to={runsAddress('all','normal',readinessAutomation.id)} label="Automation runs"
                    focus={automationRunsFocus} onFollow={() => bookOpenContext(
                      runsAddress('all','normal',readinessAutomation.id), automationRunsFocus, ['[data-bot-config]'],
                    )} />
                </div>
              </Show>
              <Show when={scope === 'TST'}>
                <ConfigureLink to={'/library/bots/B-TST-1?tab=runs&automation=fixture-daily' + (mode() === 'edit' ? '' : '&case=' + mode())}
                  label="Run history" focus="configure-run-history" contextual />
              </Show>
            </DetailSection>
            <Show when={state === 'scheduled'}>
              <FixtureEditor title="Daily readiness check" state={mode()} snapshot={dailySnapshot} port={daily} revisionLabel="Trigger revision"
                onVerified={snapshot => setDailyTime(snapshot.fields.find(f => f.label === 'Daily time')?.value ?? '')} />
            </Show>
          </Show>
        </Show>
      }>
        <DetailSection title="Scope">
          <KvRow label="Project" value={identity.project} />
          <KvRow label="Memory owner" value={identity.name + ' · ' + identity.project} />
          <Show when={scope !== 'TST'}><p class="muted">Starting revisions and editable values are synthetic.</p></Show>
          <Show when={scope === 'TST'}><ConfigureLink to="/projects/TST/setup" label="Open project Setup" /></Show>
          <Show when={scope === 'ARC'}><ConfigureLink to="/projects/ARC/setup" label="Open project Setup" /></Show>
        </DetailSection>
        <FixtureEditor title="Bot settings" state={mode()} snapshot={botSnapshot} port={bot} revisionLabel="Settings revision" />
        <Show when={scope === 'FLT'}><BotAppearance name={identity.name} editable={eligible} /></Show>
        <FixtureEditor title="Project memory" state={mode()} snapshot={memorySnapshot} port={mem} revisionLabel="Memory revision" privateValues />
      </Show>
    </Show>
  </section>;
}
