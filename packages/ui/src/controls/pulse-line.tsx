// Pulse line and blocker chip: how much is in flight and what is stuck, at the top of Home (controls/pulse-line.md, OR-50).
import { createMemo, For, Show } from 'solid-js';
import { type Life, states } from '../registry.ts';
import { Ago, OfflineMarker } from './primitives.tsx';
import { exact } from '../format.ts';
import { Disclosure } from './tables.tsx';

export type Blocker = { cause: string; n: number; href: string };

/**
 * The pulse line's problems: the quiet count of every open problem (`n`), each phase that has any with its count and
 * the opening time of its oldest problem (ms), the blockers among them (the ones that need a look) with who owns them,
 * then loud pills only for what no bot is fixing.
 */
export type PulseProblems = {
  n?: number; phases?: { word: string; n: number; oldest?: number }[]; blockers?: number; owner?: string; href: string;
  pills: { text: string; tone: 'attention' | 'danger'; href: string }[];
};

/** One cause of stuck work: a danger pill with the cause in words and ×N (OR-56, OR-58). */
export function BlockerChip(p: Blocker) {
  return (
    <a class="blocker t-danger" data-ui="blocker-chip" href={p.href} aria-label={`Blocker: ${p.cause}, ${p.n} ${p.n === 1 ? 'time' : 'times'}`} data-tip={`${p.cause} ×${p.n}`}>
      <i aria-hidden="true" /><span class="blocker-cause">{p.cause}</span><span class="num">×{p.n}</span>
    </a>
  );
}

const COUNTS: { key: 'working' | 'queued' | 'done'; life: Life; word: string; tip?: string }[] = [
  { key: 'working', life: 'working', word: 'working' },
  { key: 'queued', life: 'queued', word: 'queued' },
  { key: 'done', life: 'done', word: 'sessions done today', tip: 'Succeeded conversations since local midnight' },
];

/**
 * Counts (working, queued, sessions done today; a zero count is hidden, OR-29), then one blocker chip per cause, newest first,
 * the first `chips` of them and `+K` (OR-30), then `Live ›`. Each count and chip is a link.
 */
export function PulseLine(p: {
  working: number; queued: number; done: number; blockers?: Blocker[]; chips?: number; problems?: PulseProblems;
  countHref: (state: Life) => string; liveHref: string; moreHref?: string;
  foldPhases?: boolean;
  staleSince?: number; clock?: number;
}) {
  const shown = createMemo(() => (p.blockers ?? []).slice(0, p.chips ?? 2));
  const more = createMemo(() => (p.blockers ?? []).length - shown().length);
  const phases = (pr: () => PulseProblems) => (
    <span class="pulse-phases" role="group" aria-label="By phase, oldest opened">
      <span class="pulse-phases-h">By phase · oldest opened</span>
      <For each={pr().phases ?? []} keyed={x => x.word}>{x => {
        return (
          <a class="pulse-count pulse-touch" data-ui="problem-phase" href={pr().href} data-tip={x().oldest !== undefined ? `Oldest opened ${exact(x().oldest!)}` : undefined}>
            <b class="num">{x().n}</b><span>{x().word}{x().oldest !== undefined ? <> · <Ago t={x().oldest!} clockOffsetMs={(p.clock ?? Date.now()) - Date.now()} /></> : ''}</span>
          </a>
        );
      }}</For>
    </span>
  );
  return (
    <div class="pulse" data-ui="pulse-line" role="group" aria-label="Pulse">
      <For each={COUNTS}>
        {c => (
          <Show when={p[c.key] > 0}>
            <a class={['pulse-count', `t-${states.life[c.life].tone}`]} href={p.countHref(c.life)} aria-label={`${p[c.key]} ${c.word}`} data-tip={c.tip}>
              <i aria-hidden="true" /><b class="num">{p[c.key]}</b><span>{c.word}</span>
            </a>
          </Show>
        )}
      </For>
      <Show when={p.problems}>{pr => (
        <>
          <Show when={pr().n !== undefined}>
          <a class="pulse-count t-neutral pulse-touch" href={pr().href} aria-label={`${pr().n} open ${pr().n === 1 ? 'problem' : 'problems'}`} data-tip="Every open problem">
            <i aria-hidden="true" /><b class="num">{pr().n}</b><span>{pr().n === 1 ? 'problem' : 'problems'}</span>
          </a>
          </Show>
          <Show when={(pr().blockers ?? 0) > 0}>
            <a class="pulse-count t-neutral pulse-touch" data-ui="problem-blockers" href={pr().href} data-tip="Open problems that need a look: escalated, without an owner, or with a paused owner"
              aria-label={`${pr().blockers} ${pr().blockers === 1 ? 'blocker' : 'blockers'}${pr().owner ? `, ${pr().owner} on them` : ''}`}>
              <b class="num">{pr().blockers}</b><span>{pr().blockers === 1 ? 'blocker' : 'blockers'}{pr().owner ? ` · ${pr().owner} on them` : ''}</span>
            </a>
          </Show>
          <For each={pr().pills} keyed={x => x.tone}>{x => (
            <a class={['blocker pulse-touch', `t-${x().tone}`]} data-ui="problem-pill" href={x().href} data-tip={x().text}><i aria-hidden="true" /><span class="blocker-cause">{x().text}</span></a>
          )}</For>
        </>
      )}</Show>
      <For each={shown()} keyed={b => b.cause}>{b => <BlockerChip cause={b().cause} n={b().n} href={b().href} />}</For>
      <Show when={more() > 0}><a class="pulse-more" href={p.moreHref ?? p.liveHref} aria-label={`${more()} more blockers`}>+{more()}</a></Show>
      <Show when={p.staleSince !== undefined}><OfflineMarker state="offline" since={p.staleSince} now={p.clock ?? Date.now()} /></Show>
      <Show when={p.problems && ((p.problems.n ?? 0) > 0 || (p.problems.blockers ?? 0) > 0 || p.problems.pills.length > 0)} fallback={<a class="pulse-live" href={p.liveHref}>Live ›</a>}>
        <a class="pulse-live pulse-touch" href={p.problems!.href}>Problems ›</a>
      </Show>
      <Show when={p.problems && (p.problems.phases ?? []).length > 0 ? p.problems : undefined}>{pr => (
        <Show when={p.foldPhases} fallback={phases(pr)}>
          <Disclosure summary="Problem phases">{phases(pr)}</Disclosure>
        </Show>
      )}</Show>
    </div>
  );
}
