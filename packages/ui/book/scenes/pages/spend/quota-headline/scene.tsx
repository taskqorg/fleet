import { createSignal, For, Show } from 'solid-js';
import { AccountQuota, Choice, money, type Quota, type SpendPair } from '../../../../../src/index.ts';

import { accounts, seven, thirty } from './fixture.ts';

export type SpendCoverage = {
  unpriced: { model: string; tokens: number | string | null; runs: number }[];
  unknownBot: number | null; unknownCategory: number | null;
};

export function QuotaHeadline(p: {
  accounts: Quota[] | undefined; delivered: number | null; dates: string; previousDates: string;
  spend: SpendPair | null; previous: SpendPair | null | undefined; coverage?: SpendCoverage;
}) {
  const moneyText = (amount: number) => money(amount).text;
  const change = (side: 'billedUsd' | 'subscriptionUsd') => {
    if (!p.spend || !p.previous) return '';
    const delta = p.spend[side] - p.previous[side];
    return `· ${delta < 0 ? '−' : '+'}${moneyText(Math.abs(delta))} vs ${p.previousDates || 'previous period'}`;
  };
  return <section class="panel amount-panel stack" aria-label="Spend headline">
    <header class="amount-heading"><h2>Subscription quota used</h2><span class="muted">Current readings · all projects</span></header>
    <Show when={p.accounts?.length} fallback={<p class="muted">Quota readings unavailable.</p>}>
      <div class="spend-quota-grid">
        <For each={p.accounts}>{account => <div><strong>{account.name}</strong><AccountQuota quota={account} /></div>}</For>
      </div>
    </Show>
    <div class="amount-heading">
      <span><strong class="mono">{p.delivered?.toLocaleString() ?? '—'}</strong> delivered tasks</span>
      <span class="muted">{p.dates}</span>
    </div>
    <div class="spend-coverage">
      <p><strong>{p.spend ? (p.spend.partial ? 'at least ' : '≈ ') + moneyText(p.spend.billedUsd) : '—'}</strong> billed through provider keys
        <span class="muted"> {change('billedUsd')}</span>
      </p>
      <p><strong>{p.spend ? (p.spend.partial ? 'at least ' : '≈ ') + moneyText(p.spend.subscriptionUsd) : '—'}</strong> subscription value at list price, not billed
        <span class="muted"> {change('subscriptionUsd')}</span>
      </p>
      <p><strong>Coverage</strong> <span class="muted">· {p.coverage?.unknownBot == null ? 'Bot share unknown' : Math.round(p.coverage.unknownBot) + '% of priced spend has unknown bot'}
        {' · '}{p.coverage?.unknownCategory == null ? 'Category share unknown' : Math.round(p.coverage.unknownCategory) + '% has unknown category'}</span></p>
      <Show when={p.coverage} fallback={<p class="muted">Unpriced usage by model unavailable.</p>}>
        <For each={p.coverage?.unpriced} fallback={<p class="muted">No unpriced usage in this period.</p>}>{row =>
          <p><strong>{row.model}</strong> <span class="muted">· {row.tokens == null ? 'Tokens unavailable' : (typeof row.tokens === 'number' ? new Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 }).format(row.tokens) : row.tokens) + ' tokens'} · {row.runs.toLocaleString()} runs · Unpriced</span></p>}
        </For>
      </Show>
    </div>
  </section>;
}

export default function Scene() {
  const [period, setPeriod] = createSignal('30');
  const data = () => period() === '7' ? seven : thirty;
  return <article class="detail stack spend-page" aria-label="Spend">
    <header class="spend-header"><h1>Spend</h1>
      <Choice label="Period" value={period()} options={[{ id: '7', label: '7d' }, { id: '30', label: '30d' }]} onChange={setPeriod} />
    </header>
    <QuotaHeadline accounts={accounts} delivered={data().delivered} dates={data().dates} previousDates={data().previousDates}
      spend={data().spend} previous={data().previous} coverage={data().coverage} />
  </article>;
}
