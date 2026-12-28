// System idle: the Problem ledger, remaining readiness checks, spend and hourly service errors.
import { createMemo, createSignal, For, Show } from 'solid-js';
import {
  AgeChip, Button, DetailSection, ErrorBanner, FigureTile, Icon, KvRow, Num, ProblemRow, ReadinessFindings, Skeleton, SplitButton, cause, duration, billedText, hostLabel, notBilledText, spendMeasured, spendOf,
  type CostFigureLike, type ReadinessFinding,
} from '../../../packages/ui/src/index.ts';
import type { HostProblem, HostRow, ProblemRow as LedgerProblem, RunnerRun } from '../../../contracts/generated/ops.ts';
import { op, type Ops } from '../api.ts';
import { useOp } from '../store.ts';
import { useHostName } from '../host-names.ts';
import { share } from '../share.ts';
import { prefsRead } from '../prefs.ts';
import { accountHosts, accountName, nearLimit, readinessText, tightest, useAccountLimits, useCompatProfiles } from './accounts.tsx';
import { dailySeries, partialTaskCost, spendRequest } from './spend.tsx';
import { profileGaps, type CompatAccount, type CompatProfile } from '../compat.ts';
import type { navigate } from '../router.ts';
import { needsAttention, problemDestination, problemPausedOwnerLabel, snoozeRequest } from './problem-signals.ts';
import { phaseOf, problemTitle, useProblemPhaseUpdate } from './problems.tsx';

const HOUR = 36e5;
/** A telemetry finding without its sentence (every rule writes one): the generic words, never the cause code. */
export const FINDING = 'A health check found something unusual';
const hostPath = (id: string) => `/hosts/${encodeURIComponent(id)}`;

export function hostProblemTitle(p: HostProblem): string {
  switch (p.kind) {
    case 'browser-production-unready': return 'Production browser readiness';
    case 'version-behind': return 'Executor version behind';
    case 'refuses_starts': return 'Refuses starts';
    default: return `Edge answers ${p.route} with ${p.status}`;
  }
}

/** The facts beside a host problem. A start refusal without its words (a scoped viewer) still says what it means. */
export function hostProblemFacts(p: HostProblem): string {
  if (p.detail || p.location) return p.detail || p.location || '';
  return p.kind === 'refuses_starts' ? 'Every waiting start lists this host among its refusals' : '';
}

type ReadinessCheck = {
  title: string; facts: string; severity: 'warning' | 'failure'; count: number;
  /** Newest occurrence (ms), shown as an age. */
  at?: number;
  open: { label: string; path: string };
};

/** First sentence of a plain cause: the row title; the rest is the fix. */
export const firstSentence = (t: string) => { const i = t.indexOf('. '); return i < 0 ? [t.replace(/\.$/, ''), ''] : [t.slice(0, i), t.slice(i + 2)]; };

/**
 * When each host last started a run that did not fail (ms, by host id). A failed start on a host before that moment is
 * history, not a current problem: the host has started work since (a later run, or a later readiness check that passed).
 */
export function hostRecoveredAt(runs: readonly RunnerRun[]): Map<string, number> {
  const out = new Map<string, number>();
  for (const r of runs) {
    if (!r.hostId || r.startedAt == null || r.state === 'failed') continue;
    if (r.startedAt > (out.get(r.hostId) ?? 0)) out.set(r.hostId, r.startedAt);
  }
  return out;
}

/** Failed runs of the last hour by host and cause (OR-58), after the host's latest good start: one problem per pair, with how many and the newest. */
export function hostFailures(runs: readonly RunnerRun[], now: number): Map<string, { cause: string; text: string; n: number; at: number }[]> {
  const out = new Map<string, Map<string, { cause: string; text: string; n: number; at: number }>>();
  const recovered = hostRecoveredAt(runs);
  for (const r of runs) {
    if (r.state !== 'failed' || !r.hostId || !r.problem) continue;
    const at = r.endedAt ?? r.lastSeenAt ?? r.startedAt ?? 0;
    if (now - at > HOUR || (r.startedAt ?? at) <= (recovered.get(r.hostId) ?? 0)) continue;
    const c = cause(r.problem);
    const byCause = out.get(r.hostId) ?? new Map();
    const cur = byCause.get(c.id) ?? { cause: c.id, text: c.text, n: 0, at: 0 };
    cur.n++; cur.at = Math.max(cur.at, at);
    byCause.set(c.id, cur); out.set(r.hostId, byCause);
  }
  return new Map([...out].map(([h, m]) => [h, [...m.values()].toSorted((a, b) => b.n - a.n)]));
}

/** Readiness observations without a producer in the Problem ledger. */
export function expectedHostOffline(host: HostRow, fresh: boolean): boolean {
  return !fresh && host.availability === 'intermittent' && host.running === 0;
}

function readiness(input: {
  hosts: readonly HostRow[]; fresh: (h: HostRow) => boolean;
  subs: Ops['subscription_limits']['reply']['subscriptions']; accounts: readonly Record<string, unknown>[];
  profiles: readonly CompatProfile[];
}): ReadinessCheck[] {
  const out: ReadinessCheck[] = [];
  const labels = new Map(input.hosts.map(h => [h.id, hostLabel(h)]));
  for (const h of input.hosts) {
    const open = { label: 'Open host', path: hostPath(h.id) };
    if (!h.lastSeenAt && !expectedHostOffline(h, false)) out.push({ severity: 'warning', count: 1, open,
      title: `${hostLabel(h)}: not seen`, facts: 'never polled' });
    if (!input.fresh(h)) continue;
    for (const p of h.problems) out.push({ severity: 'failure', count: 1, open,
      title: `${hostLabel(h)}: ${hostProblemTitle(p)}`, facts: hostProblemFacts(p) });
    const outdated = (h.harnessVersions ?? []).filter(v => v.observed && v.observed !== v.expected);
    if (outdated.length) out.push({ severity: 'warning', count: 1, open,
      title: `${hostLabel(h)}: agent CLI drift`, facts: outdated.map(v => `${v.harness} ${v.observed}, expected ${v.expected}`).join(' · ') });
  }
  for (const s of input.subs) {
    const p = tightest(s);
    if (s.intake !== 'paused' && nearLimit(p)) out.push({ severity: 'warning', count: 1,
      open: { label: 'Open account', path: `/hosts/limits/${encodeURIComponent(s.id)}` }, at: p!.readingAt ?? undefined,
      title: `${accountName(s)}: ${p!.left ?? '?'}% left`, facts: `${s.harness} · ${p!.period}${p!.low ? ' · below its Low mark' : ''}` });
  }
  // J5: an account no host can start runs for; dispatch would skip it, so it shows before work waits on it.
  for (const a of input.accounts) {
    if ((a as { intake?: string }).intake === 'paused') continue;
    const hosts = accountHosts(a as never);
    if (hosts.some(c => c.readiness === 'ready')) continue;
    const id = String(a.id), name = String(a.name ?? a.id);
    out.push({ severity: 'warning', count: 1,
      open: { label: 'Open account', path: `/hosts/limits/${encodeURIComponent(id)}` },
      title: hosts.length ? `${name}: no host can run it` : `${name}: no host has a login`,
      facts: hosts.map(c => `${labels.get(c.hostId) ?? c.hostId}: ${readinessText(c)}`).join(' · ') || `${String(a.harness ?? '')} account without a host binding` });
  }
  // J5: a profile whose model no ready binding is known to serve; its tasks wait and route decisions name the skips.
  for (const g of profileGaps(input.profiles, input.accounts as CompatAccount[])) {
    out.push({ severity: 'warning', count: 1, at: g.probedAt,
      open: { label: 'Open profile', path: `/library/agents/${encodeURIComponent(g.profile.id)}` },
      title: `Profile ${g.profile.id}: no account offers ${g.model}`,
      facts: `probed on ${g.hosts.length} ${g.hosts.length === 1 ? 'host' : 'hosts'} · its tasks wait with this cause · route decisions name the skipped accounts` });
  }
  const rank = (p: ReadinessCheck) => p.severity === 'failure' ? 0 : 1;
  return out.toSorted((a, b) => rank(a) - rank(b) || (b.at ?? 0) - (a.at ?? 0));
}

function AttentionRow(props: {
  problem: LedgerProblem; clockOffsetMs: number; canSnooze: boolean; onOpen: typeof navigate;
  refresh: () => Promise<unknown>; focusAfter: () => HTMLElement | undefined;
}) {
  const change = useProblemPhaseUpdate(props.refresh, props.focusAfter);
  const p = () => props.problem;
  const destination = createMemo(() => problemDestination(p()));
  const snooze = (days?: 1 | 7) => change.update(snoozeRequest(p().id, Date.now() + props.clockOffsetMs, days));

  return <>
    <ProblemRow severity={p().severity === 'critical' ? 'failure' : 'warning'} title={problemTitle(p().text)} count={p().count}
      facts={<>{p().severity === 'critical' ? 'Critical' : 'Normal'} · {phaseOf(p(), false).text}
        {' · '}{problemPausedOwnerLabel(p()) ?? p().ownerName ?? (p().ownerBotId ? 'Owner name unavailable' : 'No owner')}{' '}
        <AgeChip t={Date.parse(p().seenAt)} clockOffsetMs={props.clockOffsetMs} /></>}
      actions={[]} link={{ ...destination(), onOpen: opener => props.onOpen(destination().href, { retainSource: true, opener }) }}
      extraAction={<Show when={props.canSnooze}>
        <SplitButton main={{ label: 'Snooze 24h', onClick: () => void snooze(1) }}
          disabledReason={change.busy() ? 'Snoozing' : undefined}
          alternatives={[
            { label: '7d', onClick: () => void snooze(7) },
            { label: 'Until cleared', onClick: () => void snooze() },
          ]} />
      </Show>} />
    <Show when={change.error()}>{error => <ErrorBanner text={error()} />}</Show>
  </>;
}

const readinessFinding = (p: LedgerProblem): ReadinessFinding | undefined => {
  const explicit = (p.data as { readiness?: ReadinessFinding } | undefined)?.readiness;
  if (explicit) return explicit;
  if (p.rule === 'placement-defect') {
    const [first, rest] = firstSentence(p.text);
    const dest = problemDestination(p);
    const remedy = rest.replace(/^Action:\s*/i, '').trim() || 'Inspect in Problems.';
    return {
      id: p.id,
      title: problemTitle(first),
      scope: p.projectId ?? 'System',
      actor: p.phase === 'escalated' || !p.ownerName || p.ownerPaused ? 'Operator' : p.ownerName,
      remedy,
      href: dest.href,
      label: dest.label,
    };
  }
  return undefined;
};

/** A host finding holds the host id in its scope and button; both show the host's label, the link keeps the id. */
function withHostName(f: ReadinessFinding, p: LedgerProblem, name: (id: string) => string): ReadinessFinding {
  const id = (p.data as { hostId?: string } | undefined)?.hostId
    ?? (f.href.startsWith('/hosts/') ? decodeURIComponent(f.href.slice('/hosts/'.length)) : undefined);
  if (!id) return f;
  const label = name(id);
  return {
    ...f,
    scope: f.scope === id || f.scope.startsWith(`${id} · `) ? label + f.scope.slice(id.length) : f.scope,
    label: f.label === `Open ${id}` ? `Open ${label}` : f.label,
  };
}

export function SystemReadiness(p: { previewCount?: number; onOpen: typeof navigate }) {
  const hostName = useHostName();
  const ledger = useOp('problems_list', { state: 'open', includeSnoozed: false, minSeverity: 'normal', limit: 200 });
  // share: a hosts reread builds the same findings again; the rows on screen keep their objects and focus.
  const findings = createMemo((previous?: ReadinessFinding[]) => share(previous ?? [], needsAttention(ledger.data?.problems ?? []).flatMap(row => {
    const finding = readinessFinding(row);
    return finding ? [withHostName(finding, row, hostName)] : [];
  })));
  return <ReadinessFindings findings={findings()} previewCount={p.previewCount}
    onOpen={(href, opener) => p.onOpen(href, { retainSource: true, opener })} />;
}

export function SystemIdle(props: {
  hosts: readonly HostRow[]; fresh: (h: HostRow) => boolean; clockOffsetMs: number; canSnooze: boolean;
  loading: boolean; error: string | null; onRetry: () => void; onOpen: typeof navigate;
}) {
  const tele = useOp('telemetry_summary', { window: '1h' }, { every: 30000 });
  const problems = useOp('problems_list', { state: 'open', includeSnoozed: false, minSeverity: 'normal', limit: 200 });
  const attention = createMemo(() => {
    const quiet = new Set(props.hosts.filter(h => expectedHostOffline(h, props.fresh(h))).map(h => `problem:host:${h.id}:silent`));
    return needsAttention(problems.data?.problems ?? []).filter(p => !quiet.has(p.cause) && !readinessFinding(p));
  });
  let panel: HTMLElement | undefined;
  const limits = useAccountLimits();
  const accounts = useOp('account_list', {});
  const today = useOp('spend_summary', () => (prefsRead.value ? spendRequest(1) : null), { quiet: 30_000 });
  const month = useOp('spend_summary', () => (prefsRead.value ? spendRequest(30) : null), { quiet: 30_000 });
  // 12 UTC days, one bar each, today last (canvas board/screens/system.bl state 1); Cost per task has no daily read.
  const daily = useOp('spend_summary', () => (prefsRead.value ? spendRequest(12, 'day') : null), { quiet: 30_000 });
  const profiles = useCompatProfiles();
  const [purge, setPurge] = createSignal<Ops['system_purge']['reply'] | null>(null);
  const [purgeErr, setPurgeErr] = createSignal('');
  const runPurge = (preview: boolean) => { setPurgeErr(''); void op('system_purge', { preview, kinds: ['host'] }).then(setPurge, e => setPurgeErr(String(e.message ?? e))); };

  const checks = createMemo(() => readiness({
    hosts: props.hosts, fresh: props.fresh,
    subs: limits.data?.subscriptions ?? [], accounts: (accounts.data?.accounts ?? []) as Record<string, unknown>[],
    profiles: profiles(),
  }));
  const services = createMemo(() => (tele.data?.operations ?? []).filter(o => o.errors > 0).toSorted((a, b) => b.errors - a.errors));
  // Host facts come from hosts_list alone: show what has arrived; a read that failed has its banner above.
  const ready = createMemo(() => !props.loading && (!!limits.data || !!limits.error) && (!!accounts.data || !!accounts.error));
  const todaySpend = () => spendOf(today.data?.totals.cost);
  const monthSpend = () => spendOf(month.data?.totals.cost);
  const perTask = createMemo(() => {
    const b = month.data?.bought;
    const spend = spendOf(b?.taskCost);
    return b && b.completedTasks > 0 && spend
      ? { billedUsd: spend.billedUsd / b.completedTasks, subscriptionUsd: spend.subscriptionUsd / b.completedTasks } : null;
  });
  const unpriced = createMemo(() => month.data ? month.data.rows.reduce((s, r) => s + r.unpriced, 0) : null);
  const errorText = () => props.error ?? limits.error ?? accounts.error;

  return (
    <article class="detail" data-ui="detail" aria-label="System" tabindex={-1} ref={el => { panel = el; }}>
      <SystemReadiness onOpen={props.onOpen} />
      <Show when={problems.error}>{error => <ErrorBanner text={error()} onRetry={problems.reload} />}</Show>
      <Show when={problems.data} fallback={<Show when={!problems.error}><Skeleton rows={4} /></Show>}>
        <DetailSection title="Needs a look" count={attention().length}>
          <Show when={attention().length} fallback={<Show when={!problems.error}><p class="sys-healthy"><Icon name="circle-check" /> No active Problems at normal severity or higher.</p></Show>}>
            <div class="sys-problems">
              <For each={attention()}>{p => <AttentionRow problem={p} clockOffsetMs={props.clockOffsetMs}
                canSnooze={props.canSnooze} onOpen={props.onOpen} refresh={problems.refresh} focusAfter={() => panel} />}</For>
            </div>
          </Show>
        </DetailSection>
      </Show>
      <Show when={errorText()}>{e => <ErrorBanner text={e()} onRetry={() => { props.onRetry(); void limits.reload(); void accounts.reload(); }} />}</Show>
      <Show when={ready() && checks().length}>
        <DetailSection title="Other observations" count={checks().length}>
          <div class="sys-problems">
            <For each={checks()}>{p => (
              <ProblemRow severity={p.severity} title={p.title} count={p.count}
                facts={<>{p.facts}<Show when={p.at}>{at => <> <AgeChip t={at()} clockOffsetMs={props.clockOffsetMs} /></>}</Show></>}
                actions={[{ label: p.open.label, primary: true, onClick: () => props.onOpen(p.open.path) }]} />
            )}</For>
          </div>
        </DetailSection>
      </Show>
      <DetailSection title="Spend">
        <Show when={today.error ?? month.error}>{e => <ErrorBanner text={e()} onRetry={() => { void today.reload(); void month.reload(); }} />}</Show>
        <div class="sys-figures">
          <FigureTile label="Spend today" kind="money" value={todaySpend() ? spendMeasured(todaySpend()!, 'billedUsd') : { value: null, basis: 'unavailable', reason: 'No priced USD usage' }} suffix="billed"
            sub={today.data ? [todaySpend() ? notBilledText(todaySpend()!.subscriptionUsd, todaySpend()!.partial) : '',
              monthSpend() ? `30 days: ${billedText(monthSpend()!.billedUsd, monthSpend()!.partial)}, ${notBilledText(monthSpend()!.subscriptionUsd, monthSpend()!.partial)}` : ''].filter(Boolean).join(' · ') : undefined}
            trend={dailySeries(daily.data, 12, r => spendOf(r.cost as CostFigureLike[])?.billedUsd ?? 0)} trendLabel="Billed spend by day, last 12 days" onOpen={() => props.onOpen('/spend')} />
          <FigureTile label="Cost per task done" kind="money" suffix="billed" value={{ value: perTask()?.billedUsd ?? null, basis: perTask() ? 'estimated' : 'unavailable', reason: 'No priced task spend in 30 days', partial: partialTaskCost(month.data?.bought.taskCost ?? []) }}
            sub={month.data ? [perTask() ? notBilledText(perTask()!.subscriptionUsd, !!partialTaskCost(month.data.bought.taskCost)) : '',
              `${month.data.bought.completedTasks} tasks, 30 days${partialTaskCost(month.data.bought.taskCost) ? ' (partial)' : ''}`].filter(Boolean).join(' · ') : undefined}
            trend={[]} trendLabel="Cost per task by day" onOpen={() => props.onOpen('/spend')} />
          <Show when={(unpriced() ?? 0) > 0}>
            <FigureTile label="Usage without a known price" value={{ value: unpriced(), basis: 'measured' }} sub="spend is at least the amount shown"
              trend={dailySeries(daily.data, 12, r => r.unpriced)} trendLabel="Usage without a known price by day, last 12 days" onOpen={() => props.onOpen('/spend')} />
          </Show>
        </div>
      </DetailSection>
      <Show when={services().length > 0}>
        <DetailSection title={`Services with errors, last hour ${services().length}`}>
          <For each={services()}>{o => (
            <KvRow icon="circle-alert" label={o.name} meta={o.service}
              value={<span class="mono"><span class="t-danger">{o.errors}</span> errors of <Num m={{ value: o.count, basis: 'measured' }} kind="count" /> · p95 {duration(o.p95Ms / 1000).text}</span>} />
          )}</For>
          <Show when={(tele.data?.droppedSpans ?? 0) > 0}>
            <KvRow icon="circle-alert" label="Spans dropped" value={<Num m={{ value: tele.data!.droppedSpans, basis: 'measured' }} kind="count" />} />
          </Show>
        </DetailSection>
      </Show>
      <DetailSection title="Removed hosts">
        <Show when={purgeErr()}>{e => <ProblemRow title="Not purged" facts={e()} severity="failure" actions={[]} />}</Show>
        <Show when={purge()} fallback={<Button label="Find removed hosts to purge" icon="trash-2" kind="quiet" onClick={() => runPurge(true)} />}>{p => <>
          <KvRow icon="trash-2" label="Nothing references them" value={<Num m={{ value: p().removed[0]?.count ?? 0, basis: 'measured' }} kind="count" />} />
          <KvRow icon="save" label="Kept by history" value={<Num m={{ value: p().kept?.[0]?.count ?? 0, basis: 'measured' }} kind="count" />} />
          <Show when={(p().removed[0]?.count ?? 0) > 0 && !p().purged}><Button label="Purge" icon="trash-2" kind="danger" onClick={() => runPurge(false)} /></Show>
        </>}</Show>
      </DetailSection>
    </article>
  );
}
