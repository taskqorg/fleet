export const changesPath = '/library/changes';
export const changesFocus = 'library-changes-launcher';
export const ownsChanges = (path: string) => path.split('?')[0] === changesPath;
export const changesModes = [
  ['observed', 'Changes · sample observation'],
  ['architect', 'Changes · architect rehearsal'],
  ['readonly', 'Changes · read-only rehearsal'],
  ['denied', 'Changes · architect access required'],
  ['empty', 'Changes · empty'],
  ['loading', 'Changes · loading'],
  ['error', 'Changes · read error'],
] as const;
export type ChangesMode = typeof changesModes[number][0];
export const changesEntries = changesModes.map(([mode, label]) => ({
  path: mode === 'observed' ? changesPath : changesPath + '?case=' + mode, label,
}));
