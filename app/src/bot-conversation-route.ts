import { access } from './access.ts';
import { navigate } from './router.ts';

const decode = (segment: string) => {
  try { return decodeURIComponent(segment); } catch { return segment; }
};

export function botConversationRoute(path: string) {
  const match = /^\/conversations\/([^/]+)\/from\/([^/]+)\/?$/.exec(path);
  return match ? { session: decode(match[1]), bot: decode(match[2]) } : null;
}

export type BotReturnView = { detail: number; tree: number; work: number; standalone: boolean; query: string };

export function botReturnView(): BotReturnView | undefined {
  return history.state?.botReturnView;
}

export function botConversationOrigin() {
  const source: unknown = history.state?.botConversationOrigin;
  if (typeof source !== 'string') return null;
  const match = /^\/library\/bots\/([^/?]+)\/?(?:\?(.*))?$/.exec(source);
  return match ? { url: source, bot: decode(match[1]), query: match[2] ?? '' } : null;
}

export function openStandaloneFromBotConversation(session: string) {
  const origin = botConversationOrigin();
  history.replaceState({ ...history.state, focusBotConversationMenu: true }, '');
  navigate(`/conversations/${encodeURIComponent(session)}`, {
    state: { botConversationOrigin: origin?.url, botReturnView: botReturnView() },
  });
}

export function returnToBot(bot: string) {
  if (botConversationOrigin()) history.back();
  else navigate('/library/bots/' + encodeURIComponent(bot), { replace: true, state: { focusTalkToBot: true } });
}


export function botChangeComposer(botId: string, source: string, text: string) {
  return { botChange: { botId, source, text, identity: access.value.identity } };
}

export function botChangeDraft(botId: string): { source: string; text: string } | undefined {
  const draft = history.state?.botChange;
  if (draft?.botId === botId && typeof draft.source === 'string' && typeof draft.text === 'string'
    && draft.identity?.identityKey === access.value.identity?.identityKey && draft.identity?.grantsVersion === access.value.identity?.grantsVersion
    && access.value.identity) return draft;
}
