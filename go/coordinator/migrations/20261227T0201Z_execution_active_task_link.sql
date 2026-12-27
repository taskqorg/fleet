-- Active-work checks probe the target task and taskless executions separately.
CREATE INDEX execution_active_task_link ON execution(task_id)
 WHERE state IN ('preparing','running','waiting') AND kind IN ('pipeline_run','agent_run','host_job')
   AND NOT (data ? 'receiptHistoryOnly');
