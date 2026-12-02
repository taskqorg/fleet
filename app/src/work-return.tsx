import { Button, ShellActions, workspaces } from '../../packages/ui/src/index.ts';
import { closeWork, workParent } from './router.ts';
import { internalUrl } from './routes.ts';

export function WorkReturn(props: { parent: string; close?: boolean }) {
  const label = () => {
    const screen = internalUrl(workParent(props.parent)).split(/[/?]/)[1];
    return workspaces.find(w => w.id === screen)?.label ?? 'source';
  };
  return <ShellActions>
    <Button label={'Back to ' + label()} icon="arrow-left" iconOnly kind="quiet" onClick={() => closeWork(props.parent)} />
    {props.close !== false && <Button label={'Close and return to ' + label()} icon="x" iconOnly kind="quiet" onClick={() => closeWork(props.parent)} />}
  </ShellActions>;
}

/** A scope-hidden record and an unknown record use the same opaque response. */
export function workFault(kind: string, status: number | null) {
  if (status === 403) return { text: kind + ' access denied.', retry: false };
  if (status === 404 || status === 400) return { text: kind + ' not found.', retry: false };
  return { text: kind + ' unavailable.', retry: true };
}
