import { Button, DetailSection, EntityCode, KvRow } from '../../../../../../src/index.ts';
import { botPath } from '../bot-runs/paths.ts';

export function Hal0Overview(p: { go: (path: string, key?: string) => void; result?: { code: string; title: string; open: () => void } }) {
  const tasks = botPath + '?tab=tasks';
  return <section class="stack hal0-overview" aria-label="HAL0 overview">
    <DetailSection title="Ready for your next instruction">
      <p>Ask HAL0 to check a Fleet result or coordinate a follow-up. Include the task or result you want it to use.</p>
    </DetailSection>
    <DetailSection title="Fleet work">
      <KvRow icon="activity" label="In progress" meta="Work HAL0 is coordinating"
        value={<span data-return="hal0-active" data-book-focus="hal0-active"><Button label="Active tasks" kind="quiet" onClick={() => p.go(tasks + '&bucket=active', 'hal0-active')} /></span>} />
      <KvRow icon="pause" label="Waiting" meta="Work that needs a decision or dependency"
        value={<span data-return="hal0-waiting" data-book-focus="hal0-waiting"><Button label="Waiting tasks" kind="quiet" onClick={() => p.go(tasks + '&bucket=waiting', 'hal0-waiting')} /></span>} />
      <KvRow icon="history" label="Completed" meta="Recently finished work"
        value={<span data-return="hal0-history" data-book-focus="hal0-history"><Button label="Task history" kind="quiet" onClick={() => p.go(tasks + '&bucket=history', 'hal0-history')} /></span>} />
    </DetailSection>
    {p.result && <DetailSection title="Linked result">
      <KvRow icon="file-text" label={p.result.title} meta={<EntityCode kind="result" code={p.result.code} />}
        value={<span data-return="bot-result" data-book-focus="bot-result"><Button label="Open result" icon="external-link" kind="quiet" onClick={p.result.open} /></span>} />
    </DetailSection>}
  </section>;
}
