// Preserve the preceding entry visit for scoped Tasks and Results filters in this tab.
import { onClear } from './offline.ts';
import { cell } from './signal.ts';

export const previousVisit = cell<number | undefined>(undefined);
onClear.add(() => { previousVisit.value = undefined; });
