import { For, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Ago, Button, DetailSection } from '../controls/primitives.tsx';

export function ConfigurationFacts(props: { rows: { label: string; value: JSX.Element }[] }) {
  return (
    <dl class="configuration-facts">
      <For each={props.rows} keyed={row => row.label}>
        {row => <div><dt>{row().label}</dt><dd>{row().value}</dd></div>}
      </For>
    </dl>
  );
}

export function ConfigurationSource(props: {
  rows: { label: string; value: JSX.Element }[];
  onClose: () => void;
  children?: JSX.Element;
}) {
  return (
    <DetailSection title="Configuration source" action={<Button label="Close source" icon="x" iconOnly onClick={props.onClose} />}>
      <ConfigurationFacts rows={props.rows} />
      {props.children}
    </DetailSection>
  );
}

export function PolicyObservation(props: { children: JSX.Element; onRefresh?: () => void }) {
  return (
    <DetailSection title="Policy observation">
      {props.children}
      <Show when={props.onRefresh}>{refresh => <Button label="Check policy" icon="rotate-cw" onClick={() => refresh()()} />}</Show>
    </DetailSection>
  );
}

export function RunHistoryRow(props: {
  state: JSX.Element; title: string; summary: JSX.Element; href: string; returnKey: string; at: number;
  onOpen?: (opener: HTMLAnchorElement) => void;
}) {
  return (
    <li class="bot-run-row">
      <div class="bot-run-state">{props.state}</div>
      <div class="bot-run-body">
        <a class="bot-run-link" href={props.href} data-return-key={props.returnKey} onClick={event => {
          if (!props.onOpen || event.button || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
          event.preventDefault();
          props.onOpen(event.currentTarget);
        }}>{props.title}</a>
        <span class="muted">{props.summary}</span>
      </div>
      <span class="bot-run-time"><Ago t={props.at} /></span>
    </li>
  );
}
