// Generated from contracts/ops-board.schema.json by contracts/gen-ts.mjs. Do not edit.


export type BoardScopeKind = "task" | "pipeline_run" | "session";

export type BoardMessageKind = "brief" | "message" | "progress" | "blocker" | "done" | "screenshot";

export type WorkspaceMode = "inherit" | "share" | "branch";

export type WorkPlanThreadStatus = "planned" | "active" | "blocked" | "done" | "failed" | "cancelled";

export type WorkPlanTaskStatus = "pending" | "in_progress" | "blocked" | "review" | "done" | "failed" | "cancelled";

export type WorkPlanTask = {
  "id": string;
  "title": string;
  "ownerMember"?: string;
  "role"?: string;
  "harness"?: string;
  "model"?: string;
  "workspaceMode"?: WorkspaceMode;
  "ownedPaths"?: Array<string>;
  "sessionId"?: string;
  "executionId"?: string;
  "taskId"?: string;
  "dependsOn"?: Array<string>;
  "status"?: WorkPlanTaskStatus;
};

export type WorkPlanThread = {
  "id": string;
  "title": string;
  "goal"?: string;
  "status"?: WorkPlanThreadStatus;
  "tasks": Array<WorkPlanTask>;
};

export type WorkPlan = {
  "id": string;
  "projectId": string;
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "version": number;
  "title": string;
  "goal": string;
  "strategy": string;
  "threads": Array<WorkPlanThread>;
  "createdAt": number;
  "updatedAt": number;
};

export type WorkPlanSetRequest = {
  "projectId": string;
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "title": string;
  "goal"?: string;
  "strategy"?: string;
  "expectedVersion"?: number;
  "threads": Array<WorkPlanThread>;
};

export type WorkPlanSetReply = {
  "plan": WorkPlan;
};

export type BoardMessage = {
  "id": string;
  "projectId": string;
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "seq": number;
  "threadId": string;
  "authorMember": string;
  "authorRole": string;
  "authorSessionId": string | null;
  "authorExecutionId": string | null;
  "kind": BoardMessageKind;
  "mentions": Array<string>;
  "text": string;
  "artifactId": string | null;
  "payload": Record<string, unknown>;
  "createdAt": number;
};

export type BoardWakeTarget = {
  "member": string;
  "sessionId": string;
  "role"?: string | null;
  "threadId"?: string | null;
  "woken"?: boolean;
  "wakeError"?: string;
};

export type BoardPostRequest = {
  "projectId": string;
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "threadId"?: string;
  "authorMember": string;
  "authorRole"?: string;
  "authorSessionId"?: string;
  "authorExecutionId"?: string;
  "kind"?: BoardMessageKind;
  "mentions"?: Array<string>;
  "text": string;
  "artifactId"?: string;
  "payload"?: Record<string, unknown>;
  "wake"?: boolean;
};

export type BoardPostReply = {
  "message": BoardMessage;
  "wakeTargets": Array<BoardWakeTarget>;
};

export type BoardReadRequest = {
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "since"?: number;
  "threadId"?: string;
  "kind"?: BoardMessageKind;
  "mention"?: string;
  "authorMember"?: string;
  "limit"?: number;
  "waitSeconds"?: number;
};

export type BoardReadReply = {
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "messages": Array<BoardMessage>;
  "headSeq": number;
  "hasMore": boolean;
};

export type WorkBoardRosterEntry = {
  "memberName": string;
  "role": string;
  "threadId": string;
  "sessionId": string | null;
  "sessionCode"?: string | null;
  "executionId": string | null;
  "state": string | null;
  "harness": string | null;
  "model": string | null;
  "hostId": string | null;
  "workspaceMode"?: string | null;
  "startedAt": number | null;
  "endedAt": number | null;
  "durationMs": number | null;
  "tokensInput": number | null;
  "tokensOutput": number | null;
  "cost": Array<CostFigure>;
  "lastPostSeq": number | null;
};

export type WorkBoardSummary = {
  "threadsTotal": number;
  "threadsByStatus": Record<string, number>;
  "tasksTotal": number;
  "tasksByStatus": Record<string, number>;
  "membersTotal": number;
  "membersByState": Record<string, number>;
  "messagesTotal": number;
  "blockersCount": number;
  "screenshotsCount": number;
  "harnessCounts": Record<string, number>;
};

export type WorkBoardGetRequest = {
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "since"?: number;
  "limit"?: number;
  "waitSeconds"?: number;
};

export type WorkBoardGetReply = {
  "scopeKind": BoardScopeKind;
  "scopeId": string;
  "projectId": string | null;
  "plan"?: WorkPlan;
  "roster": Array<WorkBoardRosterEntry>;
  "messages": Array<BoardMessage>;
  "headSeq": number;
  "summary": WorkBoardSummary;
};

export type OpsBoard = {
  "work_plan_set": { request: WorkPlanSetRequest; reply: WorkPlanSetReply };
  "board_post": { request: BoardPostRequest; reply: BoardPostReply };
  "board_read": { request: BoardReadRequest; reply: BoardReadReply };
  "work_board_get": { request: WorkBoardGetRequest; reply: WorkBoardGetReply };
};

export type CostFigure = {
  "value": number | null;
  "currency": string | null;
  "basis": ResourceBasis;
  "prices"?: Array<CostPriceRef>;
  "note"?: string;
  "reason"?: string;
  "usages"?: number;
};

export type CostPriceRef = {
  "id": string;
  "observedAt": number;
};

export type ResourceBasis = "measured" | "estimated" | "subscription" | "unavailable";
