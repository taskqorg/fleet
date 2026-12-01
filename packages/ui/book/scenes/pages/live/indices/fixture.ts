import type { LiveIndicesData } from '../../../../../src/index.ts';
import replay from './observed.json';

export const observed: LiveIndicesData = {
  ...replay,
  flow: replay.flow as LiveIndicesData['flow'],
  cost: replay.cost as LiveIndicesData['cost'],
};
