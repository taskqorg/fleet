import { createSignal, For } from 'solid-js';
import { Button, Disclosure, EntityCardLayer, openResultImage, QuestionCard } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { NOW } from '../../../../clock.ts';
import { image } from './image.ts';
import { fixture } from './fixture.ts';

export default function Scene(props: SceneProps) {
  const several = () => props.detail === 'design-offer-several';
  const options = () => several() ? fixture.options : fixture.options.slice(0, 1);
  const [answered, setAnswered] = createSignal<{ answer: string; at: number }>();
  const answer = (value: string) => setAnswered({ answer: value, at: NOW });
  const choose = (key: string) => several() ? `Принять ${key}` : 'Принять эскиз';
  return (
    <section lang="ru" aria-label="Выбор эскиза"
      style={{ "max-inline-size": "42rem", "margin-inline": "auto", padding: "var(--space-4)" }}>
      <QuestionCard code="Q-TST-17" question={fixture.decision}
        choices={[
          ...options().map(option => ({ value: option.key, label: choose(option.key), primary: !several() })),
          { value: 'Request changes', label: fixture.change },
        ]}
        context={<div class="qcard-decision">
          <p style={{ 'margin-block-end': 'var(--space-2)' }}>{several() ? fixture.severalDrafts : fixture.oneDraft}</p>
          <ol class="qcard-effects">
            <For each={options()}>{option =>
              <li>
                <strong>{option.key}: {option.label}</strong>
                <Disclosure summary={<span style={{ display: 'inline-flex', 'align-items': 'center', 'min-block-size': 'var(--size-hit-phone)' }}>Виды эскиза</span>}>
                  <For each={fixture.views}>{view =>
                    <Button kind="quiet" icon="paperclip" label={view}
                      name={`${option.key} — ${view}`} onClick={event => openResultImage(image, `${option.key} — ${view}`, event.currentTarget as HTMLElement)} />
                  }</For>
                </Disclosure>
              </li>
            }</For>
          </ol>
          <div class="qcard-effects">
            <For each={fixture.effects}>{effect => <p>{effect}</p>}</For>
          </div>
          <p>{fixture.waiting}</p>
        </div>}
        answerPrompt={fixture.note} reworkWithNoteLabel="Запросить изменения с комментарием" answered={answered()}
        onAnswer={value => answer(value === 'Request changes' ? fixture.change : choose(value))}
        onTypedAnswer={note => answer(`${fixture.change} · ${note}`)}
      />
      <EntityCardLayer />
    </section>
  );
}
