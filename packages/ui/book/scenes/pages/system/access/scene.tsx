import { createSignal, Show } from 'solid-js';
import { AccessLedger, Button, DetailHead, DetailSection, TextField, type AccessSelection } from '../../../../../src/index.ts';
import { NOW } from '../../../../clock.ts';
import { accessFixture } from './fixture.ts';

export default function Scene() {
  const snapshot = accessFixture(NOW);
  const [selection, setSelection] = createSignal<AccessSelection>();
  const [login, setLogin] = createSignal<AccessSelection>();
  const [panel, setPanel] = createSignal('');
  const [notice, setNotice] = createSignal('');
  let opener: HTMLElement | undefined;
  let scroll: HTMLElement | null;
  let top = 0;
  const remember = (event?: MouseEvent) => {
    opener = event?.currentTarget as HTMLElement | undefined;
    scroll = opener?.parentElement ?? null;
    while (scroll && !/^(auto|scroll)$/.test(getComputedStyle(scroll).overflowY)) scroll = scroll.parentElement;
    top = scroll?.scrollTop ?? 0;
  };
  const close = () => {
    setLogin(undefined);
    setPanel('');
    requestAnimationFrame(() => {
      if (scroll) scroll.scrollTop = top;
      opener?.focus({ preventScroll: true });
    });
  };
  const openPanel = (label: string, event?: MouseEvent) => {
    remember(event);
    setPanel(label);
    requestAnimationFrame(() => document.querySelector<HTMLElement>('[data-return-key=preview-close]')?.focus());
  };
  return <article class="detail access-ledger-page" data-ui="detail" aria-label="Access">
    <DetailHead title="Access" state={<span class="muted">{snapshot.counts.works} work · {snapshot.counts.notAdded} not added</span>}
      actions={<>
        <Button label="Add access" icon="plus" onClick={e => openPanel('Add access', e)} />
        <Button label="Check all" icon="rotate-cw" iconOnly onClick={() => setNotice('Checks completed in the preview.')} />
      </>} />
    <Show when={panel() === 'Add access'}>
      <DetailSection title="Add access"><TextField label="Connection name" value="" onChange={() => {}} />
        <Button label="Close" returnKey="preview-close" kind="quiet" onClick={close} /></DetailSection>
    </Show>
    <Show when={notice()}><span role="status" class="muted">{notice()}</span></Show>
    <AccessLedger items={snapshot.items} selection={selection()} canSignIn={() => true}
      setSelection={value => { setSelection(value); setPanel(''); setLogin(undefined); }}
      activeLogin={login()}
      intervene={(item, event) => {
        setSelection({ id: item.id });
        openPanel(item.next?.label ?? 'Details', event);
      }}
      check={(item, host) => setNotice(`${host?.hostId ?? item.name} checked in the preview.`)}
      signIn={(item, host, event) => {
        remember(event);
        const target = { id: item.id, hostId: host.hostId };
        setSelection(target);
        setLogin(target);
        requestAnimationFrame(() => document.querySelector<HTMLElement>('[data-return-key=preview-close-login]')?.focus());
      }}
      action={(item, action, event) => openPanel(action === 'open' ? `${item.name} settings` : action === 'limit' ? 'Limit' : item.next?.label ?? 'Details', event)}
      loginPanel={(item, host) => <Show when={login()?.id === item.id && login()?.hostId === host.hostId}>
        <DetailSection title={`Sign in on ${host.hostId}`}>
          <div class="stack">
            <span class="muted">Provider sign-in · simulation</span>
            <TextField label="Authorization code" type="password" value="" onChange={() => {}} />
            <div class="access-actions"><Button label="Close" kind="quiet" returnKey="preview-close-login" onClick={close} /></div>
          </div>
        </DetailSection>
      </Show>}
      inlinePanel={item => <Show when={selection()?.id === item.id && panel() && panel() !== 'Add access'}>
        <DetailSection title={panel()}>
          <div class="access-actions"><Button label="Close" kind="quiet" returnKey="preview-close" onClick={close} /></div>
        </DetailSection>
      </Show>} />
  </article>;
}
