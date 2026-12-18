-- Bound repository-level reconsideration without scanning all completed wakes.
CREATE INDEX task_wake_progress_review_pending ON task_wake(project_id,id)
 WHERE kind='task' AND disposition='progress observation pending';
