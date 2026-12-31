import type { Family, Focus, Lens, Mark } from './model.ts';

type Point = readonly [number, number];
type Formation = Readonly<{ k: string; a: readonly Mark[]; x: number; y: number; r: number }>;
type Shape = {
  grow(group: Formation, radius: number, put: (id: string, x: number, y: number) => void): void;
  draw(group: Formation, x: number, y: number, radius: number, color: string): string;
};
type Rule = {
  when(mark: Mark, lens: Lens): boolean;
  shape(mark: Mark, lens: Lens): string;
};
export type Extensions = {
  families?: readonly Family[];
  shapes?: Readonly<Record<string, Shape>>;
  rules?: readonly Rule[];
};
export type MapState = {
  width: number;
  height: number;
  start: number;
  from: number;
  span: number;
  lens: Lens;
  layoutKey: string;
  provisional?: boolean;
  remember?: boolean;
  marks: readonly Mark[];
  focus?: Focus;
  highlight?: ReadonlySet<string>;
  operationMembers?: ReadonlySet<string>;
  suffixes: ReadonlyMap<string, string>;
  inside: boolean;
  depth: 'all' | 'groups';
  event?: string;
  z: number;
  cx: number;
  cy: number;
  empty: string;
};
export function createMap(extensions?: Extensions, storage?: Pick<Storage, 'getItem' | 'setItem'>): {
  key(mark: Mark, lens: Lens): string;
  matches(mark: Mark, focus?: Focus): boolean;
  tone(mark: Mark): string;
  paint(state: MapState): string;
  point(id: string): Point | undefined;
  picked(x: Point[0], y: Point[1]): string | undefined;
};
