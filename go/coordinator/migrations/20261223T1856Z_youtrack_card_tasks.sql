-- A card's first task stays in youtrack_task. Each further task of the same card has a row here.
CREATE TABLE youtrack_follow_up (
 task_id text PRIMARY KEY REFERENCES task(id) ON DELETE CASCADE,
 binding_id text NOT NULL,
 issue_id text NOT NULL,
 project_id text NOT NULL,
 linked_at timestamptz NOT NULL DEFAULT now(),
 tombstoned_at timestamptz,
 FOREIGN KEY (binding_id, issue_id) REFERENCES youtrack_task(binding_id, issue_id) ON DELETE CASCADE,
 FOREIGN KEY (binding_id, project_id) REFERENCES youtrack_binding(id, project_id) ON DELETE CASCADE
);
CREATE INDEX youtrack_follow_up_issue ON youtrack_follow_up(binding_id, issue_id);

-- Reconciliation posts a missing closing notice only for a task completed from this time on.
ALTER TABLE youtrack_binding ADD COLUMN notices_from timestamptz NOT NULL DEFAULT now();

-- task_id: the task a notice is about; NULL is the card's first task. detail: the recorded gap a gap notice names.
ALTER TABLE youtrack_comment_work ADD COLUMN task_id text;
ALTER TABLE youtrack_comment_work ADD COLUMN detail text;
ALTER TABLE youtrack_comment_work DROP CONSTRAINT youtrack_comment_work_kind_check;
ALTER TABLE youtrack_comment_work ADD CONSTRAINT youtrack_comment_work_kind_check
 CHECK (kind IN ('link', 'question', 'result', 'accepted', 'gap'));
