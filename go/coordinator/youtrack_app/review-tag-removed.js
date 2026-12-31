const entities = require('@jetbrains/youtrack-scripting-api/entities');

exports.rule = entities.Issue.onChange({
  title: 'Fleet review: forget ownership on removal or return to FLT',
  guard: (ctx) => ctx.issue.project.key === 'FLT' && !!ctx.issue.extensionProperties.fleetReviewBases &&
    (ctx.issue.isChanged('project') || ctx.issue.tags.removed.find((tag) => tag.name === 'FLT-review')),
  action: (ctx) => {
    const state = JSON.parse(ctx.issue.extensionProperties.fleetReviewBases);
    state.owned = false;
    ctx.issue.extensionProperties.fleetReviewBases = JSON.stringify(state);
  },
  requirements: {},
});
