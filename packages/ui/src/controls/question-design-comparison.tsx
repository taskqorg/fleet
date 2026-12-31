import type { DesignOptionComparison } from '../../../../contracts/generated/ops.ts';
import { createEffect, createSignal, For, onCleanup, Show, untrack, useContext } from 'solid-js';
import { Choice } from './forms.tsx';
import { EntityCards, EntityCode, openResultImage, scrollParents } from './overlays.tsx';
import { Button, DetailSection } from './primitives.tsx';
import { Disclosure } from './tables.tsx';

export function QuestionDesignComparison(p: { comparison: DesignOptionComparison }) {
  const [expanded, setExpanded] = createSignal(false);
  const [side, setSide] = createSignal('reference');
  const [scale, setScale] = createSignal(100);
  const [aspect, setAspect] = createSignal(8 / 5);
  const sides = ['reference', 'candidate'] as const;
  const panes = new Map<string, HTMLElement>();
  const aligned = new WeakMap<HTMLElement, { left: number; top: number }>();
  let area = { x: 0, y: 0 };
  let opener: HTMLDivElement | undefined;
  let back: HTMLDivElement | undefined;
  let questionScroll: [HTMLElement, number][] = [];
  let comparisonScroll: [HTMLElement, number][] | undefined;
  const source = useContext(EntityCards);

  function alignImages() {
    for (const pane of panes.values()) {
      if (!pane.clientWidth) continue;
      pane.scrollTo({ left: area.x * pane.clientWidth, top: area.y * pane.clientHeight });
      aligned.set(pane, { left: pane.scrollLeft, top: pane.scrollTop });
    }
  }

  function pan(pane: HTMLElement) {
    if (!pane.clientWidth || !pane.clientHeight) return;
    const { scrollLeft, scrollTop } = pane;
    const last = aligned.get(pane);
    if (last?.left === scrollLeft && last.top === scrollTop) return;
    area = { x: scrollLeft / pane.clientWidth, y: scrollTop / pane.clientHeight };
    alignImages();
  }

  function zoom(delta: number) {
    const next = scale() + delta;
    if (next < 100 || next > 200) return;
    const ratio = next / scale();
    const limit = next / 100 - 1;
    area = { x: Math.min(area.x * ratio, limit), y: Math.min(area.y * ratio, limit) };
    setScale(next);
    requestAnimationFrame(alignImages);
  }

  function changeView(anchor: HTMLElement, open: boolean) {
    const scroll = scrollParents(anchor, true).map((parent): [HTMLElement, number] => [parent, parent.scrollTop]);
    if (open) questionScroll = scroll;
    else comparisonScroll = scroll;
    setExpanded(open);
    requestAnimationFrame(() => {
      const destination = (open ? back : opener)?.querySelector('button');
      const saved = open ? comparisonScroll : questionScroll;
      destination?.focus({ preventScroll: !!saved });
      saved?.forEach(([parent, top]) => { parent.scrollTop = top; });
      if (open) alignImages();
    });
  }

  return <div class="qcard-comparison" data-design-review={expanded() ? 'open' : 'closed'}>
    <p><strong>{p.comparison.scene} · {p.comparison.version}</strong></p>
    <Show when={p.comparison.controlNote}><p>{p.comparison.controlNote}</p></Show>
    <p class="qcard-comparison-context">
      <span>{p.comparison.interval ?? 'Interval unavailable'}</span>
      <span>{p.comparison.eventCount == null ? 'Event count unavailable' : `${p.comparison.eventCount} events`}</span>
      <span>{p.comparison.errorCount == null ? 'Error count unavailable' : `${p.comparison.errorCount} errors`}</span>
    </p>
    <Show when={expanded()} fallback={<div ref={opener}>
      <Button label="Open comparison" expanded={false} onClick={event => changeView(event.currentTarget as HTMLElement, true)} />
    </div>}>
      <DetailSection title={p.comparison.context}>
        <div class="qcard-comparison-actions" ref={back}>
          <Button label="Back to question" expanded={true} onClick={event => changeView(event.currentTarget as HTMLElement, false)} />
          <Button label="Zoom out" icon="minus" iconOnly disabledReason={scale() === 100 ? 'Minimum image scale' : undefined} onClick={() => zoom(-25)} />
          <output aria-label="Image scale">{scale()}%</output>
          <Button label="Zoom in" icon="plus" iconOnly disabledReason={scale() === 200 ? 'Maximum image scale' : undefined} onClick={() => zoom(25)} />
        </div>
        <div class="qcard-comparison-choice">
          <Choice label="Comparison side" wrapLabels options={sides.map(id => ({ id, label: p.comparison[id].label }))}
            value={side()} onChange={id => { setSide(id); requestAnimationFrame(alignImages); }} />
        </div>
        <div class="qcard-comparison-pair">
          <For each={sides}>{id => {
            const frame = () => p.comparison[id];
            return <Show when={frame().artifactId} keyed>{artifactId => {
              const entry = source?.live ? untrack(() => source.live!({ kind: 'result', id: artifactId })) : undefined;
              const [failed, setFailed] = createSignal(false);
              const [viewerBlocked, setViewerBlocked] = createSignal(false);
              createEffect(() => entry, item => () => item?.release());
              const available = () => {
                const data = entry?.read();
                return data?.id === artifactId && data.kind === 'result' && data.state === 'stored' && !!data.mediaType?.startsWith('image/');
              };
              const url = () => available() && source?.src ? source.src(artifactId) : undefined;
              return <section class="qcard-comparison-side" data-current={String(side() === id)} aria-label={frame().label}>
                <h3>{frame().label}</h3>
                <div class="qcard-comparison-frame" role="region" aria-label={frame().label} tabindex={0}
                  style={{ 'aspect-ratio': aspect() }} ref={pane => {
                    panes.set(id, pane);
                    const resize = new ResizeObserver(alignImages);
                    resize.observe(pane);
                    onCleanup(() => {
                      resize.disconnect();
                      panes.delete(id);
                    });
                  }} onScroll={event => pan(event.currentTarget)}>
                  <Show when={url()} fallback={<p>{entry?.read() === undefined && entry ? 'Loading frame…' : 'Frame unavailable'}</p>}>{src =>
                    <Show when={!failed()} fallback={<p>Frame unavailable</p>}>
                      <img src={src()} alt={frame().label} decoding="async" style={{ 'inline-size': scale() + '%' }}
                        onError={() => setFailed(true)} onLoad={event => {
                          const { naturalWidth, naturalHeight } = event.currentTarget;
                          if (id === 'reference' && naturalHeight) setAspect(naturalWidth / naturalHeight);
                          requestAnimationFrame(alignImages);
                        }} />
                    </Show>
                  }</Show>
                </div>
                <Show when={url()}>{src =>
                  <Button label="Open original" name={`Open original · ${frame().label}`} kind="quiet"
                    onClick={event => setViewerBlocked(!openResultImage(src(), frame().label, event.currentTarget as HTMLElement, available))} />
                }</Show>
                <Show when={viewerBlocked()}><p>Open the original from <EntityCode kind="result" id={artifactId} />.</p></Show>
              </section>;
            }}</Show>;
          }}</For>
        </div>
      </DetailSection>
    </Show>
    <Disclosure summary="Frame sources">
      <p><EntityCode kind="result" id={p.comparison.reference.artifactId} /> <EntityCode kind="result" id={p.comparison.candidate.artifactId} /></p>
    </Disclosure>
    <Show when={p.comparison.behavior} fallback={<p>Matching behavior evidence is unavailable.</p>}>{behavior =>
      <p>{behavior().instruction} <EntityCode kind="result" id={behavior().artifactId} form="full" /></p>
    }</Show>
    <Show when={p.comparison.handoffArtifactId}>{id =>
      <p>Implementation package <EntityCode kind="result" id={id()} form="full" /></p>
    }</Show>
  </div>;
}
