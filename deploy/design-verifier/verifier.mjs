import { proseApp } from '../../packages/ui/scripts/design-impact.mjs';
import { ProtectedImpactUnverified, ProtectedDesignRejection, verifyProtectedDesignCandidate } from '../../packages/ui/scripts/design-protected.mjs';
import { ActionRequired, causeKey, DesignAbsent, DesignBlocked, QueueModeUnconfirmed, RendererUnavailable, VerificationWait } from './provider.mjs';

const decision = ({ found, review, selected }) => ({
  number: found.number, head: found.head, branch: found.branch, writer: found.writer,
  task: review.taskId, question: review.questionId, execution: review.executionId,
  owner: review.owner, digest: review.digest, option: selected.key, sourceSha256: found.sourceSha256,
});

const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
// A check never waits in progress longer than this; it then concludes with the reason.
export const PENDING_LIMIT_MS = 15 * 60_000;
const REASON_LIMIT = 400;
const publicReason = reason => reason.replace(/[\x00-\x1f\x7f]/g, ' ').slice(0, REASON_LIMIT);

// One owner of the expiry rule (fleet-delivery-pipeline.md#design-approval). The record per head is
// { run, key, reason, expired }: `run` is when the head's open in_progress run began, `key` the current cause.
// A run open for PENDING_LIMIT_MS concludes action_required. The conclusion covers its cause key; a different
// cause after the conclusion opens a new run with a new clock. A cause change inside an open run keeps `run`.
// `expired` is saved by `confirm()` only after GitHub accepted the conclusion, so a refused write never
// restarts the clock. A stored record that is unusable concludes at once with the clock diagnostic.
// The clock note is the part that explains the conclusion: the text is cut first, the note is kept whole.
export const withSuffix = (text, suffix) => {
  const note = publicReason(suffix);
  return publicReason(text).slice(0, REASON_LIMIT - note.length) + note;
};
const validRecord = (r, now) => r && typeof r === 'object' && typeof r.key === 'string' && Number.isFinite(r.run ?? r.since) &&
  (r.run ?? r.since) <= now && (!r.expired || (typeof r.reason === 'string' && r.reason !== ''));

export async function settlePending(receipts, head, key, reason, now = Date.now()) {
  const noop = async () => {};
  try {
    let record = await receipts.readPending(head);
    if (record !== null && !validRecord(record, now)) throw new Error('unusable pending record');
    if (record) record.run ??= record.since; // an older record names its start `since`
    if (record?.expired && record.key !== key) {
      // The new cause's clock is saved now, so its run cannot outlive the limit; the expired record stays
      // as `prior` until the new run is published, and the old cause returning meanwhile keeps its conclusion.
      const fresh = { run: now, key, reason };
      await receipts.writePending(head, { ...fresh, prior: record });
      return { conclusion: null, reason, confirm: () => receipts.writePending(head, fresh) };
    }
    if (record?.prior?.key === key && record.key !== key)
      return { conclusion: 'action_required', reason: record.prior.reason, confirm: async () => {}, keep: true };
    if (!record) record = { run: now, key, reason };
    record.key = key;
    if (record.expired) return { conclusion: 'action_required', reason: record.reason, confirm: noop, keep: true };
    if (now - record.run >= PENDING_LIMIT_MS) {
      const { prior, ...rest } = record;
      const expired = { ...rest, reason: withSuffix(reason, ` (no conclusion after ${PENDING_LIMIT_MS / 60_000} min)`), expired: true };
      return { conclusion: 'action_required', reason: expired.reason, confirm: () => receipts.writePending(head, expired), keep: true };
    }
    await receipts.writePending(head, record);
    return { conclusion: null, reason, confirm: noop };
  } catch {
    return { conclusion: 'action_required', reason: withSuffix(reason, ' (the pending clock is unavailable)'), confirm: noop };
  }
}

// A SHA with several active provider identities has no single owner to verify; it waits, then concludes.
export async function evaluateShared(head, candidates, { provider, receipts, checks, signal, now = Date.now }) {
  const ensureRunning = () => { if (signal?.aborted) throw new Error('Verifier stopped'); };
  ensureRunning();
  const pending = 'The SHA has multiple active provider identities';
  const { conclusion, reason, confirm, keep } = await settlePending(receipts, head, 'multiple-identities', pending, now());
  // The candidate list leaves the retained evidence once concluded, so a changing list opens no new run.
  const evidence = { head, classification: 'pending', reason, ...(conclusion === null && { candidates }) };
  const id = await receipts.retain(evidence, conclusion);
  ensureRunning();
  const check = await checks.publish(head, id, conclusion, reason, async () => {
    for (const current of candidates) await provider.assertCurrent(current);
    ensureRunning();
  });
  // A clock-error conclusion keeps no record; only an expired record stays so the same cause stays concluded.
  if (conclusion !== null && !keep) await receipts.clearPending(head).catch(() => {});
  await receipts.recordReadback(id, check);
  await confirm();
  return { ...check, kind: candidates[0].kind, classification: 'pending', reason };
}

export async function evaluate(event, { provider, git, receipts, checks, fleet, runner, rendererPending = false, rendererFailure, outage, signal, now = Date.now }) {
  let candidate, policy, evidence, conclusion, evidenceState, pendingKey;
  let confirm = async () => {};
  const memberReceipts = [];
  const visual = {};
  const selections = new Map();

  async function readSelection(member) {
    if (!fleet) throw new VerificationWait('Protected Fleet design evidence access is unavailable', 'fleet-evidence-unavailable');
    const selection = await fleet.evidence(member);
    if (!selection) throw new DesignAbsent('Fleet has no current selection and admission for the exact PR head');
    return selection;
  }

  async function select() {
    const members = candidate.members?.filter(member => memberReceipts.some(
      r => r.number === member.number && r.classification === 'selected-preview-matches')) ?? [candidate];
    const all = new Map();
    for (const member of members) {
      const admission = await readSelection(member);
      if (candidate.members) {
        const receipt = memberReceipts.find(r => r.number === member.number);
        if (receipt.decisions.length !== 1 || !same(receipt.decisions[0], decision(admission)))
          throw new DesignBlocked('An original PR receipt identifies an older design decision or writer');
      }
      selections.set(member, admission);
      for (const original of admission.selected.cases) {
        if (all.has(original.scopeKey)) throw new DesignBlocked('Selected queue cases have overlapping scope');
        const recipe = admission.found.recipes.find(r => r.scopeKey === original.scopeKey);
        all.set(original.scopeKey, { member, admission, original, recipe, sourceSha256: admission.found.sourceSha256 });
      }
    }
    return all;
  }

  // True when settlePending concluded the check; its expired record is kept so a retry stays concluded.
  let settled = false;
  function failed(err) {
    settled = false;
    const blocked = err instanceof DesignBlocked || err instanceof ProtectedDesignRejection;
    const unavailable = err instanceof ActionRequired;
    conclusion = unavailable ? 'action_required' : blocked ? 'failure' : null;
    pendingKey = causeKey(err);
    evidenceState = err instanceof DesignAbsent ? 'absent' : blocked ? 'blocked' : 'unknown';
    const reason = err instanceof VerificationWait || unavailable || err instanceof ProtectedImpactUnverified || blocked ? err.message :
      'Protected verification could not confirm provider or local evidence';
    evidence = { ...event, classification: blocked ? 'visual-or-unknown' : 'pending', reason: publicReason(reason) };
  }

  try {
    await git.ensure(event);
    candidate = await provider.readCandidate(event, git);
    evidence = await verifyProtectedDesignCandidate(event, {
      repositoryDir: git.dir,
      ...(git.changes && { readChanges: current => git.changes(current) }),
      ...(git.appImports && { readAppImports: current => git.appImports(current.head) }),
      readCandidate: async () => candidate,
      readPRReceipt: async member => {
        const receipt = await receipts.readPR(member);
        if (!receipt) throw new VerificationWait('Waiting for a protected check on an original PR head', 'original-receipt-wait:' + member.number);
        memberReceipts.push({ number: member.number, head: member.head, receipt: receipt.externalId,
          classification: receipt.classification, decisions: receipt.visual?.decisions ?? [] });
        return receipt;
      },
      // A scene or spec declared by the candidate cannot map its own impact.
      readSceneInventory: () => [],
      measureImpact: async (_event, paths) => {
        // Prose (nonvisual unless an exact line says otherwise) reads the policy while the renderer is absent; an
        // exact line that selects a visual case keeps the check pending.
        if (!runner && !rendererFailure && outage && paths.every(proseApp)) {
          const measured = await outage.impact(event, paths, git, visual);
          policy = measured.policy;
          if (Object.values(measured.paths).some(cases => cases.length)) {
            if (rendererPending) throw new VerificationWait('Protected VM renderer is temporarily unavailable', 'renderer-unavailable');
            throw new VerificationWait('Protected normal-route impact review is unconfigured for this change', 'impact-unconfigured');
          }
          return measured;
        }
        if (!runner) {
          if (rendererFailure) {
            // The policy mapping needs no renderer: a nonvisual change is still nonvisual during an outage.
            const measured = await outage.impact(event, paths, git, visual);
            policy = measured.policy;
            if (Object.values(measured.paths).some(cases => cases.length))
              throw new RendererUnavailable(`Visual parity is unavailable: ${rendererFailure}`, 'renderer-failed');
            return measured;
          }
          if (rendererPending) throw new VerificationWait('Protected VM renderer is temporarily unavailable', 'renderer-unavailable');
          throw new VerificationWait('Protected normal-route impact review is unconfigured for this change', 'impact-unconfigured');
        }
        const measured = await runner.impact(event, paths, git, visual);
        policy = measured.policy;
        return measured;
      },
      measureParity: async (_event, scope) => {
        const selected = await select();
        if (selected.size !== scope.length || scope.some(key => !selected.has(key)))
          throw new DesignBlocked('Protected impact and the selected design cases cover different scope');
        return runner.measure(event, git, policy, selected, visual, fleet.original);
      },
      readAdmittedTasks: () => [...selections.values()].map(({ found, review }) =>
        ({ number: found.number, head: found.head, task: review.taskId })),
      readReview: task => {
        const hit = [...selections.values()].find(({ review }) => review.taskId === task);
        return hit && { ...hit.review, selection: hit.found.selection };
      },
      readOriginal: id => {
        // The scoped Fleet response has revalidated metadata and bytes across the seal.
        // Only the selected captures were read by the comparator.
        for (const { review } of selections.values()) for (const option of review.options) {
          const frame = option.cases.flatMap(c => c.frames).find(f => f.artifactId === id);
          if (frame) return { state: 'stored', mediaType: 'image/png', sha256: frame.sha256, executionId: review.executionId,
            task: review.taskId, project: review.projectId, repository: review.repository };
        }
      },
    });
    if (evidence.classification === 'nonvisual' && memberReceipts.some(r => r.classification === 'selected-preview-matches'))
      throw new DesignBlocked('Combined impact cannot omit the visual scope of an original PR');
    conclusion = 'success';
    evidenceState = 'verified';
  } catch (err) {
    failed(err);
  }

  async function settle() {
    if (conclusion !== null) return;
    let result;
    ({ conclusion, reason: evidence.reason, confirm, ...result } = await settlePending(receipts, event.head, pendingKey, evidence.reason, now()));
    settled = conclusion !== null && result.keep === true;
  }
  await settle();

  const ensureRunning = () => { if (signal?.aborted) throw new Error('Verifier stopped'); };
  const publication = async (recheck = false) => {
    ensureRunning();
    evidence.evidenceState = evidenceState;
    if (event.kind === 'pull_request') evidence.source = { branch: event.branch, repositoryId: event.sourceRepositoryId };
    if (event.kind === 'merge_group' && candidate) evidence.queue = {
      ref: event.ref, mergeMethod: candidate.mergeMethod,
      commits: candidate.members.map(({ number, head, mergeCommit, branch, sourceRepositoryId, queueEntryId }) =>
        ({ number, head, mergeCommit, branch, sourceRepositoryId, queueEntryId })),
      memberReceipts,
    };
    if (selections.size || Object.keys(visual).length)
      evidence.visual = { ...visual, decisions: [...selections.values()].map(decision) };
    const id = await receipts.retain(evidence, conclusion);
    ensureRunning();
    const summary = evidence.reason ?? evidence.classification;
    const check = await checks.publish(event.head, id, conclusion, summary, async () => {
      if (recheck) {
        try {
          for (const [member, used] of selections) {
            const current = await readSelection(member);
            if (!same(decision(current), decision(used)))
              throw new DesignBlocked('The owner selection or writer changed during the check');
            if (candidate.members) {
              const receipt = await receipts.readPR(member);
              if (receipt?.externalId !== memberReceipts.find(r => r.number === member.number).receipt)
                throw new VerificationWait('The protected original-head receipt changed during the check', 'original-receipt-changed:' + member.number);
            }
          }
          if (!(runner ?? outage).policyIsCurrent(visual.policy)) throw new DesignBlocked('The protected route policy changed during the check');
        } catch (err) {
          throw new FreshnessError(err);
        }
      }
      await provider.assertCurrent(event, candidate);
      ensureRunning();
    });
    // Every conclusion ends the head's pending record, except the expired record settlePending keeps so the
    // same cause stays concluded; a provisional success that retries keeps it. Cleared before the local readback.
    if (conclusion !== null && !settled) await receipts.clearPending(event.head).catch(() => {});
    await receipts.recordReadback(id, check);
    await confirm();
    return { ...check, kind: event.kind, number: event.number, ref: event.ref, classification: evidence.classification,
      evidenceState, reason: evidence.reason };
  };
  try {
    return await publication(conclusion === 'success' && Boolean(visual.policy));
  } catch (err) {
    if (err instanceof QueueModeUnconfirmed) {
      candidate = undefined;
      failed(err);
    } else if (err instanceof FreshnessError) {
      failed(err.cause);
    } else throw err;
    await settle();
    return publication();
  }
}

class FreshnessError extends Error {
  constructor(cause) { super('The protected inputs changed before check publication', { cause }); }
}
