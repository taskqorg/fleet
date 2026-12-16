/** The reason a Live row gives for a stalled task. A host-offline stall carries its own reason (host name and last-seen time). */
export function liveStallReason(stall: { kind: string; reason: string }): string {
  switch (stall.kind) {
    case 'host_offline': return stall.reason;
    case 'blocked': return 'Work blocked';
    case 'idle': return 'No recent activity';
    case 'question': return 'Answer overdue';
    default: return 'Task stalled';
  }
}
