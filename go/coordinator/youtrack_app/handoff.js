// Fleet handoff (docs/designs/fleet-connections.md, YouTrack): one hint to Fleet when an issue's assignee changes or a
// comment is added. The body is {issueId, signal, revision} only; Fleet reads everything else through its own
// connection. The token and the edge access secret are app secret settings, used only as request headers.
const entities = require('@jetbrains/youtrack-scripting-api/entities');
const http = require('@jetbrains/youtrack-scripting-api/http');

exports.rule = entities.Issue.onChange({
  title: 'Fleet handoff: signal an assignment or a comment',
  guard: (ctx) => {
    const issue = ctx.issue;
    return issue.isReported && !issue.becomesRemoved &&
      (issue.isChanged('Assignee') || issue.comments.added.isNotEmpty());
  },
  action: (ctx) => {
    const issue = ctx.issue;
    const settings = ctx.settings;
    const connection = new http.Connection(settings.webhookUrl, null, 10000);
    connection.addHeader('Content-Type', 'application/json');
    connection.addHeader('X-Fleet-Webhook-Token', settings.bearer);
    if (settings.accessClientId) {
      connection.addHeader('CF-Access-Client-Id', settings.accessClientId);
      connection.addHeader('CF-Access-Client-Secret', settings.accessClientSecret);
    }
    // One async call per execution: an assignment covers a comment made in the same change.
    const signal = issue.isChanged('Assignee') ? 'assignment' : 'comment';
    connection.postAsync('', [], JSON.stringify({issueId: issue.id, signal: signal, revision: Date.now()}), 'delivered');
  },
  asyncFunctions: {
    delivered: (ctx) => {
      const code = ctx.response ? ctx.response.code : 0;
      if (code !== 202) {
        console.warn('Fleet handoff webhook answered ' + code);
      }
    }
  },
  requirements: {}
});
