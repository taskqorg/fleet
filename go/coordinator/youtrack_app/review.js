const entities = require('@jetbrains/youtrack-scripting-api/entities');

const label = 'FLT-review';
const property = 'fleetReviewBases';

function allowed(ctx) {
  return ctx.currentUser.login === 'fleet-agents' && ctx.issue.isReported &&
    ctx.issue.project.key === 'FLT' && ctx.issue.isVisibleTo(ctx.currentUser);
}

function snapshot(issue) {
  return { issueKey: issue.id, tagged: issue.hasTag(label), ...JSON.parse(issue.extensionProperties[property] || '{"owned":false,"bases":[],"revisions":{}}') };
}

function apply(ctx) {
  const issue = ctx.issue;
  const input = ctx.request.json();
  if (!input || input.issueKey !== issue.id || input.issueUpdated !== issue.updated ||
    !Array.isArray(input.observations) || input.observations.length === 0) {
    ctx.response.code = 409;
    return ctx.response.json({ error: 'Issue or observation changed' });
  }

  const tags = entities.Tag.findByName(label);
  const tag = tags.size === 1 ? tags.first() : null;
  if (!tag || tag.name !== label || !tag.canBeUsedForIssue(issue, ctx.currentUser)) {
    ctx.response.code = 403;
    return ctx.response.json({ error: 'Review tag is unavailable or ambiguous' });
  }

  const tagged = issue.tags.has(tag);
  const previous = snapshot(issue);
  // An existing application with no retained ownership is a manual hold.
  if (tagged && !previous.owned && previous.bases.length === 0) {
    return ctx.response.json(snapshot(issue));
  }

  const bases = new Set(previous.bases);
  const revisions = { ...previous.revisions };
  for (const observation of input.observations) {
    if (!observation || typeof observation.basisKey !== 'string' || !observation.basisKey.startsWith('youtrack-done-agreement:') ||
      observation.version !== 1 || observation.issueKey !== issue.id || observation.issueUpdated !== issue.updated) {
      ctx.response.code = 400;
      return ctx.response.json({ error: 'Invalid review observation' });
    }
    if (observation.verdict === 'unknown') continue;
    if (!Number.isSafeInteger(observation.planRevision) || observation.planRevision < 1 ||
      observation.planRevision < (revisions[observation.basisKey] || 0)) {
      ctx.response.code = 409;
      return ctx.response.json({ error: 'Review plan revision changed' });
    }
    revisions[observation.basisKey] = observation.planRevision;
    switch (observation.verdict) {
      case 'discrepancy':
        if (observation.reason === 'done_unconfirmed') bases.add(observation.basisKey);
        break;
      case 'resolved':
        if (['agreement_confirmed', 'approved_exception', 'issue_returned'].includes(observation.reason)) {
          bases.delete(observation.basisKey);
        }
        break;
    }
  }
  const next = { owned: tagged && previous.owned, bases: [...bases].sort(), revisions };
  // A manual removal suppresses a repeat application for the outstanding bases.
  if (!tagged && next.bases.some((basis) => !previous.bases.includes(basis))) {
    issue.tag(tag);
    next.owned = true;
  }
  if (next.owned && next.bases.length === 0) {
    issue.untag(tag);
    next.owned = false;
  }
  if (previous.owned !== next.owned || JSON.stringify(previous.bases) !== JSON.stringify(next.bases) ||
    JSON.stringify(previous.revisions) !== JSON.stringify(revisions)) {
    issue.extensionProperties[property] = JSON.stringify(next);
  }
  return ctx.response.json(snapshot(issue));
}

function endpoint(method, handle) {
  return {
    scope: 'issue',
    method,
    path: '/route',
    permissions: ['UPDATE_ISSUE'],
    handle: (ctx) => {
      if (allowed(ctx)) return handle(ctx);
      ctx.response.code = 404;
      return ctx.response.json({ error: 'Issue is unavailable for review routing' });
    },
  };
}

exports.httpHandler = {
  endpoints: [endpoint('GET', (ctx) => ctx.response.json(snapshot(ctx.issue))), endpoint('POST', apply)],
};
