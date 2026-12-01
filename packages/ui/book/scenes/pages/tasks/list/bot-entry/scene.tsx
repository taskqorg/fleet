import { createSignal, Show } from 'solid-js';
import { Button, DetailHead, DetailSection, EntityPicker, ErrorBanner, KvRow, TextField,
  type Ops } from '../../../../../../src/index.ts';
import { bookCloseContext, bookGo, closeBookOuter, isLiveEntry } from '../routes.ts';
import { botPath } from '../bot-runs/paths.ts';
import { botEntryView, botsCatalogue, archiveBotPath, isBotBrowseRoute, libraryBotsArrival, newBotFocus } from './paths.ts';
import { BotConfigurationScene, BotSectionIdentity, BotSectionTabs, botIdentity } from '../configure/bot.tsx';

type Request = Ops['bot_settings_save']['request'];
type Settings = Request['settings'];
const blank: Settings = { name: '', purpose: '', profileId: '', instructions: '', soul: '' };
const projects = [{ id: 'fixture-fleet', label: 'Fleet', sub: 'FLT', icon: 'folder-open' }] as const;
const profiles = [{ id: 'fixture-reviewer', label: 'Preview reviewer', icon: 'bot' }, { id: 'fixture-coordinator', label: 'Preview coordinator', icon: 'bot' }] as const;
const rehearsalId = '00000000-0000-4000-8000-000000000201';

function NewBot(p: { path: string }) {
  const mode = new URLSearchParams(p.path.split('?')[1]).get('case') ?? 'simulate';
  const close = () => bookCloseContext(botsCatalogue, newBotFocus);
  const [project, setProject] = createSignal<string|null>(null);
  const [settings, setSettings] = createSignal<Settings>(blank);
  const [invalid, setInvalid] = createSignal(false);
  const [receipt, setReceipt] = createSignal<Request>();
  const field = (name: keyof Settings, value: string) => setSettings(previous => ({ ...previous, [name]: value }));
  const missingName = () => invalid() && !settings().name.trim();
  const missingProfile = () => invalid() && !settings().profileId;
  let area: HTMLElement;
  const confirm = () => {
    if (mode !== 'simulate' || receipt() || !project()) return;
    setInvalid(true);
    const value = settings();
    if (!value.name.trim() || !profiles.some(profile => profile.id === value.profileId)) {
      requestAnimationFrame(() => area.querySelector<HTMLElement>(!value.name.trim() ? '[data-bot-name] input' : '[data-bot-profile] .ep-btn')?.focus());
      return;
    }
    // The request shape matches creation. This callback records only a local receipt.
    setReceipt({ botId: rehearsalId, projectId: project()!, baseRevision: 0, settings: { ...value, name: value.name.trim() } });
    requestAnimationFrame(() => area.querySelector<HTMLElement>('[data-bot-receipt]')?.focus({ preventScroll: true }));
  };
  return <article ref={e => { area = e; }} class="detail stack bot-entry" data-ui="detail" data-bot-new data-book-arrival tabindex={-1} aria-label="New bot">
    <DetailHead title="New bot" closeLabel="Close New bot and return to Bots" onClose={close} state="Synthetic rehearsal" />
    <Show when={mode === 'simulate'} fallback={
      <ErrorBanner text={mode === 'forbidden' ? 'The rehearsal caller lacks authority to create a bot in this project.' :
        'Bot creation is unavailable in this rehearsal. Project or profile data could not be read.'} />}>
      <Show when={receipt()} keyed fallback={
        <>
          <DetailSection title="Settings">
            <EntityPicker label="Project" nodes={[...projects]} value={project()} onChange={id => { setProject(id); field('profileId', ''); }} />
            <div data-bot-name><TextField label="Name" value={settings().name} onChange={v => field('name',v)} error={missingName() ? 'Enter a bot name' : undefined} /></div>
            <TextField label="Purpose" multiline value={settings().purpose} onChange={v => field('purpose',v)} />
            <div data-bot-profile><EntityPicker label="Fleet profile" nodes={[...profiles]} value={settings().profileId || null}
              disabledReason={project() ? undefined : 'Select a project first'} onChange={id => field('profileId',id ?? '')} /></div>
            <Show when={missingProfile()}><p role="alert">Select an available Fleet profile.</p></Show>
            <TextField label="Instructions" multiline value={settings().instructions} onChange={v => field('instructions',v)} />
            <TextField label="SOUL" multiline value={settings().soul} onChange={v => field('soul',v)} />
          </DetailSection>
          <div class="connected-links">
            <Button label="Create bot" kind="primary" disabledReason={project() ? undefined : 'Select a project first'} onClick={confirm} />
            <Button label="Cancel" kind="quiet" onClick={close} />
          </div>
        </>
      }>{saved =>
        <section tabindex={-1} data-bot-receipt aria-label="Simulated creation receipt" class="stack">
          <h3>Bot creation rehearsed</h3>
          <KvRow label="Name" value={saved.settings.name} />
          <KvRow label="Project" value="Fleet" />
          <KvRow label="Settings revision" value="1 · simulated" />
          <p class="muted">The receipt is local to this preview.</p>
          <Button label="Done" kind="primary" onClick={close} />
        </section>}
      </Show>
    </Show>
  </article>;
}

function BotConfiguration(p: { path: string; tab: 'settings'|'automations' }) {
  const [base, query] = p.path.split('?');
  const scope = base === archiveBotPath ? 'ARC' : 'FLT';
  const identity = botIdentity[scope];
  const requested = new URLSearchParams(query).get('case');
  const mode = requested && ['edit','uncertain','rejected','conflict','wrong-scope','denied','unavailable','empty'].includes(requested) ? requested : 'readonly';
  const fromLibrary = () => isLiveEntry() && typeof history.state?.libraryTreeOrigin === 'string'
    && isBotBrowseRoute(history.state.libraryTreeOrigin) && history.state?.libraryTreeOrigin === history.state?.bookFrom;
  const close = () => {
    if (!closeBookOuter(isBotBrowseRoute)) bookCloseContext(botsCatalogue, libraryBotsArrival);
  };
  return <article class="detail stack bot-entry" data-ui="detail" data-bot-config data-book-arrival tabindex={-1} aria-label={identity.name + ' configuration'}>
    <BotSectionIdentity scope={scope} talk appearanceHidden={['denied','unavailable','wrong-scope'].includes(mode)} status={mode === 'readonly' ? 'Read-only fixture' : 'Local fixture'}
      onClose={p.tab === 'settings' && (base === botPath || fromLibrary()) ? close : undefined}
      closeLabel="Close Settings and return to Library" />
    <BotSectionTabs scope={scope} value={p.tab} onChange={next => { if (next !== p.tab) bookGo(next === 'activity' ? botPath : base + '?tab=' + next); }} />
    <BotConfigurationScene tab={p.tab} mode={mode} scope={scope} path={p.path} />
  </article>;
}

export function BotEntry(p: { path: string }) {
  const view = botEntryView(p.path);
  return view === 'new' ? <NewBot path={p.path} /> : view ? <BotConfiguration path={p.path} tab={view} /> : null;
}
