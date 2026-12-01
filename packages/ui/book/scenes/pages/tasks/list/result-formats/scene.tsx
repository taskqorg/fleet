import { createSignal, For, onSettled, Show } from 'solid-js';
import {
  ArtifactView, Button, DecisionBlock, DetailSection, Empty, EntityCode, ErrorBanner, KvRow, MessageFiles,
  QuestionImageViewer, ResultViewer, Skeleton, TextRow, formatLabel,
} from '../../../../../../src/index.ts';
import type { SceneProps } from '../../../../../scene-shell.tsx';
import { NOW } from '../../../../../clock.ts';
import { comparisonHref } from './compare-fixtures.ts';
import { bookCloseContext, bookGo, bookHasContext, bookOpenContext, isLiveEntry } from '../routes.ts';
import { contexts, families, imageDescription, project, readSample, resultOwner, samples, sourceSamples, states, type EntrySurface, type Format } from './fixture.ts';

const prefix = '/results/formats';
const pathOf = (name?: string) => prefix + (name ? '-' + name : '');
const href = (name?: string) => '#' + pathOf(name);
const errorSrc = samples.log.src + '#retry';
const failureIds: Record<string, string> = {
  'malformed-json': 'DB-RESULT-MALFORMED',
  'split-ndjson': 'DB-RESULT-MALFORMED',
  'image-error': 'DB-RESULT-MEDIA-ERROR',
};
let failedOnce = false;

// Fixture transport for the real ArtifactView's Range reads. No coordinator calls, files or network.
const readFixture = (url: string, init?: RequestInit): Promise<Response> => {
  const sample = Object.values(samples).find(item => item.src && item.src === (url === errorSrc ? samples.log.src : url));
  if (!sample) return Promise.resolve(new Response(null, { status: 404 }));
  if (url === errorSrc && !failedOnce) {
    failedOnce = true;
    return Promise.resolve(new Response(null, { status: 503 }));
  }
  return readSample(sample, init);
};


const stateOf = (path: string) => path.slice(prefix.length + 1);
const surfaceOf = (key: string): EntrySurface | undefined => {
  const stem = key.replace(/-(?:image|result)$/, '');
  return Object.hasOwn(contexts, stem) ? stem as EntrySurface : undefined;
};

function StateIndex() {
  return <div class="scene-body" onClick={event => {
    const anchor = (event.target as HTMLElement).closest<HTMLAnchorElement>('a[data-book-focus]');
    if (!anchor || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) return;
    event.preventDefault();
    const target = anchor.hash.slice(1);
    if (surfaceOf(stateOf(target))) bookGo(target, anchor.dataset.bookFocus);
    else bookOpenContext(target, anchor.dataset.bookFocus!, ['.shell-main'], { formatIndex: true });
  }}>
    <div class="scene-top"><h2>Result formats and states</h2></div>
    <p class="muted">Synthetic fixtures from {project}. Actions are local simulations.</p>
    <div class="scene-index">
      <section class="panel" aria-label="Formats">
        <header class="panel-h"><h3>Formats</h3></header>
        <div class="scene-section">
          <For each={families}>{([key, mode]) =>
            <div class="scene-row">
              <span>{samples[key].label}</span>
              <a href={href(key)} data-book-focus={pathOf(key)} aria-label={samples[key].label + (mode ? ' preview' : '')}>
                {key === 'diff' ? 'Unified' : key === 'archive' || key === 'unsupported' || key === 'pdf' ? 'Download only' : 'Open'}
              </a>
              <Show when={mode}><a href={href(key + '-source')} data-book-focus={pathOf(key + '-source')} aria-label={samples[key].label + ' source'}>Source</a></Show>
            </div>
          }</For>
        </div>
      </section>
      <div class="scene-body">
        <section class="panel" aria-label="States">
          <header class="panel-h"><h3>States</h3></header>
          <div class="scene-section"><For each={Object.entries(states)}>{([key, label]) =>
            <div class="scene-row"><a href={href(key)} data-book-focus={pathOf(key)}>{label}</a></div>
          }</For></div>
        </section>
        <section class="panel" aria-label="Contextual entry">
          <header class="panel-h"><h3>Contextual entry</h3></header>
          <div class="scene-section"><For each={Object.entries(contexts)}>{([key, context]) =>
            <div class="scene-row"><a href={href(key)} data-book-focus={pathOf(key)}>{context.label}</a><a href={href(key + '-result')} data-book-focus={pathOf(key + '-result')} aria-label={context.label + ' retained result'}>Result</a><a href={href(key + '-image')} data-book-focus={pathOf(key + '-image')} aria-label={context.label + ' fullscreen image'}>Fullscreen</a></div>
          }</For></div>
          <div class="scene-section cmp-index">
            <a href={comparisonHref('choose')}>Compare task results</a>
            <a href={comparisonHref('different')}>Different contents</a>
            <a href={comparisonHref('same')}>Same contents</a>
            <a href={comparisonHref('missing')}>Missing copy</a>
            <a href={comparisonHref('denied')}>Restricted result</a>
          </div>
        </section>
      </div>
    </div>
  </div>;
}

function ContextDetail(p: { surface: EntrySurface; open: (e?: MouseEvent) => void; restore?: { top: number }; answer: string; onAnswer: (value: string) => void; closeOwner?: () => void }) {
  const c = contexts[p.surface];
  let root!: HTMLElement;
  const openImage = <a class="scene-image-link" data-preview-trigger href={href(p.surface + '-result')} onClick={p.open}>
    <img src={samples.png.src} alt="" /><span>Open result</span>
  </a>;
  onSettled(() => {
    if (p.restore) {
      const scroller = root.closest('main')!;
      scroller.scrollTop = p.restore.top;
      root.querySelector<HTMLElement>('[data-preview-trigger], .msg-files a')?.focus({ preventScroll: true });
    }
  });
  return <article class="scene-active" ref={root} aria-label={c.title} data-active-detail={c.detail}>
    <header class="scene-top">
      <EntityCode code={c.code} kind={c.kind} />
      <h2>{c.title}</h2>
      <Show when={p.closeOwner} fallback={<a href={href()}>Format and state index</a>}>
        <Button label="Close owner and return to result" icon="x" iconOnly onClick={p.closeOwner} />
      </Show>
    </header>
    <div class="scene-facts">
      <KvRow icon="bot" label="Owner" value={c.owner} />
      <KvRow icon="file-text" label="Source" value={c.source} />
    </div>
    <DetailSection title={c.detail}>
      <Show when={p.surface === 'message'} fallback={<p>{c.opening}</p>}>
        <TextRow quiet who="agent" markdown={c.opening} />
      </Show>
      <div class="scene-action">
        <Show when={p.surface === 'task'}>{openImage}</Show>
        <Show when={p.surface === 'message'}>
          <MessageFiles files={[samples.png]} src={() => samples.png.src} href={() => href('message-result')}
            onOpen={() => p.open()} />
        </Show>
        <Show when={p.surface === 'question'}>
          <DecisionBlock question={c.title} askedBy={c.owner} addressedTo="you" since={NOW - 1_800_000} now={NOW} typed={false}
            options={[{ label: 'Use reading', primary: true }, { label: 'Request another reading' }]}
            onAnswer={p.onAnswer} context={openImage} />
          <p class="scene-notice" role="status">{p.answer}</p>
        </Show>
      </div>
    </DetailSection>
    <DetailSection title={p.surface === 'task' ? 'Survey activity' : p.surface === 'message' ? 'Earlier in this conversation' : 'Question context'}>
      <div data-demo-feed>
        <For each={p.surface === 'task' ? [
          'Sampling window confirmed', 'West pier gauge checked', 'Central pier gauge checked',
          'East pier access deferred', 'Field notes recorded', 'Waterline series verified',
          'Station brief assembled', 'Result published by survey worker', 'Morning survey completed',
          'Follow-up assigned to field team', 'Next sampling window confirmed',
        ] : p.surface === 'message' ? [
          'Survey lead asked for overnight movement', 'West pier report arrived',
          'Survey worker asked about a missing reading', 'Field team confirmed east pier was closed',
          'Central pier reading posted', 'Survey lead checked station coverage',
          'Field team proposed another visit', 'Survey worker acknowledged the retest',
          'Morning summary shared with the team', 'Next update scheduled',
        ] : [
          'Harbour reviewer requested an acceptance decision', 'Decision assigned to the survey lead',
          'West pier reading attached to the survey notes', 'Central pier measurement verified',
          'East pier marked for follow-up', 'Station brief available for review',
          'Waterline image supplied as evidence', 'Answer options prepared',
          'Field team available for a repeat reading', 'Review window opened',
        ]}>{(label, i) =>
          <KvRow icon="clock" label={label} value={'08:' + String(i() * 3).padStart(2, '0')} />
        }</For>
      </div>
    </DetailSection>
  </article>;
}

function ResultCase(p: { name: string; surface?: EntrySurface; close?: () => void; fullscreen?: () => void }) {
  const mode = () => p.name.endsWith('-source') ? 'Source' : undefined;
  const base = () => p.name.replace(/-source$/, '');
  const hasModeRoute = () => ['malformed-json', 'split-ndjson'].includes(base()) || families.some(([key, modes]) => modes && key === base());
  const currentState = () => Object.hasOwn(states, base()) ? base() : undefined;
  const format = (): Format => p.surface ? 'png' : base() === 'error' || base() === 'placed' ? 'log'
    : Object.hasOwn(samples, base()) ? base() as Format : 'json';
  const sample = () => samples[format()];
  const sourceOnly = () => Object.hasOwn(sourceSamples, format());
  const c = () => p.surface ? contexts[p.surface] : undefined;
  const [feedback, setFeedback] = createSignal('');
  const [ranges, setRanges] = createSignal<string[]>([], { ownedWrite: true });
  const evidenceRoute = () => sourceOnly() || ['error', 'regression-json', 'malformed-json', 'split-ndjson', 'unsupported', 'image-error'].includes(base());
  const [decodeError, setDecodeError] = createSignal(false);
  const [nativeDecodeError, setNativeDecodeError] = createSignal(false);
  const read = async (url: string, init?: RequestInit) => {
    const response = await readFixture(url, init);
    if (evidenceRoute()) {
      const summary = response.headers.get('Content-Range') ?? new Headers(init?.headers).get('Range') ?? '';
      setRanges(old => [...old, (response.status + ' ' + summary).trim()]);
    }
    return response;
  };
  const [load, setLoad] = createSignal(p.name === 'loading', { ownedWrite: true });
  const hold = () => load() || ['absent', 'disabled', 'not-entitled', 'large'].includes(base());
  const downloadable = () => !sourceOnly() && !load() && !['absent', 'not-entitled', 'large'].includes(base());
  const target = () => p.name === 'error' ? errorSrc : sample().src;
  let root!: HTMLElement;
  onSettled(() => {
    if (base() === 'image-error') {
      // Read the synthetic bytes independently. The normal ArtifactView image owns the native decode attempt.
      void read(sample().src);
      const image = root.querySelector<HTMLImageElement>('[data-ui=artifact-view] img');
      if (image?.complete && !image.naturalWidth) setDecodeError(true);
    }
    const pane = root.closest('main');
    if (pane) pane.scrollTop = 0;
    const viewer = root.querySelector<HTMLElement>('[data-ui=result-viewer]');
    const image = viewer?.querySelector('.av-frame img');
    if (format() === 'png' || format() === 'jpeg') image?.setAttribute('alt', imageDescription);
    if (p.surface) root.querySelector<HTMLElement>('[data-full-trigger] button')?.focus({ preventScroll: true });
    else if (history.state?.formatModeFocus === performance.timeOrigin) root.querySelector<HTMLElement>('[data-ui=choice] [aria-pressed=true]')?.focus({ preventScroll: true });
  });
  const controls = (e: MouseEvent) => {
    const action = (e.target as HTMLElement).closest('[aria-label]')?.getAttribute('aria-label');
    if (action === 'Download' && format() !== 'pdf') {
      e.preventDefault();
      e.stopPropagation();
      if (base() === 'unsupported') {
        void read(sample().src).then(async response => {
          const body = await response.arrayBuffer();
          setFeedback(response.ok ? 'Fixture read succeeded · ' + body.byteLength + ' bytes. Download simulated.' : 'Fixture read failed.');
        });
      } else setFeedback(downloadable() ? 'Download simulated · ' + sample().name : 'Download unavailable in this fixture.');
    } else if (action === 'Copy source') {
      e.preventDefault();
      e.stopPropagation();
      setFeedback('Copy source simulated · ' + sample().name);
    } else if (action === 'Compare' || action === 'Share') {
      e.preventDefault();
      e.stopPropagation();
      setFeedback(action === 'Compare' ? 'Comparison is an open gap.' : 'Sharing is outside this scene.');
    }
  };
  return <article class="scene-body" ref={el => {
    root = el;
    if (p.name === 'image-error') el.addEventListener('error', e => {
      if (e.target instanceof HTMLImageElement && e.target.closest('[data-ui=artifact-view]')) {
        setDecodeError(true);
        setNativeDecodeError(e.isTrusted);
      }
    }, true);
  }} data-case={p.name} data-format={format()} data-scenario-id={failureIds[base()] ?? (sourceOnly() ? 'DB-RESULT-OTHER-TEXT' : format() === 'pdf' ? 'DB-RESULT-PDF-DOWNLOAD' : undefined)}
    data-state={currentState() ?? 'ready'} data-range-receipt={evidenceRoute() ? ranges().join(', ') : undefined}
    data-decode-error={base() === 'image-error' ? decodeError() : undefined}
    data-native-decode-error={base() === 'image-error' ? nativeDecodeError() : undefined}>
    <header class="scene-top">
      <Show when={c()} fallback={<><span data-close><Button label="Close to format and state index" icon="x" iconOnly onClick={() => bookCloseContext(prefix, pathOf(base()))} /></span><h2>{sample().label}</h2></>}>{context => <>
        <span data-close><Button label={'Close and return to ' + context().label.toLowerCase()} icon="x" iconOnly onClick={p.close} /></span>
        <h2>Retained result</h2>
      </>}</Show>
    </header>
    <Show when={c()}>{context =>
      <div class="scene-facts">
        <KvRow icon="list" label="Result owner" meta={<EntityCode code={resultOwner.code} kind="task" />} value={resultOwner.title} />
        <KvRow icon="link" label="Opened from" meta={<EntityCode code={context().code} kind={context().kind} />} value={context().source} />
        <KvRow icon="bot" label={p.surface === 'question' ? 'Asked by' : p.surface === 'message' ? 'Posted by' : 'Task owner'} value={context().owner} />
      </div>
    }</Show>
    <Show when={p.surface}><div data-full-trigger><Button label="Open fullscreen" icon="maximize-2" kind="primary" onClick={p.fullscreen} /></div></Show>
      <Show when={!p.surface && (format() === 'html' || format() === 'video') && !mode()}>
        <p class="muted scene-media-note">{format() === 'html' ? 'Synthetic page in an opaque sandbox.' : 'Silent synthetic clip. Playback uses native controls.'}
          <Show when={location.hostname === 'fleet-scene.invalid'}>{format() === 'html'
            ? ' Managed capture allows the frame shell. Open the standalone HTML to see the embedded document.'
            : ' Managed capture allows the control shell. Open the standalone HTML to load the embedded clip.'}</Show></p>
      </Show>
    <div ref={el => el.addEventListener('click', controls, true)}>
      <Show when={p.name !== 'not-entitled'} fallback={
        <Empty text="You do not have access to this result." action={<Button label="Download" icon="download" disabledReason="Result access is required" />} />
      }>
        <ResultViewer name={sample().name} type={formatLabel(sample().mediaType, sample().name)} size={sample().size}
          code={sample().code} id={sample().id} download={sample().name} href={downloadable() ? sample().src : undefined}
          downloadReason={sourceOnly() ? 'Source-only fixture' : load() ? 'Upload pending' : base() === 'absent' ? 'No readable copy is online' : undefined}
          source={sourceOnly() ? 'Synthetic source fixture' : 'from Morning survey run'}
          copies={[{ where: 'Harbour store', state: base() === 'absent' ? 'unavailable' : load() ? 'pending' : base() === 'placed' ? 'placed' : 'stored' }]}
          tabs={[]} tab="" onTab={() => {}}>
          <Show when={!hold()} fallback={
            <Show when={!load()} fallback={<><Skeleton rows={4} /><Button label="Finish loading (simulation)" onClick={() => setLoad(false)} /></>}>
              <Show when={base() === 'absent'}><Empty text="No holding store is online. Last copy on Harbour store, seen 2h ago."
                action={<Button label="Notify when online" icon="bell" onClick={() => setFeedback('Notification simulated.')} />} /></Show>
              <Show when={base() === 'disabled'}><Empty text="Inline preview is disabled for this fixture. The source is available to download." /></Show>
              <Show when={base() === 'large'}><Empty text="This synthetic document is represented by metadata only. The preview and file bytes are unavailable in this scene." /></Show>
            </Show>
          }>
            <Show when={base() === 'malformed-json' && !mode() && ranges().length}>
              <p role="status" class="muted">This JSON is malformed. Showing the stored text.</p>
            </Show>
            <Show when={base() === 'split-ndjson' && !mode() && ranges().length === 1}>
              <p role="status" class="muted">Showing complete records so far. Scroll the preview to continue reading.</p>
            </Show>
            <Show when={decodeError()}><ErrorBanner text="The PNG could not be decoded." /></Show>
            <ArtifactView a={sample()} src={target()} read={read} initialMode={mode() ? 'source' : 'preview'} onModeChange={hasModeRoute() ? m => {
              const focus = document.activeElement?.closest('[data-ui=choice]') ? performance.timeOrigin : undefined;
              const target = href(base() + (m === 'source' ? '-source' : ''));
              if (bookHasContext() && history.state?.formatIndex) {
                history.replaceState({ ...history.state, formatModeFocus: focus }, '', target);
              } else {
                history.replaceState({ ...history.state, formatModeFocus: focus }, '');
                history.pushState({ formatModeFocus: focus }, '', target);
              }
              window.dispatchEvent(new HashChangeEvent('hashchange'));
            } : undefined} />
          </Show>
        </ResultViewer>
      </Show>
      <p class="muted scene-notice" role="status">{feedback()}</p>
    </div>
  </article>;
}

function FullscreenImage(p: { surface: EntrySurface; close: () => void }) {
  const context = contexts[p.surface];
  let root!: HTMLElement;
  onSettled(() => {
    const stage = root.querySelector<HTMLElement>('.qiv-stage');
    stage?.querySelector('img')?.setAttribute('alt', imageDescription);
    stage?.focus({ preventScroll: true });
  });
  return <section class="scene-full-layout" aria-label="Fullscreen result image" data-case={p.surface + '-image'} ref={root}>
    <QuestionImageViewer src={samples.png.src} title={samples.png.name}
      closeLabel={'Return to ' + context.label.toLowerCase()} onClose={p.close} />
  </section>;
}

export default function Scene(p: SceneProps) {
  const key = () => stateOf(p.path);
  const surface = () => surfaceOf(key());
  const full = () => !!surface() && key().endsWith('-image');
  const [answer, setAnswer] = createSignal('');
  const origin = () => history.state?.formatOrigin as { surface: EntrySurface; top: number; visit: number } | undefined;
  const restore = () => history.state?.formatRestore as { surface: EntrySurface; top: number; visit: number } | undefined;
  const currentVisit = performance.timeOrigin;
  const open = (e?: MouseEvent) => {
    if (e && (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey || e.button !== 0)) return;
    e?.preventDefault();
    const s = surface();
    if (!s) return;
    const saved = { surface: s, top: document.querySelector('main')?.scrollTop ?? 0, visit: currentVisit };
    history.replaceState({ ...history.state, formatRestore: saved }, '');
    history.pushState({ formatOrigin: saved }, '', href(s + '-result'));
    window.dispatchEvent(new HashChangeEvent('hashchange'));
  };
  const openFullscreen = () => {
    const s = surface();
    if (!s) return;
    history.replaceState(history.state, '', href(s + '-image'));
    window.dispatchEvent(new Event('hashchange'));
  };
  const close = () => {
    const s = surface();
    if (!s) return;
    if (origin()?.surface === s && origin()?.visit === currentVisit) history.back();
    else {
      history.replaceState(null, '', href(s));
      window.dispatchEvent(new Event('hashchange'));
    }
  };
  onSettled(() => {
    const keydown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && surface() && /-(?:result|image)$/.test(key())) {
        e.preventDefault();
        close();
      }
    };
    document.addEventListener('keydown', keydown);
    return () => document.removeEventListener('keydown', keydown);
  });
  return <div data-result-scene="" data-full={full() ? '' : undefined}>
    <Show when={key() || null} keyed fallback={<StateIndex />}>{current => {
      const s = surfaceOf(current);
      if (s && current === s) {
        const saved = restore();
        const restoring = saved?.surface === s && saved.visit === currentVisit ? saved : undefined;
        return <ContextDetail surface={s} open={open} restore={restoring} answer={answer()}
          closeOwner={isLiveEntry() && history.state?.specimenOwner ? () => bookCloseContext(prefix) : undefined}
          onAnswer={value => setAnswer(value + ' · simulated.')} />;
      }
      if (s && current.endsWith('-image')) return <FullscreenImage surface={s} close={close} />;
      if (current === 'error') failedOnce = false;
      return <ResultCase name={current} surface={s} close={close} fullscreen={openFullscreen} />;
    }}</Show>
  </div>;
}
