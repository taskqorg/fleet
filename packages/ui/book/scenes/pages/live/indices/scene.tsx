import { LiveIndices } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { observed } from './fixture.ts';

export default function LiveIndicesScene(props: SceneProps) {
  const wall = () => props.path.endsWith('-wall');
  return <div class="live" data-wall={wall() ? '' : undefined}>
    <LiveIndices data={observed} timezone="Asia/Bangkok" wall={wall()}
      composition={{intake: null, figures: null, diagnostics: null}}
      initial={{hour: Date.parse(observed.flow.at(-5)!.from)}} />
  </div>;
}
