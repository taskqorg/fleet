// The book build supplies discovered entries. Standalone previews supply one scene.
import { render } from '@solidjs/web';
import { CardsProvider } from './entity-cards.tsx';
import { SceneShell, type SceneEntry } from './scene-shell.tsx';

export function mountScenes(entries: SceneEntry[], initial: string) {
  if (entries.length === 1 && initial === '/tasks/connected') {
    const Connected = entries[0]!.view;
    render(() => <CardsProvider><Connected path={initial} /></CardsProvider>, document.getElementById('app')!);
    return;
  }
  render(() => <SceneShell entries={entries} initial={initial} />, document.getElementById('app')!);
}
