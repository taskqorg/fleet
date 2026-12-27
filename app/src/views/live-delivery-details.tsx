import { Show } from 'solid-js';
import type { DeliveryHistoryReply, DeliveryJob, LiveDeliveryCell, LiveDeliverySubject } from '../../../contracts/generated/ops.ts';
import type { LinkedDeliveryMeasurement } from '../../../packages/ui/src/controls/delivery-pace.tsx';
import { durationSeconds } from '../../../packages/ui/src/index.ts';
import { useOp } from '../store.ts';
import { LiveDeliveryTests } from './live-delivery-tests.tsx';

const githubLink = (url?: string) => url?.startsWith('https://github.com/') ? url : undefined;
const exact = (ms: number) => durationSeconds(ms / 1000);
const recordedJob = (job: DeliveryJob) => job.reused === false && job.conclusion === 'success' && job.durationMs > 0;

function linkedEvidence(sample: LinkedDeliveryMeasurement, history: DeliveryHistoryReply) {
  const pr = history.prs.find(item => item.number === sample.pr);
  if (!pr) return;
  const inHour = (time?: string) => {
    const at = time ? Date.parse(time) : NaN;
    return at >= sample.fromMs && at < sample.toMs;
  };
  if (sample.stage === 'PR checks' && inHour(pr.prCiDone) && pr.durations.pr_ci === sample.valueMs) {
    return { id: pr.prCiRunId, attempt: pr.prCiAttempt, url: pr.prCiUrl };
  }
  if (sample.stage === 'Queue' && inHour(pr.mqCiDone) && pr.durations.queue === sample.valueMs) {
    // Match the same explicit completion and merged SHA as queuePeakRun in the hourly series.
    const matches = history.runs.filter(run => run.pr === pr.number && run.conclusion === 'success' &&
      run.completed === pr.mqCiDone && run.created <= pr.merged &&
      (run.attempt === 1 || run.started != null && run.started <= pr.merged));
    const exactMatches = pr.mergeSha ? matches.filter(run => run.sha === pr.mergeSha) : [];
    const run = exactMatches.length === 1 ? exactMatches[0] : matches.length === 1 ? matches[0] : undefined;
    if (!run) return;
    const job = run.jobs.filter(recordedJob).reduce<DeliveryJob | undefined>((longest, job) =>
      !longest || job.durationMs > longest.durationMs ? job : longest, undefined);
    return { id: run.id, attempt: run.attempt, url: run.url, job };
  }
  if (sample.stage === 'go-test') {
    const matches = history.runs.flatMap(run => run.pr === pr.number && inHour(run.completed) ? run.jobs
      .filter(job => recordedJob(job) && job.name === 'go-test' && job.durationMs === sample.valueMs)
      .map(job => ({ id: run.id, attempt: run.attempt, url: run.url, job })) : []);
    if (matches.length === 1) return matches[0];
  }
}

export function LiveDeliveryDetails(p: { sample: LiveDeliveryCell | LinkedDeliveryMeasurement; repo: string; subject?: LiveDeliverySubject }) {
  const history = useOp('delivery_history', () => p.sample.pr == null ? null : { number: p.sample.pr }, { revalidate: true });
  const authorized = () => history.state === 'current' && !history.stale && !history.error &&
    !history.awaitingReply && history.data?.repo === p.repo ? history.data : undefined;
  const pr = () => authorized()?.prs.find(item => item.number === p.sample.pr);
  const release = () => authorized()?.releases.find(item => item.tag === pr()?.release);
  const evidence = () => {
    if (!('stage' in p.sample)) return { id: p.sample.runId, attempt: p.sample.attempt, url: p.sample.runUrl };
    const retained = authorized();
    return retained && linkedEvidence(p.sample, retained);
  };
  const attempt = () => {
    const run = evidence();
    if (!run?.id || !run.attempt) return;
    const base = `https://github.com/${p.repo}/actions/runs/${run.id}`;
    if (run.url === base) return `${base}/attempts/${run.attempt}`;
  };
  const testIdentity = () => {
    if (p.repo !== 'taskqorg/fleet' || p.sample.pr != null && !authorized()) return;
    const run = evidence();
    return run?.id && run.attempt ? `${run.id}/${run.attempt}` : undefined;
  };
  const job = () => evidence()?.job;
  const jobLink = () => {
    const run = evidence(), step = job();
    if (!run?.id || !step?.id) return;
    const expected = `https://github.com/${p.repo}/actions/runs/${run.id}/job/${step.id}`;
    if (step.url === expected) return step.url;
  };
  const haveActions = () => !!(githubLink(p.subject?.url) || p.subject?.taskCode || attempt() || jobLink() || githubLink(release()?.workflow?.url));
  const links = () => <>
    <Show when={githubLink(p.subject?.url)}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">PR #{p.sample.pr}</a>}</Show>
    <Show when={p.subject?.taskCode}>{code => <a href={`/tasks/${encodeURIComponent(code())}`} target="_blank" rel="noopener noreferrer">Task</a>}</Show>
    <Show when={attempt()}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">CI attempt {evidence()?.attempt}</a>}</Show>
    <Show when={jobLink()}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">Job</a>}</Show>
    <Show when={githubLink(release()?.workflow?.url)}>{url => <a href={url()} target="_blank" rel="noopener noreferrer">Release</a>}</Show>
  </>;
  return <>
    <Show when={history.error}><p class="muted">Additional delivery details unavailable.</p></Show>
    <Show when={job()}>{step =>
      <div class="dv-focus"><span>{step().name} · {exact(step().durationMs)}</span>
        <span>Runner wait · {step().waitMs > 0 ? exact(step().waitMs) : '–'}</span></div>}
    </Show>
    <Show keyed when={testIdentity()} fallback={
      <Show when={haveActions()}><div class="cd-actions">{links()}</div></Show>
    }>{identity => {
      const [run, attempt] = identity.split('/').map(Number);
      return <LiveDeliveryTests run={run} attempt={attempt} existingJobUrl={jobLink()} haveActions={haveActions()}>
        {links()}
      </LiveDeliveryTests>;
    }}</Show>
  </>;
}
