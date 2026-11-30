import { currentUrl, navigate } from './router.ts';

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

export function openBotConversation(session: string, view: BotReturnView, bot?: string) {
  const canonical = `/conversations/${encodeURIComponent(session)}`;
  history.replaceState({ ...history.state, botReturnView: view }, '');
  navigate(bot ? `${canonical}/from/${encodeURIComponent(bot)}` : canonical, {
    state: { botConversationOrigin: currentUrl(), botReturnView: view },
  });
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
