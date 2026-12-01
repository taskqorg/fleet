import { createSignal, For, onSettled, Show } from 'solid-js';
import { NOW } from '../../../../../clock.ts';
import { Button, Composer, DetailHead, DetailSection, QuestionCard } from '../../../../../../src/index.ts';
import { choices, draft, question, variants } from './fixture.ts';

import { bookCloseContext, bookOpenContext, bookPath } from '../routes.ts';
import { buttonPath, buttonStates, type ButtonState } from './paths.ts';

export function ButtonSceneLink(p: { state: ButtonState; label: string; focus: string; current?: boolean }) {
  return <a class="btn quiet" href={'#' + buttonPath(p.state)} data-book-focus={p.focus}
    aria-current={p.current ? 'page' : undefined}
    style={{ 'text-decoration': p.current ? 'underline' : undefined }}
    onClick={e => {
      if (e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      bookOpenContext(buttonPath(p.state), p.focus, ['.shell-main']);
    }}>{p.label}</a>;
}
const notes: Record<string, string> = {
  states: 'Try the text and icon-only buttons. Actions stay in this preview.',
  hover: 'Move the pointer onto each button to show its hover treatment.',
  focus: 'Press Tab until a button has focus. Enter and Space activate it.',
  pressed: 'Hold a button to see the press. Activate it to switch its selected state.',
  disabled: 'Tab to a disabled button to inspect its reason. It ignores activation.',
  busy: 'These buttons stay busy so the loading treatment can be inspected.',
};
const waitForFixture = () => new Promise<void>(resolve => setTimeout(resolve, 1800));

function Gallery(p: { state: string }) {
  const [status, setStatus] = createSignal('');
  return <>
    <p class="small-note muted">{notes[p.state]}</p>
    <For each={variants}>{v => {
      const [selected, setSelected] = createSignal(true);
      const [iconSelected, setIconSelected] = createSignal(true);
      const activate = (iconOnly: boolean) => {
        if (p.state === 'pressed') {
          const set = iconOnly ? setIconSelected : setSelected;
          const value = set(on => !on);
          setStatus(v.label + (value ? ' selected.' : ' cleared.'));
        } else {
          setStatus('Simulated activation: ' + v.label + '.');
        }
      };
      const unavailable = () => p.state === 'disabled' ? 'Unavailable in this example' : undefined;
      return (
        <DetailSection title={v.name}>
          <div class="answers" data-sample={v.kind}>
            <Button label={v.label} icon={v.icon} kind={v.kind} pressed={p.state === 'pressed' ? selected() : undefined}
              busy={p.state === 'busy'} disabledReason={unavailable()} onClick={() => activate(false)} />
            <Button label={v.label + ' (icon only)'} icon={v.icon} iconOnly kind={v.kind}
              pressed={p.state === 'pressed' ? iconSelected() : undefined} busy={p.state === 'busy'}
              disabledReason={unavailable()} onClick={() => activate(true)} />
          </div>
        </DetailSection>
      );
    }}</For>
    <p class="small-note" data-scene-status role="status">{status()}</p>
  </>;
}

function QuestionExample() {
  const [answering, setAnswering] = createSignal('');
  const [answer, setAnswer] = createSignal('');
  const reply = async (value: string) => {
    if (answering()) return;
    setAnswering(value);
    await waitForFixture();
    setAnswer(value);
    setAnswering('');
  };
  return (
    <DetailSection title="Choose how to recover an interrupted preview">
      <QuestionCard code="Q-FLT-8197" question={question} choices={choices} answering={answering()}
        answered={answer() ? { answer: answer(), at: NOW } : undefined} onAnswer={reply}
        context={<p class="small-note">Resuming keeps the last confirmed reading position and offers a retry for a current frame. Restarting opens the preview at the beginning.</p>} />
      <p class="small-note muted" data-scene-status role="status">{answering() ? 'Simulated answer pending.' : 'Answers are simulated.'}</p>
      <Show when={answer()}><Button label="Reset question" kind="quiet" onClick={() => setAnswer('')} /></Show>
    </DetailSection>
  );
}

function ComposerExample() {
  const [status, setStatus] = createSignal('Messages are simulated.');
  let saved = draft;
  const persistence = {
    key: 'button-scene',
    read: () => saved,
    write: (text: string) => { saved = text; },
    clearIfUnchanged: (text: string) => { if (saved === text) saved = ''; },
  };
  return (
    <DetailSection title="Preview recovery">
      <Composer placeholder="Message" draftPersistence={persistence}
        chips={[{ icon: 'shield', label: 'Workspace' }]}
        onSend={async () => {
          setStatus('Simulated send pending.');
          await waitForFixture();
          setStatus('Simulated message sent.');
        }} />
      <p class="small-note muted" data-scene-status role="status">{status()}</p>
    </DetailSection>
  );
}

export default function Scene(p: { path: string }) {
  const state = () => p.path.split('button-').at(-1) || 'states';
  const initialTheme = document.documentElement.dataset.theme;
  const [theme, setTheme] = createSignal(initialTheme);
  const systemTheme = matchMedia('(prefers-color-scheme: dark)');
  const [dark, setDark] = createSignal(systemTheme.matches);
  onSettled(() => {
    const sync = (event: MediaQueryListEvent) => setDark(event.matches);
    systemTheme.addEventListener('change', sync);
    return () => {
      systemTheme.removeEventListener('change', sync);
      if (initialTheme !== undefined) document.documentElement.dataset.theme = initialTheme;
      else delete document.documentElement.dataset.theme;
    };
  });
  const themeName = () => theme() ?? (dark() ? 'dark' : 'light');
  const switchTheme = () => {
    const next = themeName() === 'dark' ? 'light' : 'dark';
    document.documentElement.dataset.theme = next;
    setTheme(next);
  };
  return (
    <article class="detail" aria-label="Shared button states" tabindex={-1} data-book-arrival data-button-scene data-state={state()}>
      <div style={{ display: 'grid', gap: 'var(--space-3)', 'max-inline-size': '64ch' }}>
        <DetailHead title="Shared button states" closeLabel="Close button example"
          onClose={() => bookCloseContext(bookPath)} />
        <nav class="answers" aria-label="Preview states">
          <For each={buttonStates}>{([id, label]) =>
            <ButtonSceneLink state={id} label={label} focus={'shared-button-state-' + id} current={state() === id} />
          }</For>
        </nav>
        <div><Button kind="quiet" label={themeName() === 'dark' ? 'Use light theme' : 'Use dark theme'} onClick={switchTheme} /></div>
        <Show when={state()} keyed>{page =>
          page === 'question' ? <QuestionExample /> : page === 'composer' ? <ComposerExample /> : <Gallery state={page} />
        }</Show>
      </div>
    </article>
  );
}
