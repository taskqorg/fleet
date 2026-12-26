import { parsePublicLimits } from '../../../../../src/index.ts';
import fixture from './limits.json';

export const snapshot = parsePublicLimits(fixture);
