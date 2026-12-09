import { ContextPanel } from '../../../../../src/index.ts';
import { contextFixture } from './fixture.ts';

export default function Scene() {
  return <ContextPanel timers={contextFixture.timers} automations={contextFixture.automations} />;
}
