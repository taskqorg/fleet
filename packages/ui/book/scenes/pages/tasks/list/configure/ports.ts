import type { Field, Port } from './editor.tsx';
import { automation, botSettings, memory, setupEditable } from './model.ts';

type Store = { revision: number; fields: Field[]; conflicted: boolean };
const stores = new Map<string, Store>();

function fixturePort(key: string, mode: string, revision: number, fields: Field[], competitor: Record<string, string>): Port & { snapshot: () => { revision: number; fields: Field[] } } {
  const address = key + ':' + mode;
  const store = stores.get(address) ?? {
    revision,
    fields: fields.map(field => ({ ...field, value: mode === 'empty' ? '' : field.value })),
    conflicted: false,
  };
  stores.set(address, store);
  const snapshot = () => ({ revision: store.revision, fields: store.fields.map(field => ({ ...field })) });
  return {
    snapshot,
    async read() { return snapshot(); },
    async save(base, draft) {
      if (['readonly', 'empty', 'denied', 'unavailable'].includes(mode)) throw Error('Fixture mutation unavailable.');
      if (mode === 'rejected') throw Object.assign(Error('Fixture save rejected. Your draft is still here.'), { status: 403 });
      if (mode === 'conflict' && !store.conflicted) {
        store.conflicted = true;
        store.revision++;
        store.fields = store.fields.map(field => ({ ...field, value: competitor[field.label] ?? field.value }));
      }
      if (base !== store.revision) throw Object.assign(Error('Version conflict'), { status: 409 });
      store.fields = draft.map(field => ({ ...field }));
      store.revision++;
      if (mode === 'uncertain') throw Object.assign(Error('Reply lost after fixture apply'), { status: 504 });
      return { revision: store.revision };
    },
  };
}

export const projectPort = (mode: string) => fixturePort('harbor-setup', mode, 11, setupEditable,
  { Description: 'Description changed in a second fixture session.' });
export const botPort = (kind: 'settings' | 'memory', mode: string, scope = 'TST') => kind === 'settings'
  ? fixturePort(scope + '-bot-settings', mode, scope === 'FLT' ? 12 : scope === 'ARC' ? 13 : 7, scope === 'TST' ? botSettings : [
    { label: 'Name', value: scope === 'FLT' ? 'HAL0' : 'ARC PM', source: 'Bot settings' },
    { label: 'Purpose', value: 'Review project work', source: 'Synthetic fixture' },
    { label: 'Fleet profile', value: 'Shared project profile', source: 'Inherited fixture value' },
    { label: 'Instructions', value: 'Summarize the current project evidence.', source: 'Synthetic fixture', multiline: true },
    { label: 'SOUL', value: 'Keep actions inside the project scope.', source: 'Synthetic fixture', multiline: true },
  ], { Instructions: 'Another fixture session changed the instructions.' })
  : fixturePort(scope + '-bot-memory', mode, scope === 'FLT' ? 2 : scope === 'ARC' ? 8 : 3, memory.map(f => ({ ...f, value: '', source: 'Project-scoped fixture' })),
      { Memory: 'Another fixture session changed the memory.' });
export const triggerPort = (mode: string, scope = 'TST') => fixturePort(scope + '-daily-trigger', mode, 4, automation, { 'Daily time': '10:30' });
