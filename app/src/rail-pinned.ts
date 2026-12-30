import { createMemo } from 'solid-js';
import { life, railPinOrder, states, type AvatarState, type Harness, type RailPin, harnesses } from '../../packages/ui/src/index.ts';
import { timeOf } from '../../packages/ui/src/format.ts';
import type { BotListItem } from '../../contracts/generated/ops-bots.ts';
import type { SessionRow } from '../../contracts/generated/ops.ts';
import { DEFAULT_SESSION_SORT, formatView } from '../../packages/view-url/view-url.ts';
import { PIN_LISTS, prefs, scopeIds, prefsRead } from './prefs.ts';
import { useOp } from './store.ts';
import { botAvatarState, botPicture, botColor } from './bot-view.ts';

export { PIN_LISTS } from './prefs.ts';
const SESSION = 'session:', BOT = 'bot:';
const ms = (t?: string | null) => timeOf(t, undefined);
const botWords: Record<AvatarState, string> = { working: 'working', waiting: 'waiting for an answer', failed: 'failed', paused: 'paused', asleep: 'asleep' };

/** A conversation's avatar state: working, waiting and failed show; idle and finished conversations show plain. */
function sessionState(s: SessionRow): AvatarState | undefined {
  const l = s.openQuestions > 0 ? 'waiting' : life('session', s.state);
  return l === 'working' || l === 'waiting' || l === 'failed' ? l : undefined;
}

/** Resolve pinned names and states through the current caller's authorized lists. */
export function useWorkPins(open: () => boolean) {
  const list = (name: string) => prefs.value.rowPins[name] ?? [];
  const sessionIds = createMemo(() => list(PIN_LISTS.conversations));
  const botIds = createMemo(() => list(PIN_LISTS.bots).filter(id => id.startsWith(BOT)).map(id => id.slice(BOT.length)));
  const live = () => open() && prefsRead.value;
  // Bots: their names, pictures and states.
  const hasBotViews = () => prefs.value.views.some(v => v.list === 'conversations' && typeof v.view.bot === 'string');
  const bots = useOp('bot_list', () => live() && (botIds().length || hasBotViews()) ? scopeIds(false) : null, { quiet: 2000 });
  // Conversations: read by id, as the Conversations list reads its pinned rows (list_membership). An archived conversation
  // keeps its pin but leaves the zone until it is unarchived.
  const sessions = useOp('list_membership', () => (live() && sessionIds().length
    ? { ids: sessionIds().slice(0, 1000), lists: [{ name: 'sessions', filter: {}, group: 'none', sort: DEFAULT_SESSION_SORT }] }
    : null), { quiet: 2000 });
  const botById = createMemo(() => new Map((bots.data?.bots ?? []).map(b => [b.id, b])));
  const sessionById = createMemo(() => new Map(((sessions.data?.lists[0]?.rows ?? []) as SessionRow[]).map(s => [s.id, s])));

  const botPin = (key: string, b: BotListItem): RailPin => {
    const st = botAvatarState(b);
    return {
      key, name: b.name, word: botWords[st], state: st, asks: st === 'waiting', at: ms(b.lastRunAt),
      mark: { letter: b.name, tone: 'success', picture: botPicture(b), color: botColor(b) },
      href: formatView({ view: 'conversations', bot: b.code || b.id }),
    };
  };
  const pins = createMemo<RailPin[]>(() => {
    const keys = railPinOrder(list(PIN_LISTS.order), [...botIds().map(id => BOT + id), ...sessionIds().map(id => SESSION + id)]);
    return keys.flatMap((key): RailPin[] => {
      if (key.startsWith(BOT)) {
        const b = botById().get(key.slice(BOT.length));
        return b ? [botPin(key, b)] : [];
      }
      const id = key.slice(SESSION.length), s = sessionById().get(id);
      if (!s || s.archivedAt != null) return [];
      const st = sessionState(s);
      const h = s.harness && s.harness in harnesses ? (s.harness as Harness) : undefined;
      return [{
        key, name: s.title ?? 'New conversation', href: '/conversations/' + encodeURIComponent(s.code ?? id), state: st, asks: s.openQuestions > 0,
        word: (states.session as Record<string, { label: string }>)[s.state]?.label.toLowerCase() ?? s.state, at: ms(s.activityAt),
        mark: h ? { harness: h, tone: 'neutral' } : { letter: s.title ?? 'C', tone: 'neutral' },
      }];
    });
  });

  return {
    pins: () => live() ? pins() : [],
    canOpenBot: (id: string) => live() && (bots.data?.bots ?? []).some(b => b.id === id || b.code?.toLowerCase() === id.toLowerCase()),
  };
}
