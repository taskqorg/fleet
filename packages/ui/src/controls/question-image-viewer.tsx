// Full-screen image content shared by question surfaces and the design book.
import { createSignal, onCleanup, Show } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { Button as SdkButton } from '@ui-sdk/solid';
import { Button, Icon } from './primitives.tsx';

export function LinkedImagePreview(p: { name: string; code: string; title: string; src: string; large?: boolean; onOpen: (event: MouseEvent) => void }) {
  return <SdkButton class={['pilot-image-preview', { 'is-large': p.large }]}
    aria-label={'Open image fullscreen · ' + p.title} aria-haspopup="dialog"
    data-return={'image-' + p.name} data-image-result={p.code} onClick={p.onOpen}>
    <img src={p.src} alt="" width={p.large ? 1600 : 240} height={p.large ? 1000 : 150} />
    <span class="pilot-image-preview-action"><Icon name="maximize-2" /></span>
  </SdkButton>;
}

export function QuestionImageViewer(p: { src: string; title: string; description?: string; closeLabel?: string; showControlsOnOpen?: boolean; onClose: () => void; comparison?: { src: string; description: string; active: 'a' | 'b'; imageOnlyControls?: JSX.Element } }) {
  const [failed, setFailed] = createSignal(false);
  const [controls, setControls] = createSignal(!!(p.showControlsOnOpen || p.comparison));
  const [scale, setScale] = createSignal(1);
  const [fitWidth, setFitWidth] = createSignal(300);
  const [sourceWidth, setSourceWidth] = createSignal(0);
  const [offset, setOffset] = createSignal({ x: 0, y: 0 });
  const imageOnly = () => !!p.comparison?.imageOnlyControls;
  let comparisonPan = { x: 0, y: 0 };
  let stage: HTMLDivElement | undefined;
  let picture: HTMLImageElement | undefined;
  let viewer: HTMLElement | undefined;
  let observer: ResizeObserver | undefined;
  const stageWidth = () => p.comparison && stage ? (matchMedia('(min-width: 761px)').matches ? stage.clientWidth / 2 : stage.clientWidth) : stage?.clientWidth ?? 0;
  let sizing: 'fill' | 'fit' | 'actual' | 'custom' = p.comparison ? 'fit' : 'fill';
  const points = new Map<number, { x: number; y: number }>();
  let drag: { x: number; y: number; ox: number; oy: number } | null = null;
  let pinch: { distance: number; scale: number } | null = null;
  onCleanup(() => observer?.disconnect());

  // Stop at each edge; a small image remains centered instead of being lost offscreen.
  const pan = (x: number, y: number, atScale = scale(), fit = fitWidth(), remember = true) => {
    if (!stage || !picture?.naturalWidth || !picture.naturalHeight) return;
    const width = fit * atScale;
    const height = width * picture.naturalHeight / picture.naturalWidth;
    const maxX = Math.max(0, (width - stageWidth()) / 2);
    const maxY = Math.max(0, (height - stage.clientHeight) / 2);
    const visible = { x: Math.max(-maxX, Math.min(maxX, x)), y: Math.max(-maxY, Math.min(maxY, y)) };
    if (p.comparison && remember) comparisonPan = visible;
    setOffset(visible);
  };
  const minimumScale = (fit = fitWidth(), width = sourceWidth()) => width ? Math.min(1, width / fit) : 1;
  const zoomFloor = () => scale() < 1 ? minimumScale() : 1;
  const zoom = (value: number, mode: typeof sizing = 'custom') => {
    if (!Number.isFinite(value)) return;
    // Actual size can be smaller than Fit. Zooming from Fit uses the fitted floor.
    const next = Math.max(mode === 'actual' ? minimumScale() : zoomFloor(), value);
    sizing = mode;
    setScale(next);
    pan(offset().x, offset().y, next);
  };
  // Each button or key step adds a quarter of the fitted image width.
  const stepZoom = (direction: 1 | -1) => zoom(scale() + direction * 0.25);
  const measure = () => {
    if (!stage || !picture?.naturalWidth || !picture.naturalHeight) return;
    const ratio = picture.naturalWidth / picture.naturalHeight;
    const fit = Math.min(stageWidth(), stage.clientHeight * ratio);
    if (!fit) return;
    // A comparison layout change keeps the current image scale and pan anchor.
    const previousWidth = fitWidth() * scale();
    const keepComparison = !!p.comparison && sourceWidth() > 0;
    setSourceWidth(picture.naturalWidth);
    setFitWidth(fit);
    const next = keepComparison ? previousWidth / fit
      : sizing === 'fill' ? Math.max(stageWidth(), stage.clientHeight * ratio) / fit
      : sizing === 'actual' ? picture.naturalWidth / fit
      : Math.max(minimumScale(fit, picture.naturalWidth), scale());
    setScale(next);
    const anchor = p.comparison ? comparisonPan : offset();
    pan(anchor.x, anchor.y, next, fit, false);
  };
  const distance = () => {
    const a = [...points.values()];
    return Math.hypot(a[0].x - a[1].x, a[0].y - a[1].y);
  };
  const down = (e: PointerEvent) => {
    if (e.pointerType === 'mouse' && e.button !== 0) return;
    stage?.setPointerCapture(e.pointerId);
    points.set(e.pointerId, { x: e.clientX, y: e.clientY });
    if (points.size === 1) {
      const o = offset();
      drag = { x: e.clientX, y: e.clientY, ox: o.x, oy: o.y };
    } else if (points.size === 2) {
      pinch = { distance: distance(), scale: scale() };
      drag = null;
    }
  };
  const move = (e: PointerEvent) => {
    if (!points.has(e.pointerId)) return;
    points.set(e.pointerId, { x: e.clientX, y: e.clientY });
    if (points.size >= 2 && pinch && pinch.distance) zoom(pinch.scale * distance() / pinch.distance);
    else if (drag) pan(drag.ox + e.clientX - drag.x, drag.oy + e.clientY - drag.y);
  };
  const up = (e: PointerEvent) => { points.delete(e.pointerId); pinch = null; drag = null; };
  const changeControls = (open: boolean) => {
    setControls(open);
    requestAnimationFrame(() => viewer?.querySelector<HTMLButtonElement>(open ? 'button[aria-label="Zoom in"]' : 'button[aria-label="Zoom controls"]')?.focus({ preventScroll: true }));
  };
  const key = (e: KeyboardEvent) => {
    if (e.key === 'Tab' && !p.comparison) {
      const items = [...viewer?.querySelectorAll<HTMLElement>('button:not([disabled]):not([tabindex="-1"]), a[href], .qiv-stage') ?? []];
      const first = items[0], last = items.at(-1);
      if (e.shiftKey && e.target === first && last) { e.preventDefault(); last.focus(); }
      if (!e.shiftKey && e.target === last && first) { e.preventDefault(); first.focus(); }
    } else if (e.key === '+' || e.key === '=') { e.preventDefault(); stepZoom(1); }
    else if (e.key === '-') { e.preventDefault(); stepZoom(-1); }
    else if (e.key === '0') { e.preventDefault(); zoom(1, 'fit'); }
    else if (['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown'].includes(e.key)) {
      e.preventDefault();
      pan(offset().x + (e.key === 'ArrowLeft' ? 40 : e.key === 'ArrowRight' ? -40 : 0), offset().y + (e.key === 'ArrowUp' ? 40 : e.key === 'ArrowDown' ? -40 : 0));
    }
  };
  const pictureStyle = () => ({ width: `${fitWidth() * scale()}px`, transform: `translate(${offset().x}px, ${offset().y}px)` });
  const primary = () => <img ref={el => { picture = el; }} onLoad={() => { setFailed(false); measure(); }} onError={() => setFailed(true)}
    draggable={false} src={p.src} alt={p.description ?? p.title} style={pictureStyle()} />;
  return <section class="qiv th-dark" ref={el => { viewer = el; }} onKeyDown={key}>
    <header class={['qiv-header', { compact: imageOnly() || !controls() }]}>
      <Button label={p.closeLabel ?? 'Close image'} icon="x" iconOnly onClick={p.onClose} />
      <Show when={!imageOnly()} fallback={p.comparison?.imageOnlyControls}>
        <Show when={controls()}>
          <div class="qiv-title"><strong>{p.title}</strong></div>
          <div class="qiv-tools">
            <Button label="Zoom out" icon="minus" iconOnly onClick={() => stepZoom(-1)} disabledReason={scale() <= zoomFloor() ? 'Minimum zoom' : undefined} />
            <span class="qiv-zoom" aria-live="polite">{sourceWidth() ? Math.round(fitWidth() * scale() * 100 / sourceWidth()) + '%' : ''}</span>
            <Button label="Zoom in" icon="plus" iconOnly onClick={() => stepZoom(1)} />
            <Button label="Fit" onClick={() => zoom(1, 'fit')} />
            <Button label="Actual size" onClick={() => zoom(sourceWidth() / fitWidth(), 'actual')} disabledReason={sourceWidth() ? '' : 'Image loading'} />
            <Button label="Hide controls" onClick={() => changeControls(false)} />
          </div>
        </Show>
        <Show when={!controls()}><Button label="Zoom controls" icon="maximize-2" iconOnly onClick={() => changeControls(true)} /></Show>
      </Show>
    </header>
    <div class="qiv-stage" data-qiv-compare={p.comparison?.active} tabindex="0" role="region" aria-label="Image. Drag to pan; plus and minus to zoom."
      ref={el => { stage = el; observer = new ResizeObserver(measure); observer.observe(el); }}
      onPointerDown={down} onPointerMove={move} onPointerUp={up} onPointerCancel={up}
      onWheel={e => { e.preventDefault(); zoom(scale() + (e.deltaY < 0 ? 0.15 : -0.15)); }}>
      <Show when={failed()}><div role="alert">Image could not be loaded. Return to the result to reopen the original.</div></Show>
      <Show when={p.comparison} fallback={primary()}>{peer => <>
        <div class="cmp-image-pane" data-image-side="a">{primary()}</div>
        <div class="cmp-image-pane" data-image-side="b"><img draggable={false} src={peer().src} alt={peer().description} style={pictureStyle()} /></div>
      </>}</Show>
    </div>
  </section>;
}
