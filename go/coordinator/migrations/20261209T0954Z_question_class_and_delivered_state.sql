-- T-FLT-756: Question classification (owner_action, owner_decision, information)
-- and task delivered/accepted/reopened state (acceptance is not a question).

ALTER TABLE question
  ADD COLUMN IF NOT EXISTS class text NOT NULL DEFAULT 'information'
    CHECK (class IN ('owner_action', 'owner_decision', 'information'));

CREATE INDEX IF NOT EXISTS idx_question_class_state
  ON question (class, state)
  WHERE tombstoned_at IS NULL;

ALTER TABLE task
  ADD COLUMN IF NOT EXISTS delivered_state text
    CHECK (delivered_state IN ('delivered', 'accepted', 'reopened')),
  ADD COLUMN IF NOT EXISTS delivered_at timestamptz,
  ADD COLUMN IF NOT EXISTS accepted_at timestamptz,
  ADD COLUMN IF NOT EXISTS accepted_by text;

CREATE INDEX IF NOT EXISTS idx_task_delivered_state
  ON task (delivered_state)
  WHERE delivered_state IS NOT NULL AND tombstoned_at IS NULL;
