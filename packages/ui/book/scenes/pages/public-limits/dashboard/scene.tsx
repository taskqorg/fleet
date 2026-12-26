import { PublicLimits } from '../../../../../src/index.ts';
import { snapshot } from './fixture.ts';

export default function Scene(p: { path: string }) {
  const state = () => p.path.split('/')[2];
  return <PublicLimits
    snapshot={state() === 'cold' || state() === 'loading' ? undefined : state() === 'empty' ? { ...snapshot, accounts: [] } : snapshot}
    stale={state() === 'stale'}
    failed={state() === 'cold'}
  />;
}
