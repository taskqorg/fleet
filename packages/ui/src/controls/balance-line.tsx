import { For, Show } from 'solid-js';
import { Icon } from './primitives.tsx';

export type BalanceLineData = {
  now: string;
  running: { kind: string; account: string | null; count: number }[];
  out: string[];
  needsOwner: string[];
};

export function BalanceLine(props: {
  data?: BalanceLineData;
  loading?: boolean;
  /** Why there is no line (read failed or out of date); shown in place of "Balance unknown". */
  reason?: string;
  passive?: boolean;
  onOpen?: (event: MouseEvent) => void;
}) {
  const facts = () => <>
    <span class="balance-line-label"><Icon name="sliders-horizontal" />Balancing</span>
    <span class="balance-line-now">{props.data?.now ?? (props.loading ? 'Loading balance…' : props.reason ?? 'Balance unknown')}</span>
    <Show when={props.data}>
      {data => <>
        <span class="balance-line-group" role="group" aria-label="Runs now">
          <For each={data().running} fallback="No runs">
            {run => <span>{run.kind}{run.account ? ' ' + run.account : ''} <b class="num">{run.count}</b></span>}
          </For>
        </span>
        <Show when={data().out.length > 0}>
          <span class="balance-line-group" role="group" aria-label="Out"><For each={data().out}>{item => <span>{item}</span>}</For></span>
        </Show>
        <Show when={data().needsOwner.length > 0}>
          <span class="balance-line-warning">{data().needsOwner.join(' · ')}</span>
        </Show>
      </>}
    </Show>
  </>;
  return <Show when={!props.passive} fallback={<div class="balance-line" data-ui="balance-line">{facts()}</div>}>
    <a class="balance-line" data-ui="balance-line" data-return-key="balance-line"
      href="/system/balancing" onClick={props.onOpen}>{facts()}</a>
  </Show>;
}
