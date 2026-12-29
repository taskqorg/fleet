import { createSignal, For, Show } from 'solid-js';
import { Choice, Disclosure, Icon, MarkedStatus, Sparkline, StatusMarker, StatusPill, money, utcClock, utcDayLabel } from './index.ts';
import type { PublicLimitsSnapshot, Reading, Subscription } from './public-limits-data.ts';

const names: Record<Subscription['provider'], string> = { claude: 'Claude', codex: 'Codex', antigravity: 'Antigravity' };
const modelNames = { gemini: 'Gemini models', mixed: 'Claude & GPT models' };

const timestamp = (ms: number) => utcDayLabel(new Date(ms)) + ' · ' + utcClock(ms);
const monthLabel = (value: string) => {
  const [year, month] = value.split('-');
  return ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'][Number(month) - 1] + ' ' + year;
};
const count = (n: number | null) => n == null ? 'Unknown' : n.toLocaleString('en-US');

type Horizon = 'day' | 'week';
const ranges = [{ id: 'day', label: '24 hours' }, { id: 'week', label: '7 days' }];
const rangeLabel = (h: Horizon) => h === 'day' ? '24-hour history' : '7-day history';
const periodLabel = (w: Reading) => w.period.startsWith('5h') ? '5-hour' : 'Weekly';

function WindowReading(p: { reading: Reading; horizon: Horizon; label: string }) {
  const w = () => p.reading;
  const history = () => w()[p.horizon];
  const display = () => w().pct == null ? 'Unknown' : `${Math.round(w().pct!)}%`;
  return <div class="limits-reading" data-pressure={(w().pct ?? 0) >= 90 ? 'high' : undefined}>
    <span class="limits-window">{periodLabel(w())}</span>
    <span class="limits-amount"><strong class="num">{display()}</strong><Show when={w().pct != null}><span>used</span></Show></span>
    <div class="limits-history" aria-label={rangeLabel(p.horizon)}>
      <Show when={history().some(value => value !== null)} fallback={<span class="limits-unmeasured">No readings</span>}>
        <Sparkline values={history()} ceiling={100} label={`${p.label}, ${rangeLabel(p.horizon)}, oldest to latest: ${history().map(v => v == null ? 'missing' : `${v}%`).join(', ')}`} />
      </Show>
    </div>
    <span class="limits-reset"><Show when={w().resetsMs} fallback="Reset unknown">{ms => <>Resets <time datetime={new Date(ms()).toISOString()}>{timestamp(ms())}</time></>}</Show></span>
  </div>;
}

function SubscriptionCard(p: { account: Subscription; horizon: Horizon }) {
  const a = () => p.account;
  const identity = () => `${names[a().provider]} #${a().number}`;
  const status = () => a().status === 'Available' ? 'working' : a().status === 'Host offline' ? 'problem' : a().status === 'Account re-auth pending' ? 'stalled' : 'unknown';
  const groups = () => a().provider === 'antigravity'
    ? [{ name: modelNames.gemini, readings: a().windows.filter(w => w.period.endsWith('-gemini-models')) },
       { name: modelNames.mixed, readings: a().windows.filter(w => w.period.endsWith('-claude-and-gpt-models')) }]
    : [{ name: '', readings: a().windows }];
  return <section class="limits-card" aria-label={identity()} data-provider={a().provider}>
    <div class="limits-card-head">
      <h2>{names[a().provider]} <span class="num">#{a().number}</span></h2>
      <StatusPill state={status()} text={a().status} />
    </div>
    <div class="limits-groups"><For each={groups()}>{group =>
      <div class="limits-group">
        <Show when={group.name}><h3>{group.name}</h3></Show>
        <For each={group.readings}>{reading => <WindowReading reading={reading} horizon={p.horizon} label={`${identity()} ${group.name} ${periodLabel(reading)}`} />}</For>
      </div>
    }</For></div>
    <Disclosure summary={<span aria-label={`Monthly usage and reading times for ${identity()}`}>Monthly usage</span>} summaryClass="limits-disclosure">
      <div class="limits-details">
        <For each={a().months}>{month => <div class="limits-month">
          <h3>{monthLabel(month.month)}<Show when={month.partial}><span> · Partial data</span></Show></h3>
          <dl>
            <div><dt>List-price estimate</dt><dd>{month.listPriceUsd == null ? 'Unknown' : money(month.listPriceUsd).text}</dd></div>
            <div><dt>Input tokens</dt><dd>{count(month.inputTokens)}</dd></div>
            <div><dt>Output tokens</dt><dd>{count(month.outputTokens)}</dd></div>
            <div><dt>Estimated resets</dt><dd>{count(month.estimatedResets)}</dd></div>
          </dl>
        </div>}</For>
        <p>Latest readings (UTC)</p>
        <ul><For each={groups()}>{group => <For each={group.readings}>{w =>
          <li>{[group.name, periodLabel(w)].filter(Boolean).join(' · ')}: {w.updatedMs == null ? 'Unknown' : timestamp(w.updatedMs)}</li>
        }</For>}</For></ul>
      </div>
    </Disclosure>
  </section>;
}

export function PublicLimits(p: { snapshot?: PublicLimitsSnapshot; stale?: boolean; failed?: boolean }) {
  const [horizon, setHorizon] = createSignal<Horizon>('week');
  const snapshotLabel = () => {
    if (p.snapshot) return p.stale ? 'Snapshot out of date' : 'Snapshot updated';
    return p.failed ? 'Snapshot unavailable' : 'Loading snapshot';
  };

  return <main class="public-limits" aria-label="Subscription limits">
    <div class="limits-brand"><div class="limits-width"><span class="limits-mark"><Icon name="gauge" /></span> Fleet</div></div>
    <div class="limits-width limits-content">
      <header class="limits-title">
        <div><h1>Subscription limits</h1><p>Quota used and reset times by subscription.</p></div>
        <div class="limits-freshness" role="status">
          <StatusMarker icon={p.stale || p.failed ? 'triangle-alert' : 'clock'} />
          <div><strong>{snapshotLabel()}</strong>
            <Show when={p.snapshot?.generatedMs}>{ms => <time datetime={new Date(ms()).toISOString()}>{timestamp(ms())}</time>}</Show>
          </div>
        </div>
      </header>
      <Show when={p.snapshot?.accounts.length} fallback={<section class="limits-empty panel" aria-label="Snapshot status">
        <MarkedStatus icon={p.failed ? 'triangle-alert' : 'activity'}>
          {p.snapshot ? 'No subscriptions in this snapshot.' : p.failed ? 'Public limits could not be loaded. Refresh to try again.' : 'Waiting for public limits.'}
        </MarkedStatus>
      </section>}>
        <div class="limits-tools">
          <span>Usage history</span>
          <Choice label="History range" value={horizon()} options={ranges} onChange={value => setHorizon(value === 'day' ? 'day' : 'week')} />
        </div>
        <div class="limits-cards">
          <For each={p.snapshot?.accounts} keyed={account => `${account.provider}:${account.number}`}>
            {account => <SubscriptionCard account={account()} horizon={horizon()} />}
          </For>
        </div>
        <footer class="limits-footer"><span>Gaps in charts indicate missing readings.</span><span>Times in UTC</span></footer>
      </Show>
    </div>
  </main>;
}
