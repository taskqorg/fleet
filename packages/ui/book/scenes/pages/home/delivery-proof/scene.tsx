import { For } from 'solid-js';
import { SessionCard, taskOutcomeDisplay } from '../../../../../src/index.ts';
import { cards } from './fixture.ts';

export default function Scene() {
  return (
    <article class="detail home" aria-label="Home task outcomes">
      <div class="home-cards">
        <For each={cards}>{card => {
          const display = taskOutcomeDisplay(card.outcome)!;
          return <SessionCard name={card.name} project="preview" avatar={{ letter: 'P' }} state={card.session}
            stateLabel={display.label} stateIndicator={display.indicator} meta={display.details} now={card.outcome.reason ?? 'No message yet'} />;
        }}</For>
      </div>
    </article>
  );
}
