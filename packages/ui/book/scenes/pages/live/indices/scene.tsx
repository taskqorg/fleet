import { LiveIndices } from '../../../../../src/index.ts';
import { observed } from './fixture.ts';

export default function LiveIndicesScene() {
  return <div class="live"><LiveIndices data={observed} timezone="Asia/Bangkok" /></div>;
}
