// Invented account readings and delivered counts. Task-supplied usage gives the scale of the example.
export const accounts = [
  { id: 'codex-main', name: 'Codex · Main', used: 62, resetText: 'Resets in 2h', switchPct: 80 },
  { id: 'codex-team', name: 'Codex · Team', used: 28, resetText: 'Resets in 5h', switchPct: 90 },
  { id: 'agy-main', name: 'Antigravity · Main', used: 45, resetText: 'Resets in 6h', switchPct: 80 },
  { id: 'claude-team', name: 'Claude · Team', used: 83, resetText: 'Resets in 4h', switchPct: 85 },
];
export const thirty = {
  delivered: 142, dates: '12 Nov–11 Dec UTC', previousDates: '13 Oct–11 Nov UTC', spend: { billedUsd: 12.4, subscriptionUsd: 8100 }, previous: { billedUsd: 9.1, subscriptionUsd: 7100 },
  coverage: { unpriced: [{ model: 'Gemini 3 Pro · Antigravity', tokens: '44.6M', runs: 395 }], unknownBot: 74, unknownCategory: 100 },
};
export const seven = {
  delivered: 28, dates: '5–11 Dec UTC', previousDates: '28 Nov–4 Dec UTC', spend: { billedUsd: 2.3, subscriptionUsd: 1560 }, previous: { billedUsd: 1.8, subscriptionUsd: 1404 },
  coverage: { unpriced: [{ model: 'Gemini 3 Pro · Antigravity', tokens: '10.2M', runs: 91 }], unknownBot: 77, unknownCategory: 100 },
};
