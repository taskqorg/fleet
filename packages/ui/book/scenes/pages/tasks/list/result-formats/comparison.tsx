import { createSignal, For, onSettled, Show } from 'solid-js';
import { Button, Choice, EntityCode, PanelSheet, QuestionImageViewer } from '../../../../../../src/index.ts';
import { resultImages, type ComparisonMode } from './compare-fixtures.ts';

const readable = resultImages.map(image => ({ id: image.key, label: image.label }));
const options = [...readable, { id: 'missing', label: 'Missing copy' }, { id: 'denied', label: 'Restricted' }];
type Side = 'a' | 'b';

export function ImageComparison(p: { initial: ComparisonMode; owner: string; launcher?: string; close: () => void }) {
  const [a, setA] = createSignal(p.initial === 'choose' ? '' : 'compact');
  const [b, setB] = createSignal(
    p.initial === 'different' ? 'roomier' : p.initial === 'same' ? 'copy' : p.initial === 'choose' ? '' : p.initial,
  );
  const [side, setSide] = createSignal<Side>('a');
  const [imageOnly, setImageOnly] = createSignal(false);
  const [view, setView] = createSignal(p.initial === 'different' || p.initial === 'same');
  let root!: HTMLElement;
  const left = () => resultImages.find(item => item.key === a());
  const right = () => resultImages.find(item => item.key === b());
  const pair = () => left() && right() && a() !== b() ? { first: left()!, second: right()! } : undefined;
  const availability = () => b() === 'denied' ? 'This fixture denies access to B. Choose a readable result.'
    : b() === 'missing' ? 'No readable copy of B. Choose another result.'
    : a() && b() && a() === b() ? 'Choose a different result record for B.'
    : !a() || !b() ? 'Choose two readable result records.' : '';
  const same = () => !!pair() && pair()!.first.content === pair()!.second.content;
  const focusPicker = () => requestAnimationFrame(() => root.querySelector<HTMLElement>('[aria-label="Result A"] button')?.focus({ preventScroll: true }));
  const focusStage = () => requestAnimationFrame(() => root.querySelector<HTMLElement>('.qiv-stage')?.focus({ preventScroll: true }));
  onSettled(() => { if (view()) focusStage(); else focusPicker(); });
  const reveal = () => { setSide('a'); setImageOnly(false); setView(true); focusStage(); };
  const change = () => { setView(false); focusPicker(); };
  const present = (expanded: boolean) => {
    setImageOnly(expanded);
    const action = expanded ? 'Show comparison details' : 'Image only';
    requestAnimationFrame(() => root.querySelector<HTMLElement>('[aria-label="' + action + '"]')?.focus({ preventScroll: true }));
  };
  const switcher = (compact = false) => <div class="cmp-switch">
    <Choice label="Visible result" options={[
      { id: 'a', label: compact ? 'A' : 'Result A' }, { id: 'b', label: compact ? 'B' : 'Result B' },
    ]} value={side()} onChange={id => setSide(id as Side)} />
  </div>;
  const cycleFocus = (event: KeyboardEvent & { currentTarget: HTMLDivElement }) => {
    if (event.key !== 'Tab') return;
    const items = [...event.currentTarget.querySelectorAll<HTMLElement>('button, a[href], [tabindex]')]
      .filter(item => item.tabIndex >= 0 && !item.matches(':disabled') && item.getClientRects().length > 0);
    const first = items[0], last = items.at(-1);
    const from = event.shiftKey ? first : last;
    const to = event.shiftKey ? last : first;
    if (event.target === from && to) {
      event.preventDefault();
      to.focus({ preventScroll: true });
    }
  };
  return <section class="result-cmp" data-result-comparison="" data-scenario-id="DB-RESULT-COMPARE-ANNOTATE" data-compare-initial={p.initial} ref={root} aria-label="Compare results">
    <Show when={view() && pair()} fallback={
      <div class="cmp-choose">
        <div class="cmp-title"><h3>Choose two results</h3><Button label="Close comparison" icon="x" iconOnly onClick={p.close} /></div>
        <p class="cmp-owner"><EntityCode code="FLT" kind="project" form="code" /> <EntityCode code={p.owner} kind="task" form="code" />
          <Show when={p.launcher}><span>Opened from {p.launcher}</span></Show></p>
        <p class="muted">Synthetic results from this task. Version order is unknown.</p>
        <div class="cmp-picks">
          <section aria-label="Choose result A"><h4>Result A</h4><Choice label="Result A" options={readable} value={a()} onChange={setA} />
            <Show when={left()}>{record => <p><EntityCode code={record().code} kind="result" /> {record().name}</p>}</Show></section>
          <section aria-label="Choose result B"><h4>Result B</h4><Choice label="Result B" options={options} value={b()} onChange={setB} />
            <Show when={right()}>{record => <p><EntityCode code={record().code} kind="result" /> {record().name}</p>}</Show></section>
        </div>
        <Show when={availability()}><p role="status" class="cmp-reason">{availability()}</p></Show>
        <Button label="View comparison" icon="panels-top-left" kind="primary" disabledReason={availability() || undefined} onClick={reveal} />
      </div>
    }>{images => <PanelSheet open={true} label="Compare result images" onClose={p.close}>
      <div class="cmp-room" data-comparison-stage="" data-active-image={side()} data-image-only={imageOnly()} onKeyDown={cycleFocus}>
        <header class="cmp-head">
          <div class="cmp-title"><div class="cmp-owner"><strong>Compare results</strong>
            <EntityCode code="FLT" kind="project" form="code" /><EntityCode code={p.owner} kind="task" form="code" />
            <Show when={p.launcher}><span>Opened from {p.launcher}</span></Show>
          </div><div class="cmp-actions">
            <Button label="Image only" name="Image only" icon="maximize-2" onClick={() => present(true)} />
            <Button label="Change pair" onClick={change} />
          </div></div>
          <div class="cmp-identities">
            <For each={[images().first, images().second]}>{(item, i) =>
              <div class="cmp-identity"><strong>{i() === 0 ? 'A' : 'B'} · {item.label}</strong>
                <span><EntityCode code={item.code} kind="result" form="code" /><span>{item.name}</span></span></div>}
            </For>
          </div>
          <div class="cmp-foot"><span class="muted">{same() ? 'Same contents · separate results' : 'Different contents'} · Version order unknown</span>
            {switcher()}
          </div>
        </header>
        <div class="cmp-viewport">
          <QuestionImageViewer src={images().first.src} title="Shared view" description={images().first.alt}
            comparison={{ src: images().second.src, description: images().second.alt, active: side(), imageOnlyControls: imageOnly() ? <>
              {switcher(true)}
              <Button label="Details" name="Show comparison details" icon="minimize-2" onClick={() => present(false)} />
            </> : undefined }} closeLabel="Close comparison" onClose={p.close} />
        </div>
      </div>
    </PanelSheet>}</Show>
  </section>;
}
