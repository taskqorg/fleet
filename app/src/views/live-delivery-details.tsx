import { Show } from 'solid-js';
import type { LiveDeliveryCell, LiveDeliverySubject } from '../../../contracts/generated/ops.ts';
import { useOp } from '../store.ts';

const githubLink = (url?: string) => url?.startsWith('https://github.com/') ? url : undefined;

export function LiveDeliveryDetails(p: { cell: LiveDeliveryCell; repo: string; subject?: LiveDeliverySubject }) {
  const history = useOp('delivery_history', () => p.cell.pr == null ? null : { number: p.cell.pr });
  const pr = () => history.data?.repo === p.repo ? history.data.prs.find(item => item.number === p.cell.pr) : undefined;
  const release = () => history.data?.repo === p.repo ? history.data.releases.find(item => item.tag === pr()?.release) : undefined;
  const attempt = () => {
    const base = githubLink(p.cell.runUrl);
    if (!base || !p.cell.attempt || !p.cell.runId) return undefined;
    const expected = `https://github.com/${p.repo}/actions/runs/${p.cell.runId}`;
    return base === expected ? `${base}/attempts/${p.cell.attempt}` : undefined;
  };
  return <>
    <Show when={history.error}><p class="muted">Additional delivery details unavailable.</p></Show>
    <Show when={githubLink(p.subject?.url) || p.subject?.taskCode || attempt() || githubLink(release()?.workflow?.url)}>
      <div class="cd-actions">
        <Show when={githubLink(p.subject?.url)}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">PR #{p.cell.pr}</a>}</Show>
        <Show when={p.subject?.taskCode}>{code => <a href={`/tasks/${encodeURIComponent(code())}`} target="_blank" rel="noopener noreferrer">Task</a>}</Show>
        <Show when={attempt()}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">CI attempt {p.cell.attempt}</a>}</Show>
        <Show when={githubLink(release()?.workflow?.url)}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">Release</a>}</Show>
      </div>
    </Show>
  </>;
}
