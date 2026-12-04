-- NULL means Fleet has no provider resolution observation for the issue.
ALTER TABLE youtrack_task ADD COLUMN issue_resolved boolean;
