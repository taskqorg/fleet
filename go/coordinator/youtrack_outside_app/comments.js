const entities = require('@jetbrains/youtrack-scripting-api/entities');

exports.httpHandler = {
  endpoints: [
    {
      scope: 'project',
      method: 'GET',
      path: '/ready',
      permissions: ['CREATE_COMMENT'],
      handle: (ctx) => ctx.response.json({ ready: true }),
    },
    {
      scope: 'project',
      method: 'POST',
      path: '/add',
      permissions: ['CREATE_COMMENT'],
      handle: (ctx) => {
        const input = ctx.request.json();
        if (typeof input?.issue !== 'string' || typeof input.text !== 'string' || !input.text.trim()) {
          ctx.response.code = 400;
          return ctx.response.json({ error: 'Issue and comment text are required' });
        }
        // The endpoint resolves the bound project. Membership and visibility
        // are checked in the transaction that writes the comment.
        const issue = entities.Issue.findById(input.issue);
        if (!issue || !issue.isReported || issue.project?.key !== ctx.project.key || !issue.isVisibleTo(ctx.currentUser)) {
          ctx.response.code = 404;
          return ctx.response.json({ error: 'Issue is unavailable in this project' });
        }
        const comment = issue.addComment(input.text, ctx.currentUser);
        return ctx.response.json({ id: comment.id, text: comment.text, created: comment.created });
      },
    },
  ],
};
