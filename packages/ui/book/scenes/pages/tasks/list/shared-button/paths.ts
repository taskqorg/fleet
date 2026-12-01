export const buttonStates = [
  ['states', 'Rest'], ['hover', 'Hover'], ['focus', 'Focus'], ['pressed', 'Pressed'],
  ['disabled', 'Disabled'], ['busy', 'Busy'], ['question', 'Question'], ['composer', 'Composer'],
] as const;
export type ButtonState = typeof buttonStates[number][0];
export const buttonPath = (state: ButtonState) => '/laboratory/button-' + state;
const buttonPaths = new Set<string>(buttonStates.map(([state]) => buttonPath(state)));
export const ownsSharedButton = (path: string) => buttonPaths.has(path);
export const buttonBookFocus = 'book-shared-button-states';
