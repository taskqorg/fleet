ALTER TABLE definition DROP CONSTRAINT definition_kind_check;
ALTER TABLE definition ADD CONSTRAINT definition_kind_check CHECK (kind IN ('agent', 'pipeline', 'catalogue', 'project', 'model-class'));
ALTER TABLE definition_draft DROP CONSTRAINT definition_draft_kind_check;
ALTER TABLE definition_draft ADD CONSTRAINT definition_draft_kind_check CHECK (kind IN ('agent', 'pipeline', 'catalogue', 'model-class'));
