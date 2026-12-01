import { botPath } from '../bot-runs/paths.ts';

export const botsCatalogue = '/library/bots';
export const libraryBotsArrival = 'library-bots-arrival';
export function isBotBrowseRoute(path: string) {
  const base = path.split('?')[0];
  return base === '/library' || base === botsCatalogue;
}
export const newBotPath = botsCatalogue + '/new';
export const archiveBotPath = botsCatalogue + '/B-ARC-8144';
export const halConversation = '/conversations/00000000-0000-4000-8000-0000000001ff';
export const archiveConversation = '/conversations/00000000-0000-4000-8000-000000000200';
export const newBotFocus = 'bot-catalogue-new';

export const botTalk = {
  FLT: { scope: 'FLT', bot: botPath, conversation: halConversation, code: 'C-FLT-8145', name: 'HAL0', focus: 'hal0-talk-to-it' },
  ARC: { scope: 'ARC', bot: archiveBotPath, conversation: archiveConversation, code: 'C-ARC-8146', name: 'ARC PM', focus: 'archive-pm-talk-to-it' },
} as const;

export function botTalkOrigin(path: unknown) {
  if (typeof path !== 'string') return;
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  const tab = params.get('tab') ?? 'activity';
  if (params.has('pilot') || !['activity','tasks','settings','automations'].includes(tab)) return;
  // ARC has concrete mounted Tasks, Settings and Automations entry points.
  if (base === archiveBotPath && tab !== 'activity') return botTalk.ARC;
  if (base === botPath) return botTalk.FLT;
}

export const botConversationTarget = (path: string) =>
  Object.values(botTalk).find(target => target.conversation === path);

export function botEntryView(path: string) {
  const [base, query] = path.split('?');
  const params = new URLSearchParams(query);
  if (params.has('pilot')) return;
  if (base === newBotPath) return 'new';
  const tab = params.get('tab');
  if ([botPath, archiveBotPath].includes(base) && (tab === 'settings' || tab === 'automations')) return tab;
}

export const botEntryCases = [
  { path: botsCatalogue, label: 'Bot catalogue' },
  { path: botPath, label: 'HAL0 overview · Talk to it' },
  { path: halConversation, label: 'HAL0 conversation · direct entry' },
  { path: newBotPath, label: 'New bot rehearsal' },
  { path: newBotPath + '?case=forbidden', label: 'New bot · forbidden' },
  { path: newBotPath + '?case=unavailable', label: 'New bot · unavailable' },
  { path: botPath + '?tab=automations', label: 'HAL0 automations · sample observation' },
  { path: botPath + '?tab=automations&case=edit', label: 'HAL0 automations · local creation rehearsal' },
  { path: botPath + '?tab=settings', label: 'HAL0 settings and memory · read only' },
  { path: botPath + '?tab=settings&case=edit', label: 'HAL0 settings · local save rehearsal' },
  { path: botPath + '?tab=settings&case=wrong-scope', label: 'HAL0 settings · wrong scope' },
  { path: botPath + '?tab=settings&case=rejected', label: 'HAL0 settings · rejected save' },
  { path: botPath + '?tab=settings&case=uncertain', label: 'HAL0 settings · unknown save' },
  { path: botPath + '?tab=automations&state=disabled', label: 'HAL0 automation · disabled trigger' },
  { path: botPath + '?tab=automations&state=paused', label: 'HAL0 automation · paused bot' },
  { path: botPath + '?tab=automations&state=manual', label: 'HAL0 automation · manual trigger' },
  { path: botPath + '?tab=automations&state=unknown', label: 'HAL0 automation · unknown timer' },
  { path: botPath + '?tab=tasks&bucket=active', label: 'HAL0 Tasks · active' },
  { path: botPath + '?tab=tasks&bucket=waiting', label: 'HAL0 Tasks · waiting' },
  { path: botPath + '?tab=tasks&bucket=history', label: 'HAL0 Tasks · historical' },
  { path: archiveBotPath + '?tab=tasks', label: 'ARC Bot Tasks' },
  { path: archiveConversation, label: 'ARC PM conversation · direct entry' },
] as const;
