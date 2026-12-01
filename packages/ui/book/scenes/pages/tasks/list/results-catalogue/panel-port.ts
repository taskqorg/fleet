import type { EntityKind, useReorder } from '../../../../../../src/index.ts';

export type ListRow = { id: string; code?: string | null };
export type ListItem<R> =
  | { kind: 'group'; key: string; label: string; count: number; icon?: 'pin' }
  | { kind: 'row'; r: R; pinned?: boolean };

type ViewPatch = { focus?: string; group?: string; sort?: string; state?: string[]; sel?: string[]; preset?: string };

// The reviewed panel renders this narrow port. The fixture owns the data and URL operations.
export type ListPage<R extends ListRow> = {
  entity: EntityKind;
  isLocal: boolean;
  opening: (row: R) => ViewPatch;
  focusOf: (row: R) => string;
  href: (patch: ViewPatch) => string;
  set: (patch: ViewPatch) => void;
  query: string;
  setQuery: (text: string) => void;
  pins: { ids: string[]; has: (id: string) => boolean; toggle: (id: string) => void };
  setPinRoot: (node: HTMLElement, title: (row: R) => string) => void;
  reorder: ReturnType<typeof useReorder>;
  views: { list: Array<{ name: string; system?: boolean }>; remove: (name: string) => void };
  activePreset: string | null;
  pick: (name: string) => void;
  save: (name: string) => void;
  list: {
    counts: Record<string, number>; total: number; pending: boolean; at: number;
    error: string | null; shownKey: string | null; reload: () => Promise<void>; more: () => Promise<void>;
  };
  pinnedDoc: { error: string | null; data: unknown; reload: () => Promise<void> };
  group: string;
  rowsGroup: string;
  sort: string;
  states: string[];
  items: ListItem<R>[];
  endKey: string;
  displayed: R[];
  shown: number;
  closed: Set<string>;
  toggleGroup: (key: string) => void;
  sel: string[];
  selecting: boolean;
  setSelectOn: (on: boolean) => void;
  chosen: R[];
  leave: () => void;
  select: (row: R) => void;
  setConfirm: (value: null) => void;
  pinAll: (on: boolean) => void;
  bulkError: string | null;
  menu: { r: R; at: { x: number; y: number } } | null;
  setMenu: (menu: { r: R; at: { x: number; y: number } }) => void;
  closeMenu: () => void;
};
