import { For, Show } from 'solid-js';
import { DetailHead, DetailSection, EntityCode, KvRow, ShareBar, Sparkline, StateBadge, bytes, type DataTone } from '../../../../../src/index.ts';
import type { SceneProps } from '../../../../scene-shell.tsx';
import { mac, windows } from './fixture.ts';

const text = (v: number) => bytes(v).text;
const parts = (xs: [string, number][]) => xs.map(([label, v], i) => ({ label, v, tone: `d${i + 1}` as DataTone }));

export default function Scene(props: SceneProps) {
  const d = () => props.path.endsWith('windows') ? windows : mac;
  const freed = () => d().freed.reduce((s, x) => s + x[1], 0);
  return <article class="detail" style={{ width: '100%', 'max-width': '64rem', margin: '0 auto', 'box-sizing': 'border-box' }} aria-label="Host detail" data-disk-study>
    <DetailHead title={d().host} state={<StateBadge family="host" state="online" />} />
    <DetailSection title="Disk" action={<span class="muted">inventory 8m</span>}>
      <div class="disk-head">
        <span class="disk-figure"><b>{text(d().total)}</b> <span class="muted">Fleet on disk</span></span>
        <Sparkline values={d().trend} label="Fleet bytes on disk, daily maximum" />
      </div>
      <ShareBar label="Fleet on disk by kind" parts={parts(d().kinds)} value={text} />
      <h4 class="disk-sub">By project</h4>
      <For each={d().projects}>{x => <KvRow lead={<EntityCode id={x[0]} code={x[0]} kind="project" cls="inline" />}
        label={`${x[1]} worktrees`} value={<span class="muted">{text(x[2])}</span>} />}</For>
    </DetailSection>
    <DetailSection title="Freed in 24 h" action={<b class="num">{text(freed())}</b>}>
      <ShareBar label="Freed in 24 hours by kind" parts={parts(d().freed)} value={text} />
    </DetailSection>
    <DetailSection title="Kept">
      <KvRow label="Build cache" meta="makes builds fast" value={<span class="num">{text(d().cache)}</span>} />
      <KvRow label="Everything else" meta="not Fleet's" value={<span class="num">{text(d().other)}</span>} />
      <Show when={d().kept.length}>
        <h4 class="disk-sub">Worktrees made outside Fleet</h4>
        <For each={d().kept}>{x => <KvRow label={x[0]} meta={x[1] || undefined} value={<span class="num">{x[2]}</span>} />}</For>
      </Show>
    </DetailSection>
  </article>;
}
