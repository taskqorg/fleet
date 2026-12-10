import { For, Show } from 'solid-js';
import { moment } from '../format.ts';
import { DetailSection, ProblemRow } from '../controls/primitives.tsx';

export type SandboxProof =
  | { state: 'not-measured'; since?: number }
  | { state: 'unknown'; since?: number }
  | { state: 'passed' | 'failed'; measuredAt?: number; detail?: string };

export function sandboxWriteText(proof: SandboxProof, now: number): string {
  if (proof.state === 'not-measured' && proof.since != null) {
    return 'sandbox write: measuring since ' + moment(proof.since, now);
  }
  if (proof.state === 'not-measured') return 'sandbox write: measuring';
  return 'sandbox write: ' + proof.state;
}

export type ReadinessFinding = {
  id: string; title: string; scope: string; remedy: string; actor: string;
  href: string; label: string;
};

export function ReadinessFindings(p: {
  findings: readonly ReadinessFinding[];
  previewCount?: number;
  onOpen: (href: string, opener: HTMLElement) => void;
}) {
  const limit = () => p.previewCount ?? 4;
  return <Show when={p.findings.length}>
    <DetailSection title="Readiness" count={p.findings.length}>
      <div class="sys-problems" data-ui="measured-readiness">
        <For each={p.findings.slice(0, limit())}>{finding =>
          <ProblemRow severity="warning" title={finding.title}
            facts={<>{finding.scope}<br />{finding.actor} · {finding.remedy}</>}
            actions={[]} link={{ label: finding.label, href: finding.href,
              onOpen: opener => p.onOpen(finding.href, opener) }} />
        }</For>
        <Show when={p.findings.length > limit()}>
          <a class="btn quiet" href="/system/problems" onClick={e => {
            e.preventDefault();
            p.onOpen('/system/problems', e.currentTarget);
          }}>Open Problems</a>
        </Show>
      </div>
    </DetailSection>
  </Show>;
}
