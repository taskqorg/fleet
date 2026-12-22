-- T-FLT-1248: a conversation has one open agent run, whatever path starts it. Two kinds of run stay open for a moment beside
-- another one and run nothing: a rejected native resume, until its replacement is queued in the same transaction
-- (task_native_resume.go), and a run whose late final receipt restored it to wait for its files (late_start_receipt.go).
CREATE UNIQUE INDEX execution_one_open_run ON execution (session_id)
  WHERE kind = 'agent_run' AND state IN ('preparing', 'running', 'waiting')
    AND NOT data ? 'nativeLaunchRejected' AND NOT data ? 'receiptRestoredAt';
-- The completed publishing commands of a project, for a repeated request (PublishingRequestResult).
CREATE INDEX command_publishing ON command (project_id, seq) WHERE kind = 'publishing';
