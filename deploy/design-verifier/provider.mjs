export const repository = 'github.com/taskqorg/fleet';
export const repo = '/repos/taskqorg/fleet';
export const repositoryId = 1450484391;
export const appId = 5962560;
export const installationId = 186718702;
const queuePrefix = 'refs/heads/gh-readonly-queue/main/';
const queueRef = /^refs\/heads\/gh-readonly-queue\/main\/pr-([1-9][0-9]*)-([a-f0-9]{40})$/;
const mainRef = 'refs/heads/main';
const target = 'main';
export const sha = value => typeof value === 'string' && /^[0-9a-f]{40}$/.test(value);
const positive = value => Number.isSafeInteger(value) && value > 0;

// A pending cause is a stable key compared by equality, never message text.
// Every wait site names its cause, for example `queue-page` or `impact-unmapped:<path>`. A key-less error
// falls back to its class, file and function, never a line number, so a redeploy that only moves code keeps
// the cause and its 15-minute clock.
export const siteOf = stack => {
  const frame = String(stack).split('\n').slice(1)
    .find(line => /^\s*at /.test(line) && !/at (new \w+|VerificationWait|requireFact|throwSite)\b/.test(line)) ?? '';
  const match = /^\s*at (?:async )?(?:(\S+) \()?(?:[a-z]+:\/\/)?(?:[^\s()]*\/)?([^/\s():]+):\d+:\d+\)?$/.exec(frame);
  return match ? `${match[2]}#${match[1] ?? 'anonymous'}` : 'unknown';
};
const throwSite = () => siteOf(new Error().stack);
export class VerificationWait extends Error {
  // `options` may be the key or `{ key, cause }`; a third argument is the cause.
  constructor(message, options, cause) {
    const { key, cause: inner = cause } = typeof options === 'object' && options !== null ? options : { key: options };
    super(message, inner === undefined ? undefined : { cause: inner });
    this.key = key ?? `${new.target.name}@${throwSite()}`;
  }
}
export const causeKey = error => error?.key ?? `${error?.constructor?.name ?? 'Error'}@${siteOf(error?.stack)}`;
export class RendererBusy extends VerificationWait {
  constructor() { super('Protected renderer is busy. The renderer will retry.', 'renderer-busy'); }
}
export class QueueModeUnconfirmed extends VerificationWait {}
export class DesignBlocked extends Error {}
// The protected renderer is down for a reason waiting will not fix: the check asks for action instead of hanging.
export class ActionRequired extends VerificationWait {}
export class RendererUnavailable extends ActionRequired {}
// A protected path with no policy line has no owner to decide it: the check concludes naming the path, never waits.
export class ImpactUnmapped extends ActionRequired {}
export class DesignAbsent extends DesignBlocked {}
const requireFact = (key, value, message) => { if (!value) throw new VerificationWait(message, key); };

function pull(row) {
  requireFact('pr-facts', positive(row?.number) && row.base?.repo?.id === repositoryId && row.base.ref === target &&
    sha(row.base.sha) && sha(row.head?.sha) && typeof row.head.ref === 'string' && row.head.ref,
  'GitHub returned incomplete Fleet PR facts');
  return { kind: 'pull_request', repository, target, number: row.number, head: row.head.sha, base: row.base.sha,
    branch: row.head.ref, sourceRepositoryId: row.head.repo?.id ?? null };
}

const samePR = (a, b) => a.head === b.head && a.base === b.base && a.branch === b.branch &&
  a.sourceRepositoryId === b.sourceRepositoryId;

function branch(row, ref) {
  requireFact('branch-facts', row?.ref === ref && row.object?.type === 'commit' && sha(row.object.sha), 'GitHub returned incomplete branch facts');
  return row.object.sha;
}

export function githubCandidates(api) {
  const read = (path, options) => api(repo + path, options);
  const readRef = async ref => branch(await read('/git/ref/' + ref.slice('refs/'.length)), ref);
  async function assertGroupRef(event) {
    requireFact('queue-head-or-base', event.ref.startsWith(queuePrefix) && await readRef(mainRef) === event.base &&
      await readRef(event.ref) === event.head, 'The merge queue head or base changed');
  }
  async function list(path) {
    const all = [];
    for (let page = 1; ; page++) {
      const rows = await read(path + (path.includes('?') ? '&' : '?') + 'per_page=100&page=' + page);
      requireFact('github-list', Array.isArray(rows), 'GitHub returned an invalid list');
      all.push(...rows);
      if (rows.length < 100) return all;
    }
  }

  async function readPR(number) {
    const row = await read('/pulls/' + number);
    const event = pull(row);
    requireFact('pr-not-open', event.number === number && row.state === 'open', 'The PR is no longer open on Fleet main');
    return event;
  }

  async function readQueueMode() {
    const message = 'GitHub did not confirm one effective MERGE queue rule for Fleet main';
    let rules;
    try {
      rules = await list('/rules/branches/' + target);
    } catch {
      throw new QueueModeUnconfirmed(message, 'queue-mode');
    }
    const queueRules = rules.filter(rule => rule?.type === 'merge_queue');
    if (rules.some(rule => typeof rule?.type !== 'string' || !rule.type) ||
        queueRules.length !== 1 || queueRules[0].parameters?.merge_method !== 'MERGE')
      throw new QueueModeUnconfirmed(message, 'queue-mode');
    return queueRules[0].parameters.merge_method;
  }

  async function readQueue() {
    const entries = new Map();
    const ids = new Set();
    const cursors = new Set();
    let total;
    let cursor = null;
    for (;;) {
      const result = await api('/graphql', { method: 'POST', body: { variables: { cursor }, query: `
        query FleetDesignQueue($cursor: String) {
          repository(owner: "taskqorg", name: "fleet") {
            databaseId nameWithOwner
            mergeQueue(branch: "main") {
              entries(first: 100, after: $cursor) {
                totalCount pageInfo { hasNextPage endCursor }
                nodes { id pullRequest { number headRefOid baseRefName state } }
              }
            }
          }
        }` } });
      const owner = result?.data?.repository;
      const page = owner?.mergeQueue?.entries;
      requireFact('queue-unconfirmed', (result?.errors === undefined || (Array.isArray(result.errors) && result.errors.length === 0)) &&
        owner?.databaseId === repositoryId && owner.nameWithOwner === 'taskqorg/fleet' && Array.isArray(page?.nodes) &&
        typeof page.pageInfo?.hasNextPage === 'boolean',
      'GitHub did not confirm the live merge queue');
      total ??= page.totalCount;
      requireFact('queue-count', Number.isSafeInteger(total) && total >= 0 && page.totalCount === total,
        'GitHub returned an inconsistent merge queue count');
      for (const row of page.nodes) {
        const pr = row?.pullRequest;
        requireFact('queue-member-facts', typeof row?.id === 'string' && row.id && !ids.has(row.id) && positive(pr?.number) &&
          sha(pr.headRefOid) && pr.baseRefName === target && pr.state === 'OPEN' && !entries.has(pr.number),
        'GitHub returned incomplete queue member facts');
        ids.add(row.id);
        entries.set(pr.number, { id: row.id, number: pr.number, head: pr.headRefOid });
      }
      if (!page.pageInfo.hasNextPage) {
        requireFact('queue-page', entries.size === total, 'GitHub returned an incomplete merge queue page');
        return entries;
      }
      cursor = page.pageInfo.endCursor;
      requireFact('queue-page', typeof cursor === 'string' && cursor && !cursors.has(cursor) && page.nodes.length > 0 && entries.size < total,
        'GitHub returned an incomplete merge queue page');
      cursors.add(cursor);
    }
  }

  async function readGroup(event, git) {
    const match = queueRef.exec(event.ref);
    requireFact('queue-ref-unsupported', match, 'GitHub returned an unsupported merge queue ref');
    await assertGroupRef(event);
    const mergeMethod = await readQueueMode();
    const chain = await git.groupChain(event);
    requireFact('queue-ref-parent', chain.length && chain[0].parent === match[2], 'The queue ref does not match its first parent');
    const queue = [...(await readQueue()).values()];
    const members = [];
    for (const { commit, parent, original } of chain) {
      const row = await read('/commits/' + commit);
      // Provider-generated merge commits on the live queue ref, never a PR number from author text.
      requireFact('queue-merge-commit', row.sha === commit && row.committer?.id === 19864447 && row.commit?.verification?.verified === true &&
        row.parents?.length === 2 && row.parents[0].sha === parent && row.parents[1].sha === original,
      'GitHub did not confirm the queue merge commit');
      const linked = queue.filter(pr => pr.head === original);
      requireFact('queue-original-pr', linked.length === 1, 'GitHub did not identify one queued PR for the original commit');
      const member = await readPR(linked[0].number);
      requireFact('queue-member-moved', member.head === original, 'A merge group member has moved to a new PR head');
      members.push({ ...member, mergeCommit: commit, queueEntryId: linked[0].id });
    }
    requireFact('queue-final-pr', members[0].number === Number(match[1]), 'The queue ref names a different final PR');
    return { ...event, complete: true, mergeMethod, members: members.reverse() };
  }

  return {
    async snapshot() {
      const rows = await list('/pulls?state=open&base=main');
      const prs = rows.map(pull);
      const open = new Set(prs.map(pr => pr.number));
      const base = await readRef(mainRef);
      const refs = await list('/git/matching-refs/heads/gh-readonly-queue/main/');
      const groups = [];
      for (const row of refs) {
        const match = queueRef.exec(row?.ref);
        requireFact('queue-ref-unsupported', match, 'GitHub returned an unsupported merge queue ref');
        // GitHub can leave refs around for closed PRs. The refs cannot authorize a check.
        if (open.has(Number(match[1]))) groups.push({ kind: 'merge_group', repository, target,
          ref: row.ref, head: branch(row, row.ref), base });
      }
      return [...prs, ...groups];
    },
    async readCandidate(event, git) {
      if (event.kind === 'merge_group') return readGroup(event, git);
      const actual = await readPR(event.number);
      requireFact('pr-changed', samePR(actual, event), 'The PR source, head or base changed');
      return actual;
    },
    async assertCurrent(event, candidate) {
      if (event.kind === 'pull_request') {
        const current = await readPR(event.number);
        requireFact('pr-changed', samePR(current, event), 'The PR source, head or base changed');
        return;
      }
      if (candidate) {
        const queue = await readQueue();
        const entries = [...queue.values()];
        for (const member of candidate.members) {
          const entry = queue.get(member.number);
          requireFact('queue-member-left', entry?.id === member.queueEntryId && entry?.head === member.head &&
            !entries.some(other => other.number !== member.number && other.head === member.head) &&
            samePR(await readPR(member.number), member), 'A merge group member has moved or left the queue');
        }
      }
      await assertGroupRef(event);
      // Re-read the effective rule after membership, PR and ref checks, just before the check write.
      if (candidate) await readQueueMode();
    },
  };
}
