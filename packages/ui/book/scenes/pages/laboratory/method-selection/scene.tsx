import { createSignal } from 'solid-js';
import { MethodCompare } from '../../../../../src/index.ts';
import { cases } from './fixture.ts';

export default function Scene(props: { path: string }) {
  const [chosen, choose] = createSignal<string | null>(null);
  const shown = () => cases[props.path] ?? cases['/lab/method']!;
  return <MethodCompare project="Fleet" purpose="Design" recommended={chosen() ?? 'fdesign'} source={chosen() ? 'Project choice' : 'Project recommendation'}
    methods={shown().methods} context={shown().context} partial={shown().partial} canChange onApply={async id => { choose(id); }} />;
}
